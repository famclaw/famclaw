package web

// Recurring-schedule management surface (design §4):
//
//	GET   /api/schedules                  parent-gated household listing with
//	                                      the interpreted next-occurrence echo
//	POST  /api/schedules                  owner action (session): create
//	PATCH /api/schedules/{id}             owner-or-parent: pause/resume/cancel/edit
//	GET   /api/schedules/{id}/occurrences parent-gated truthful ledger
//
// Listing and ledger are household-wide, so they sit behind protectParent —
// a child session gets 403, matching /api/reminders/undelivered. Create and
// update are owner actions: the handler verifies the session identity itself
// (owner, or parent for cross-user management) and degrades honestly when
// the owner has no linked gateway account to deliver through.

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/famclaw/famclaw/internal/reminder"
	"github.com/famclaw/famclaw/internal/store"
	"github.com/famclaw/famclaw/internal/web/middleware"
)

// createScheduleRequest is the POST /api/schedules body.
type createScheduleRequest struct {
	Recurrence string `json:"recurrence"`
	Message    string `json:"message"`
	Timezone   string `json:"timezone"`
	Bound      string `json:"bound"`
	ForUser    string `json:"for_user"`
}

// updateScheduleRequest is the PATCH /api/schedules/{id} body. Pointer fields
// distinguish "leave unchanged" from "set to empty".
type updateScheduleRequest struct {
	Status     *string `json:"status"`
	Message    *string `json:"message"`
	Timezone   *string `json:"timezone"`
	Recurrence *string `json:"recurrence"`
}

// scheduleView is one listing entry: the stored schedule plus its interpreted
// next-occurrence echo (best effort — empty when the rule cannot be parsed).
type scheduleView struct {
	*store.Schedule
	NextOccurrences []string `json:"next_occurrences"`
}

// scheduleConfirmView is the create/update response: the stored schedule plus
// its next-fire instant rendered in the schedule's OWN IANA timezone, so the
// owner can verify the exact wall-clock fire time at confirmation instead of
// back-converting a UTC instant by hand.
type scheduleConfirmView struct {
	*store.Schedule
	// Omitted when the schedule's timezone cannot be loaded: there is then
	// no honest local rendering, and a UTC rendering beside the stored
	// timezone name would contradict it (the unambiguous UTC next_fire_at
	// always remains in the payload).
	NextFireAtLocal string `json:"next_fire_at_local,omitempty"`
}

