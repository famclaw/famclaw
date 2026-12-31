package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/famclaw/famclaw/internal/familystate"
	"github.com/famclaw/famclaw/internal/usermemory"
	"github.com/famclaw/famclaw/internal/web/middleware"
)

// listResponse mirrors the GET /api/user-memories payload.
type listResponse struct {
	Personal struct {
		Scope    string          `json:"scope"`
		Count    int             `json:"count"`
		Cap      int             `json:"cap"`
		Memories []userMemoryDTO `json:"memories"`
	} `json:"personal"`
	Shared struct {
		Scope    string            `json:"scope"`
		Count    int               `json:"count"`
		Memories []sharedMemoryDTO `json:"memories"`
	} `json:"shared"`
}

func decodeList(t *testing.T, body []byte) listResponse {
	t.Helper()
	var got listResponse
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode list response: %v (body: %s)", err, body)
	}
	return got
}

// seedMemory inserts one personal memory directly through the store,
// returning its id.
func seedMemory(t *testing.T, srv *Server, user, category, label, value string) int64 {
	t.Helper()
	m := &usermemory.Memory{UserName: user, Category: category, Label: label, Value: value}
	if err := srv.userMemory.UpsertMemory(context.Background(), m); err != nil {
		t.Fatalf("seed memory (%s/%s): %v", user, label, err)
	}
	return m.ID
}

func TestUserMemories_Get_List(t *testing.T) {
	srv, cleanup := newFamilyStateTestServer(t)
	defer cleanup()

	seedMemory(t, srv, "alice", "preferences", "coffee", "black")
	seedMemory(t, srv, "alice", "projects", "website", "personal site")
	// A shared fact exists from a previous promotion.
	if err := srv.familyState.UpsertFact(context.Background(), &familystate.Fact{
		Category: "shared_memories", Subject: "family", Label: "anniversary", Value: "June 3", CreatedBy: "dep",
	}); err != nil {
		t.Fatalf("seed shared fact: %v", err)
	}

	cases := []struct {
		name          string
		user          string
		wantStatus    int
		wantSub       string
		checkPersonal func(t *testing.T, got listResponse)
		checkShared   func(t *testing.T, got listResponse)
	}{
		{
			name:       "own memories listed with scope and cap",
			user:       "alice",
			wantStatus: http.StatusOK,
			checkPersonal: func(t *testing.T, got listResponse) {
				if got.Personal.Scope != "personal" {
					t.Errorf("personal scope = %q, want %q", got.Personal.Scope, "personal")
				}
				if got.Personal.Count != 2 {
					t.Errorf("personal count = %d, want 2", got.Personal.Count)
				}
				if got.Personal.Cap != usermemory.MaxMemoriesPerUser {
					t.Errorf("personal cap = %d, want %d", got.Personal.Cap, usermemory.MaxMemoriesPerUser)
				}
				for _, m := range got.Personal.Memories {
					if m.Scope != "personal" {
						t.Errorf("memory %+v missing personal scope label", m)
					}
					if m.UpdatedAt == 0 {
						t.Errorf("memory %+v missing updated_at timestamp", m)
					}
				}
			},
			checkShared: func(t *testing.T, got listResponse) {
				if got.Shared.Scope != "shared" {
					t.Errorf("shared scope = %q, want %q", got.Shared.Scope, "shared")
				}
				if got.Shared.Count != 1 || got.Shared.Memories[0].Label != "anniversary" {
					t.Errorf("unexpected shared list: %+v", got.Shared.Memories)
				}
			},
		},
		{
			name:       "other user sees none of alice's memories",
			user:       "dep",
			wantStatus: http.StatusOK,
			checkPersonal: func(t *testing.T, got listResponse) {
				if got.Personal.Count != 0 {
					t.Errorf("dep sees %d personal memories, want 0", got.Personal.Count)
				}
			},
		},
		{
			name:       "unauthenticated request fails closed",
			user:       "",
			wantStatus: http.StatusUnauthorized,
			wantSub:    "unauthenticated",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var rec *httptest.ResponseRecorder
			if tc.user == "" {
				rec = httptest.NewRecorder()
				srv.handleUserMemories(rec, httptest.NewRequest(http.MethodGet, "/api/user-memories", nil))
			} else {
				rec = doAs(t, srv, tc.user, http.MethodGet, "/api/user-memories", nil, srv.handleUserMemories)
			}
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body: %s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if tc.wantSub != "" && !contains(rec.Body.String(), tc.wantSub) {
				t.Errorf("body %q missing %q", rec.Body.String(), tc.wantSub)
			}
			if tc.checkPersonal != nil {
				tc.checkPersonal(t, decodeList(t, rec.Body.Bytes()))
			}
			if tc.checkShared != nil {
				tc.checkShared(t, decodeList(t, rec.Body.Bytes()))
			}
		})
	}
}

