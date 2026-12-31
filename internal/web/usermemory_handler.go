package web

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/famclaw/famclaw/internal/familystate"
	"github.com/famclaw/famclaw/internal/usermemory"
	"github.com/famclaw/famclaw/internal/web/middleware"
)

// sharedMemoriesCategory is the built-in family_fact_categories row that
// promoted personal memories land in (seeded in the store migration).
const sharedMemoriesCategory = "shared_memories"

// sharedMemorySubject is the family_facts subject used for promoted
// memories: they belong to the whole household, not one person.
const sharedMemorySubject = "family"

// maxSharedFactValueChars matches the family-state fact value cap
// (familystate_handler.go familyStateUpsertFact) — a promoted memory's
// value must fit it or the share is refused, never silently truncated.
const maxSharedFactValueChars = 512

// userMemoryDTO is the JSON shape of one personal memory row.
type userMemoryDTO struct {
	ID        int64  `json:"id"`
	Category  string `json:"category"`
	Label     string `json:"label"`
	Value     string `json:"value"`
	Scope     string `json:"scope"`
	Pinned    bool   `json:"pinned"`
	CreatedAt int64  `json:"created_at"`
	UpdatedAt int64  `json:"updated_at"`
}

// sharedMemoryDTO is the JSON shape of one shared (promoted) fact.
type sharedMemoryDTO struct {
	ID        int64  `json:"id"`
	Category  string `json:"category"`
	Subject   string `json:"subject"`
	Label     string `json:"label"`
	Value     string `json:"value"`
	CreatedBy string `json:"created_by"`
	Scope     string `json:"scope"`
	CreatedAt int64  `json:"created_at"`
	UpdatedAt int64  `json:"updated_at"`
}

// requireUserMemory short-circuits with 503 when the per-user memory store
// is not configured. Returns true if the request can proceed.
func (s *Server) requireUserMemory(w http.ResponseWriter) bool {
	if s.userMemory == nil {
		http.Error(w, "memory store not configured", http.StatusServiceUnavailable)
		return false
	}
	return true
}

// memoryPrincipal resolves the session user that owns the memories in play.
// The principal always comes from the session identity — never from a
// client-supplied user parameter — so one member can never read, edit, or
// delete another member's memories. The unreachable-401 branch fails closed
// if the handler ever runs without the session middleware in front of it.
func (s *Server) memoryPrincipal(w http.ResponseWriter, r *http.Request) (string, bool) {
	id, ok := middleware.IdentityFrom(r.Context())
	if !ok || id.UserName == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthenticated"})
		return "", false
	}
	return id.UserName, true
}