// handleSchedulesCollection dispatches GET (parent-gated listing) and POST
// (owner create) on /api/schedules.
func (s *Server) handleSchedulesCollection(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		identity, ok := middleware.IdentityFrom(r.Context())
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthenticated"})
			return
		}
		if !s.isManager(r.Context(), s.userForSession(r.Context(), identity.UserName)) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
			return
		}
		s.handleListSchedules(w, r)
	case http.MethodPost:
		s.handleCreateSchedule(w, r)
	default:
		http.Error(w, "GET or POST only", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleListSchedules(w http.ResponseWriter, r *http.Request) {
	owner := r.URL.Query().Get("owner")
	items, err := s.db.ListSchedules(r.Context(), owner, nil)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	views := make([]scheduleView, 0, len(items))
	for _, sch := range items {
		views = append(views, scheduleView{Schedule: sch, NextOccurrences: reminder.NextOccurrenceEcho(sch, 3)})
	}
	jsonOK(w, views)
}

// handleCreateSchedule persists a new schedule for the session user, or —
// parents only, via for_user — for another family member. The delivery
// target is the owner's most recent linked gateway; an owner with none gets
// an honest 400 instead of a schedule that can never deliver.
func (s *Server) handleCreateSchedule(w http.ResponseWriter, r *http.Request) {
	identity, ok := middleware.IdentityFrom(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthenticated"})
		return
	}
	var req createScheduleRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}

	ownerUser := identity.UserName
	gateway, externalID, err := s.db.MostRecentGatewayAndExternalIDForUser(r.Context(), ownerUser)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if req.ForUser != "" {
		if !s.isManager(r.Context(), s.userForSession(r.Context(), identity.UserName)) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "only parents can create schedules for other users"})
			return
		}
		canonical, ok := s.cfg.CanonicalName(req.ForUser)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "not a configured family member"})
			return
		}
		gateway, externalID, err = s.db.MostRecentGatewayAndExternalIDForUser(r.Context(), canonical)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		ownerUser = canonical
	}
	if gateway == "" || externalID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": ownerUser + " has no linked gateway account to send through"})
		return
	}

	sch, err := reminder.CreateRecurringSchedule(r.Context(), s.db, ownerUser, gateway, externalID, "", false, identity.UserName, req.Recurrence, req.Message, req.Timezone, req.Bound, time.Now())
	if err != nil {
		if errors.Is(err, reminder.ErrScheduleStore) {
			// Persistence failed: answer with a generic 500 so raw SQL/
			// driver detail never reaches the session.
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not store the schedule"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	jsonOK(w, scheduleConfirmView{Schedule: sch, NextFireAtLocal: reminder.FireTimeEcho(sch.NextFireAt, sch.Timezone)})
}

// handleUpdateSchedule applies a PATCH to one schedule: a lifecycle status
// change (active/paused/cancelled) and/or a definition edit (message,
// timezone, recurrence). Only the owner or a parent may manage a schedule.
// Cancelling records the pending occurrence truthfully in the ledger instead
// of letting it vanish; editing re-interprets the rule and shows the
// owner its new first fire instant.
func (s *Server) handleUpdateSchedule(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPatch {
		http.Error(w, "PATCH only", http.StatusMethodNotAllowed)
		return
	}
	identity, ok := middleware.IdentityFrom(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthenticated"})
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid schedule id"})
		return
	}
	sch, err := s.db.GetSchedule(r.Context(), id)
	if errors.Is(err, sql.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "schedule not found"})
		return
	}
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if sch.OwnerUser != identity.UserName && !s.isManager(r.Context(), s.userForSession(r.Context(), identity.UserName)) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "only the owner or a parent can manage this schedule"})
		return
	}
	var req updateScheduleRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	if req.Status == nil && req.Message == nil && req.Timezone == nil && req.Recurrence == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "nothing to update"})
		return
	}

	now := time.Now()
	// Validate every input BEFORE any write, so a PATCH carrying both an
	// invalid recurrence and a status change fails cleanly instead of
	// half-applying (status landed while the definition was rejected).
	var edited store.Schedule
	defEdit := false
	preserveGrid := false
	var ruleStr, tzName string
	var nextFire time.Time
	if req.Status != nil {
		switch *req.Status {
		case store.ScheduleStatusActive, store.ScheduleStatusPaused, store.ScheduleStatusCancelled:
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "status must be active, paused, or cancelled"})
			return
		}
	}
	// Cancelling records the pending occurrence in the ledger keyed by its
	// instant; a definition edit in the same PATCH would move or consume
	// that instant, so the combination would lose the pending occurrence or
	// falsify the ledger row. Reject it: cancel first, then edit.
	if req.Status != nil && *req.Status == store.ScheduleStatusCancelled &&
		(req.Message != nil || req.Timezone != nil || req.Recurrence != nil) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "cancel cannot be combined with a definition edit; cancel first, then edit"})
		return
	}
	if req.Message != nil || req.Timezone != nil || req.Recurrence != nil {
		edited = *sch
		if req.Message != nil {
			edited.Message = *req.Message
		}
		if req.Timezone != nil {
			edited.Timezone = *req.Timezone
		}
		if req.Recurrence != nil {
			edited.Recurrence = *req.Recurrence
		}
		// Re-interpret the edited definition: the stored rule must yield a
		// future first occurrence in its wall-clock timezone.
		var err error
		ruleStr, tzName, nextFire, err = reminder.InterpretRecurrence(edited.Recurrence, "", edited.Timezone, now)
		if err != nil {
			// An exhausted rule (COUNT met / UNTIL past) can never yield a
			// future first occurrence, but a message/timezone-only edit is
			// still honest: keep the stored rule and its terminal grid
			// point instead of rejecting the PATCH. An explicit recurrence
			// edit stays rejected — there is no future occurrence to land
			// on.
			if req.Recurrence == nil && errors.Is(err, reminder.ErrNoFutureOccurrence) {
				ruleStr = sch.Recurrence
				normalizedTZ, tzErr := reminder.TimezoneName(edited.Timezone)
				if tzErr != nil {
					writeJSON(w, http.StatusBadRequest, map[string]string{"error": tzErr.Error()})
					return
				}
				tzName = normalizedTZ
				nextFire = sch.NextFireAt
				preserveGrid = true
			} else {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
		}
		defEdit = true
	}

	// One atomic patch per request: the status flip, the honest ledger
	// write, the resume cleanup, and the definition edit commit in a single
	// transaction, so a failure mid-way leaves the old state intact and the
	// client retry re-applies the whole patch instead of half of it.
	patch := store.SchedulePatch{}
	if req.Status != nil {
		status := *req.Status
		patch.Status = &status
		switch status {
		case store.ScheduleStatusCancelled:
			if !sch.NextFireAt.IsZero() {
				// Record the schedule's pending occurrence truthfully in
				// the ledger instead of letting it vanish ("1 cancelled").
				// The store INSERT OR IGNOREs, so an instant the scheduler
				// already claimed is never overwritten.
				patch.LedgerRow = &store.OccurrenceRow{At: sch.NextFireAt, State: store.OccurrenceStateCancelled, Reason: "cancelled_by_owner"}
			}
		case store.ScheduleStatusActive:
			// Resuming clears the cancelled ledger rows in the same
			// transaction as the status flip: left in place they would block
			// ClaimAndFireOccurrence's no-double-fire guard and the
			// occurrence would vanish silently.
			patch.Resume = true
		}
	}
	if defEdit {
		next := nextFire
		// preserveGrid: the rule is exhausted and the schedule sits at its
		// terminal (already-fired) instant. That instant already has its
		// honest ledger row, so an edit neither consumes nor reschedules
		// it — the grid point persists untouched.
		if !preserveGrid && !sch.NextFireAt.IsZero() && !sch.NextFireAt.After(now) {
			// A pending occurrence is already due. When the re-interpreted
			// grid still contains that instant, preserve it — the next tick
			// fires it via catch-up. Otherwise the edit rescheduled it away
			// and the ledger records it honestly instead of letting it
			// vanish. The cancellation's ledger row (if any) wins: a
			// cancelled occurrence is cancelled, not rescheduled.
			if patch.LedgerRow == nil {
				if reminder.OnGrid(ruleStr, tzName, sch.NextFireAt) {
					next = sch.NextFireAt
				} else {
					patch.LedgerRow = &store.OccurrenceRow{At: sch.NextFireAt, State: store.OccurrenceStateMissed, Reason: "rescheduled_by_edit"}
				}
			}
		}
		patch.Definition = &store.ScheduleDefinition{Message: edited.Message, Timezone: tzName, Recurrence: ruleStr, NextFireAt: next}
	}
	if err := s.db.ApplySchedulePatch(r.Context(), id, patch, now); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}

	updated, err := s.db.GetSchedule(r.Context(), id)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, scheduleConfirmView{Schedule: updated, NextFireAtLocal: reminder.FireTimeEcho(updated.NextFireAt, updated.Timezone)})
}

// handleScheduleOccurrences serves the truthful scheduled-vs-fired-vs-missed
// ledger for one schedule (parent-gated at mount time).
func (s *Server) handleScheduleOccurrences(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid schedule id"})
		return
	}
	ledger, err := s.db.OccurrenceLedger(r.Context(), id)
	if errors.Is(err, sql.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "schedule not found"})
		return
	}
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, ledger)
}