func TestUserMemories_Put_UpdateValue(t *testing.T) {
	cases := []struct {
		name        string
		user        string
		nonexistent bool // target id 9999 instead of the seeded row
		body        string
		wantStatus  int
		wantSub     string
		wantValue   string // when non-empty, verify the stored value
	}{
		{name: "own row updated", user: "alice", body: `{"value":"black, no sugar"}`, wantStatus: http.StatusOK, wantValue: "black, no sugar"},
		{name: "empty value rejected", user: "alice", body: `{"value":""}`, wantStatus: http.StatusBadRequest, wantSub: "non-empty"},
		{name: "overlong value rejected", user: "alice", body: `{"value":"` + longString(2049) + `"}`, wantStatus: http.StatusBadRequest, wantSub: "2048"},
		{name: "malformed json rejected", user: "alice", body: `{`, wantStatus: http.StatusBadRequest, wantSub: "bad json"},
		{name: "other user's row is 404", user: "bob", body: `{"value":"hijacked"}`, wantStatus: http.StatusNotFound, wantSub: "not found"},
		{name: "nonexistent row is 404", user: "alice", nonexistent: true, body: `{"value":"x"}`, wantStatus: http.StatusNotFound, wantSub: "not found"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, cleanup := newFamilyStateTestServer(t)
			defer cleanup()
			id := seedMemory(t, srv, "alice", "preferences", "coffee", "black")
			if tc.nonexistent {
				id = 9999
			}

			path := "/api/user-memories/" + itoa(id)
			rec := doAs(t, srv, tc.user, http.MethodPut, path, []byte(tc.body), srv.handleUserMemoryItem)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body: %s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if tc.wantSub != "" && !contains(rec.Body.String(), tc.wantSub) {
				t.Errorf("body %q missing %q", rec.Body.String(), tc.wantSub)
			}
			if tc.wantValue != "" {
				got, err := srv.userMemory.GetMemoryByID(context.Background(), "alice", id)
				if err != nil {
					t.Fatalf("get after update: %v", err)
				}
				if got.Value != tc.wantValue {
					t.Errorf("stored value = %q, want %q", got.Value, tc.wantValue)
				}
			}
			// The denied update must not have touched alice's row.
			if tc.user == "bob" {
				got, err := srv.userMemory.GetMemoryByID(context.Background(), "alice", id)
				if err != nil {
					t.Fatalf("get alice row: %v", err)
				}
				if got.Value != "black" {
					t.Errorf("alice's value = %q, want untouched %q", got.Value, "black")
				}
			}
		})
	}
}

func TestUserMemories_Put_PinToggle(t *testing.T) {
	cases := []struct {
		name       string
		user       string
		body       string
		wantStatus int
		wantPinned bool   // when wantStatus is 200, the expected pinned flag
		wantValue  string // when set, the expected stored value
	}{
		{name: "pin own row", user: "alice", body: `{"pinned":true}`, wantStatus: http.StatusOK, wantPinned: true},
		{name: "unpin own row", user: "alice", body: `{"pinned":false}`, wantStatus: http.StatusOK, wantPinned: false},
		{name: "pin with value update", user: "alice", body: `{"pinned":true,"value":"black, no sugar"}`, wantStatus: http.StatusOK, wantPinned: true, wantValue: "black, no sugar"},
		{name: "empty body rejected", user: "alice", body: `{}`, wantStatus: http.StatusBadRequest},
		{name: "other user's row is 404", user: "bob", body: `{"pinned":true}`, wantStatus: http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, cleanup := newFamilyStateTestServer(t)
			defer cleanup()
			id := seedMemory(t, srv, "alice", "preferences", "coffee", "black")

			path := "/api/user-memories/" + itoa(id)
			rec := doAs(t, srv, tc.user, http.MethodPut, path, []byte(tc.body), srv.handleUserMemoryItem)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body: %s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if rec.Code != http.StatusOK {
				return
			}
			got, err := srv.userMemory.GetMemoryByID(context.Background(), "alice", id)
			if err != nil {
				t.Fatalf("get after pin: %v", err)
			}
			if got.Pinned != tc.wantPinned {
				t.Errorf("pinned = %v, want %v", got.Pinned, tc.wantPinned)
			}
			wantVal := tc.wantValue
			if wantVal == "" {
				// A pin-only PUT must not have touched the value.
				wantVal = "black"
			}
			if got.Value != wantVal {
				t.Errorf("value = %q, want %q", got.Value, wantVal)
			}
		})
	}
}