// parseMemoryID extracts the numeric id from "/api/user-memories/{id}"
// (or the id portion of "/api/user-memories/{id}/share").
func parseMemoryID(rest string) (int64, bool) {
	id, err := strconv.ParseInt(rest, 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

// handleUserMemories dispatches GET on /api/user-memories: the session
// user's own memories (personal scope) plus the household's promoted
// memories (shared scope), each labelled so the UI can render the
// boundary explicitly.
func (s *Server) handleUserMemories(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.requireUserMemory(w) {
		return
	}
	user, ok := s.memoryPrincipal(w, r)
	if !ok {
		return
	}

	memories, err := s.userMemory.ListMemories(r.Context(), user, "")
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	personal := make([]userMemoryDTO, 0, len(memories))
	for _, m := range memories {
		personal = append(personal, userMemoryDTO{
			ID:        m.ID,
			Category:  m.Category,
			Label:     m.Label,
			Value:     m.Value,
			Scope:     "personal",
			Pinned:    m.Pinned,
			CreatedAt: m.CreatedAt.Unix(),
			UpdatedAt: m.UpdatedAt.Unix(),
		})
	}

	shared := []sharedMemoryDTO{}
	if s.familyState != nil {
		facts, err := s.familyState.ListFacts(r.Context(), familystate.FilterOpts{
			Category: sharedMemoriesCategory,
			Subject:  sharedMemorySubject,
		})
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		for _, f := range facts {
			shared = append(shared, sharedMemoryDTO{
				ID:        f.ID,
				Category:  f.Category,
				Subject:   f.Subject,
				Label:     f.Label,
				Value:     f.Value,
				CreatedBy: f.CreatedBy,
				Scope:     "shared",
				CreatedAt: f.CreatedAt.Unix(),
				UpdatedAt: f.UpdatedAt.Unix(),
			})
		}
	}

	jsonOK(w, map[string]any{
		"personal": map[string]any{
			"scope":    "personal",
			"count":    len(personal),
			"cap":      usermemory.MaxMemoriesPerUser,
			"memories": personal,
		},
		"shared": map[string]any{
			"scope":    "shared",
			"count":    len(shared),
			"memories": shared,
		},
	})
}

// handleUserMemoryItem dispatches PUT (edit value), DELETE, and
// POST /{id}/share (promote to shared) on /api/user-memories/*. Every
// mutation is scoped to the session principal; acting as another user
// yields 404, never a hint that the id exists.
func (s *Server) handleUserMemoryItem(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/user-memories/")
	if !s.requireUserMemory(w) {
		return
	}
	user, ok := s.memoryPrincipal(w, r)
	if !ok {
		return
	}

	if i := strings.Index(rest, "/"); i >= 0 {
		idStr, action := rest[:i], rest[i+1:]
		id, ok := parseMemoryID(idStr)
		if !ok {
			http.Error(w, "bad id", http.StatusBadRequest)
			return
		}
		if action == "share" && r.Method == http.MethodPost {
			s.userMemoryShare(w, r, user, id)
			return
		}
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	id, ok := parseMemoryID(rest)
	if !ok {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	switch r.Method {
	case http.MethodPut:
		s.userMemoryUpdateValue(w, r, user, id)
	case http.MethodDelete:
		s.userMemoryDelete(w, r, user, id)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) userMemoryUpdateValue(w http.ResponseWriter, r *http.Request, user string, id int64) {
	var req struct {
		Value  *string `json:"value,omitempty"`
		Pinned *bool   `json:"pinned,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	// A PUT may carry the value, the pinned flag, or both; a field absent
	// from the body is left untouched. An explicit empty value is rejected.
	if req.Value == nil && req.Pinned == nil {
		http.Error(w, "value must be non-empty, ≤ 2048 chars, and free of control characters", http.StatusBadRequest)
		return
	}
	// Validate before any write so a rejected request is a true no-op.
	if req.Value != nil && !usermemory.ValidMemoryValue(*req.Value) {
		http.Error(w, "value must be non-empty, ≤ 2048 chars, and free of control characters", http.StatusBadRequest)
		return
	}
	if req.Pinned != nil {
		updated, err := s.userMemory.SetMemoryPinned(r.Context(), user, id, *req.Pinned)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if !updated {
			http.Error(w, "memory not found", http.StatusNotFound)
			return
		}
		s.auditFamilyState(r.Context(), user, "user_memory_web_pin",
			map[string]any{"id": id, "pinned": *req.Pinned})
	}
	if req.Value != nil {
		updated, err := s.userMemory.UpdateMemoryValue(r.Context(), user, id, *req.Value)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if !updated {
			// Missing or owned by another user — indistinguishable on purpose.
			http.Error(w, "memory not found", http.StatusNotFound)
			return
		}
		s.auditFamilyState(r.Context(), user, "user_memory_web_update",
			map[string]any{"id": id})
	}
	jsonOK(w, map[string]any{"ok": true})
}

func (s *Server) userMemoryDelete(w http.ResponseWriter, r *http.Request, user string, id int64) {
	deleted, err := s.userMemory.DeleteMemory(r.Context(), user, id)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if !deleted {
		// Missing or owned by another user — indistinguishable on purpose.
		http.Error(w, "memory not found", http.StatusNotFound)
		return
	}
	s.auditFamilyState(r.Context(), user, "user_memory_web_delete",
		map[string]any{"id": id})
	w.WriteHeader(http.StatusNoContent)
}

// userMemoryShare promotes one personal memory into the shared family
// scope: the memory's value is copied into a family fact (category
// shared_memories, subject family, created_by = the promoting actor) and
// the personal row is then deleted (move semantics — share-first so a
// failure can never lose the data).
//
// Parent-only: sharing changes what the whole household sees, so the
// mutation is gated behind requireManager, mirroring family-state deletes.
func (s *Server) userMemoryShare(w http.ResponseWriter, r *http.Request, user string, id int64) {
	if s.familyState == nil {
		http.Error(w, "family state not configured", http.StatusServiceUnavailable)
		return
	}
	if !s.requireManager(w, r) {
		return
	}
	m, err := s.userMemory.GetMemoryByID(r.Context(), user, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "memory not found", http.StatusNotFound)
			return
		}
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if utf8.RuneCountInString(m.Value) > maxSharedFactValueChars {
		http.Error(w, "shared fact value too long (max 512 chars)", http.StatusBadRequest)
		return
	}
	// Collision guard, atomic at the store layer: InsertFactIfAbsent
	// runs the existence check and the insert as a single statement in
	// one transaction, so two concurrent shares of same-label memories
	// cannot both overwrite the shared key. The loser gets 409 and
	// keeps its personal row; the manager resolves the collision by
	// deleting or editing the existing shared fact first.
	actor := s.actorName(r.Context())
	f := familystate.Fact{
		Category:  sharedMemoriesCategory,
		Subject:   sharedMemorySubject,
		Label:     m.Label,
		Value:     m.Value,
		CreatedBy: actor,
	}
	if err := s.familyState.InsertFactIfAbsent(r.Context(), &f); err != nil {
		if errors.Is(err, familystate.ErrFactExists) {
			http.Error(w, "a shared fact with this label already exists", http.StatusConflict)
			return
		}
		if errors.Is(err, familystate.ErrUnknownCategory) {
			http.Error(w, "shared_memories category missing", http.StatusInternalServerError)
			return
		}
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	// Share-first: the fact exists now, so the personal copy can go. If
	// this delete fails the data is still safe (both copies exist); the
	// error is reported honestly and a retry hits the 409 guard.
	deleted, err := s.userMemory.DeleteMemory(r.Context(), user, id)
	if err != nil {
		jsonErr(w, fmt.Errorf("share %w", err), http.StatusInternalServerError)
		return
	}
	if !deleted {
		jsonErr(w, errors.New("personal copy vanished before delete"), http.StatusInternalServerError)
		return
	}
	s.auditFamilyState(r.Context(), actor, "user_memory_web_share",
		map[string]any{"id": id, "label": m.Label, "fact_id": f.ID})
	jsonOK(w, map[string]any{"ok": true, "fact_id": f.ID})
}