func TestUserMemories_Put_InvalidValueIsNoOp(t *testing.T) {
	srv, cleanup := newFamilyStateTestServer(t)
	defer cleanup()
	id := seedMemory(t, srv, "alice", "preferences", "coffee", "black")

	// A rejected value must not mutate the pinned flag either.
	path := "/api/user-memories/" + itoa(id)
	rec := doAs(t, srv, "alice", http.MethodPut, path, []byte(`{"pinned":true,"value":""}`), srv.handleUserMemoryItem)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
	got, err := srv.userMemory.GetMemoryByID(context.Background(), "alice", id)
	if err != nil {
		t.Fatalf("get after rejected put: %v", err)
	}
	if got.Pinned {
		t.Error("pinned = true after rejected request; want unchanged false")
	}
	if got.Value != "black" {
		t.Errorf("value = %q, want %q", got.Value, "black")
	}
}

func TestUserMemories_Delete(t *testing.T) {
	srv, cleanup := newFamilyStateTestServer(t)
	defer cleanup()

	ownID := seedMemory(t, srv, "alice", "preferences", "coffee", "black")

	cases := []struct {
		name            string
		user            string
		method          string
		path            string
		wantStatus      int
		wantSub         string
		verifyUntouched bool // assert alice's row survived this request
	}{
		{name: "other user's row is 404", user: "bob", method: http.MethodDelete, path: "/api/user-memories/" + itoa(ownID), wantStatus: http.StatusNotFound, wantSub: "not found", verifyUntouched: true},
		{name: "wrong method is 405", user: "alice", method: http.MethodGet, path: "/api/user-memories/" + itoa(ownID), wantStatus: http.StatusMethodNotAllowed, verifyUntouched: true},
		{name: "nonexistent row is 404", user: "alice", method: http.MethodDelete, path: "/api/user-memories/9999", wantStatus: http.StatusNotFound, wantSub: "not found"},
		{name: "bad id is 400", user: "alice", method: http.MethodDelete, path: "/api/user-memories/not-a-number", wantStatus: http.StatusBadRequest, wantSub: "bad id"},
		{name: "own row deleted", user: "alice", method: http.MethodDelete, path: "/api/user-memories/" + itoa(ownID), wantStatus: http.StatusNoContent},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doAs(t, srv, tc.user, tc.method, tc.path, nil, srv.handleUserMemoryItem)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body: %s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if tc.wantSub != "" && !contains(rec.Body.String(), tc.wantSub) {
				t.Errorf("body %q missing %q", rec.Body.String(), tc.wantSub)
			}
			if tc.verifyUntouched {
				got, err := srv.userMemory.GetMemoryByID(context.Background(), "alice", ownID)
				if err != nil {
					t.Fatalf("alice's row vanished: %v", err)
				}
				if got.Value != "black" {
					t.Errorf("alice's value = %q, want %q", got.Value, "black")
				}
			}
		})
	}
	found, err := srv.userMemory.SearchMemories(context.Background(), "alice", "", "black")
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(found) != 0 {
		t.Errorf("search resurrected deleted memory: %+v", found)
	}
	snap, err := srv.userMemory.AlwaysInjectedSnapshot(context.Background(), "alice")
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if !snap.IsEmpty() {
		t.Errorf("snapshot resurrected deleted memory: %+v", snap)
	}
}

func TestUserMemories_Post_Share(t *testing.T) {
	cases := []struct {
		name         string
		method       string
		pathSuffix   string // appended to /api/user-memories/{id}
		fullPath     string // when set, used verbatim instead of the seeded row's path
		seedShared   bool   // pre-seed a shared fact that collides with the memory's label
		sharedValue  string
		seedValue    string // when set, seeded verbatim instead of longString(seedValueLen)
		seedValueLen int    // when >0, seed the personal memory with this value length
		user         string
		wantStatus   int
		wantSub      string
		check        func(t *testing.T, srv *Server, id int64, value string)
	}{
		{
			name: "parent promotes own memory", method: http.MethodPost, pathSuffix: "/share", user: "dep", wantStatus: http.StatusOK,
			check: func(t *testing.T, srv *Server, id int64, value string) {
				// Move semantics: the personal row is gone...
				if _, err := srv.userMemory.GetMemoryByID(context.Background(), "dep", id); err == nil {
					t.Errorf("personal row survived promotion")
				}
				// ...and the shared fact carries the promoted value with an audit trail.
				facts, err := srv.familyState.ListFacts(context.Background(), familystate.FilterOpts{
					Category: "shared_memories", Subject: "family",
				})
				if err != nil {
					t.Fatalf("list facts: %v", err)
				}
				if len(facts) != 1 || facts[0].Value != value || facts[0].CreatedBy != "dep" {
					t.Errorf("unexpected shared facts: %+v", facts)
				}
				// Search and snapshot must not resurrect the deleted personal row.
				found, err := srv.userMemory.SearchMemories(context.Background(), "dep", "", value)
				if err != nil {
					t.Fatalf("search: %v", err)
				}
				if len(found) != 0 {
					t.Errorf("search resurrected promoted memory: %+v", found)
				}
				snap, err := srv.userMemory.AlwaysInjectedSnapshot(context.Background(), "dep")
				if err != nil {
					t.Fatalf("snapshot: %v", err)
				}
				if !snap.IsEmpty() {
					t.Errorf("snapshot resurrected promoted memory: %+v", snap)
				}
			},
		},
		{
			name: "child promotion refused", method: http.MethodPost, pathSuffix: "/share", user: "kid", wantStatus: http.StatusForbidden, wantSub: "forbidden",
			check: rowUntouched(),
		},
		{
			name: "non-manager user refused", method: http.MethodPost, pathSuffix: "/share", user: "bob", wantStatus: http.StatusForbidden, wantSub: "forbidden",
			check: rowUntouched(),
		},
		{
			name: "collision refuses and preserves personal row", method: http.MethodPost, pathSuffix: "/share", user: "dep",
			seedShared: true, sharedValue: "old text", wantStatus: http.StatusConflict, wantSub: "already exists",
			check: func(t *testing.T, srv *Server, id int64, value string) {
				got, err := srv.userMemory.GetMemoryByID(context.Background(), "dep", id)
				if err != nil {
					t.Fatalf("personal row lost on collision: %v", err)
				}
				if got.Value != value {
					t.Errorf("personal value = %q, want %q", got.Value, value)
				}
			},
		},
		{name: "nonexistent memory is 404", method: http.MethodPost, fullPath: "/api/user-memories/9999/share", user: "dep", wantStatus: http.StatusNotFound, wantSub: "not found"},
		{name: "overlong value refused", method: http.MethodPost, pathSuffix: "/share", user: "dep", seedValueLen: 600, wantStatus: http.StatusBadRequest, wantSub: "too long"},
		{
			name: "multibyte value at rune cap accepted", method: http.MethodPost, pathSuffix: "/share", user: "dep",
			seedValue: strings.Repeat("é", 512), wantStatus: http.StatusOK,
			check: func(t *testing.T, srv *Server, id int64, value string) {
				facts, err := srv.familyState.ListFacts(context.Background(), familystate.FilterOpts{
					Category: "shared_memories", Subject: "family",
				})
				if err != nil {
					t.Fatalf("list facts: %v", err)
				}
				if len(facts) != 1 || facts[0].Value != value {
					t.Errorf("shared fact = %+v, want single fact carrying the %d-rune value", facts, len([]rune(value)))
				}
			},
		},
		{name: "multibyte value over rune cap refused", method: http.MethodPost, pathSuffix: "/share", user: "dep", seedValue: strings.Repeat("é", 513), wantStatus: http.StatusBadRequest, wantSub: "too long", check: rowUntouched()},
		{name: "wrong method is 405", method: http.MethodGet, pathSuffix: "", user: "dep", wantStatus: http.StatusMethodNotAllowed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, cleanup := newFamilyStateTestServer(t)
			defer cleanup()

			value := tc.seedValue
			if value == "" {
				valueLen := tc.seedValueLen
				if valueLen == 0 {
					valueLen = 12
				}
				value = longString(valueLen)
			}
			id := seedMemory(t, srv, "dep", "preferences", "coffee", value)

			if tc.seedShared {
				if err := srv.familyState.UpsertFact(context.Background(), &familystate.Fact{
					Category: "shared_memories", Subject: "family", Label: "coffee", Value: tc.sharedValue, CreatedBy: "dep",
				}); err != nil {
					t.Fatalf("seed shared fact: %v", err)
				}
			}

			path := tc.fullPath
			if path == "" {
				path = "/api/user-memories/" + itoa(id) + tc.pathSuffix
			}
			rec := doAs(t, srv, tc.user, tc.method, path, nil, srv.handleUserMemoryItem)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body: %s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if tc.wantSub != "" && !contains(rec.Body.String(), tc.wantSub) {
				t.Errorf("body %q missing %q", rec.Body.String(), tc.wantSub)
			}
			if tc.check != nil {
				tc.check(t, srv, id, value)
			}
		})
	}
}

// rowUntouched builds a check asserting dep's personal row survived a
// refused request (the role gate must fire before any data access).
func rowUntouched() func(t *testing.T, srv *Server, id int64, value string) {
	return func(t *testing.T, srv *Server, id int64, value string) {
		got, err := srv.userMemory.GetMemoryByID(context.Background(), "dep", id)
		if err != nil {
			t.Fatalf("personal row touched by refused share: %v", err)
		}
		if got.Value != value {
			t.Errorf("personal value = %q, want %q", got.Value, value)
		}
	}
}

// contains is strings.Contains — kept as a one-liner alias so the table
// cases below read cleanly.
func contains(s, sub string) bool {
	return strings.Contains(s, sub)
}

// TestUserMemories_Post_Share_ConcurrentCollision pins the race window
// the store-level guard closes: two parents concurrently sharing
// same-label memories must produce exactly one 200 and one 409 — never
// two silent overwrites of the shared key (which would lose one
// memory's content).
func TestUserMemories_Post_Share_ConcurrentCollision(t *testing.T) {
	srv, cleanup := newFamilyStateTestServer(t)
	defer cleanup()

	idA := seedMemory(t, srv, "dep", "preferences", "coffee", "first beans")
	idB := seedMemory(t, srv, "p2", "preferences", "coffee", "second beans")
	if idA == idB {
		t.Fatalf("same-user upsert collision in test seeding: idA=%d idB=%d", idA, idB)
	}

	sidA, err := srv.sessions.Create(context.Background(), "dep", "127.0.0.1", "test")
	if err != nil {
		t.Fatalf("sessions.Create A: %v", err)
	}
	sidB, err := srv.sessions.Create(context.Background(), "p2", "127.0.0.1", "test")
	if err != nil {
		t.Fatalf("sessions.Create B: %v", err)
	}

	type result struct {
		user string
		id   int64
		code int
		body string
	}
	results := make([]result, 2)
	start := make(chan struct{})
	var wg sync.WaitGroup
	share := func(i int, user string, id int64, sid string) {
		defer wg.Done()
		<-start
		req := httptest.NewRequest(http.MethodPost, "/api/user-memories/"+itoa(id)+"/share", nil)
		req.AddCookie(&http.Cookie{Name: "famclaw_session", Value: sid})
		rec := httptest.NewRecorder()
		middleware.WithSession(srv.sessions)(http.HandlerFunc(srv.handleUserMemoryItem)).ServeHTTP(rec, req)
		results[i] = result{user: user, id: id, code: rec.Code, body: rec.Body.String()}
	}
	wg.Add(2)
	go share(0, "dep", idA, sidA)
	go share(1, "p2", idB, sidB)
	close(start)
	wg.Wait()

	wins, conflicts := 0, 0
	for _, r := range results {
		switch r.code {
		case http.StatusOK:
			wins++
		case http.StatusConflict:
			conflicts++
			if !contains(r.body, "already exists") {
				t.Errorf("conflict body %q missing %q", r.body, "already exists")
			}
		default:
			t.Fatalf("unexpected status %d (body: %s)", r.code, r.body)
		}
	}
	if wins != 1 || conflicts != 1 {
		t.Fatalf("wins=%d conflicts=%d, want 1/1", wins, conflicts)
	}

	// Exactly one shared fact exists — the loser did not overwrite it.
	facts, err := srv.familyState.ListFacts(context.Background(), familystate.FilterOpts{
		Category: "shared_memories", Subject: "family",
	})
	if err != nil {
		t.Fatalf("list facts: %v", err)
	}
	if len(facts) != 1 || facts[0].Label != "coffee" {
		t.Fatalf("shared facts = %+v, want exactly one 'coffee'", facts)
	}

	// Move semantics held for both outcomes: the winner's personal row
	// is gone, the loser's survives untouched.
	for _, r := range results {
		_, err := srv.userMemory.GetMemoryByID(context.Background(), r.user, r.id)
		switch {
		case r.code == http.StatusOK && err == nil:
			t.Errorf("winner %s: personal row survived promotion", r.user)
		case r.code == http.StatusConflict && err != nil:
			t.Errorf("loser %s: personal row deleted on conflict: %v", r.user, err)
		}
	}
}
