package todo

import (
	"context"
	"testing"

	"github.com/famclaw/famclaw/internal/store"
)

func newTestStore(t *testing.T) (*Store, func()) {
	t.Helper()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	cleanup := func() { _ = db.Close() }
	return NewStore(db), cleanup
}

func TestStoreAddTodo(t *testing.T) {
	tests := []struct {
		name      string
		userName  string
		text      string
		wantErr   bool
		wantUser  string
		wantText  string
	}{
		{
			name:       "simple add",
			userName:   "alice",
			text:       "buy milk",
			wantErr:    false,
			wantUser:   "alice",
			wantText:   "buy milk",
		},
		{
			name:       "unicode text",
			userName:   "bob",
			text:       "buy café au lait ☕",
			wantErr:    false,
			wantUser:   "bob",
			wantText:   "buy café au lait ☕",
		},
		{
			name:       "special characters",
			userName:   "carol",
			text:       "check `code` with 'quotes' and \"double quotes\" -- dashes",
			wantErr:    false,
			wantUser:   "carol",
			wantText:   "check `code` with 'quotes' and \"double quotes\" -- dashes",
		},
		{
			name:       "long text",
			userName:   "dave",
			text:       "a very long todo item that exceeds typical lengths and includes multiple sentences. It has one. Two. Three. Four. Five.",
			wantErr:    false,
			wantUser:   "dave",
			wantText:   "a very long todo item that exceeds typical lengths and includes multiple sentences. It has one. Two. Three. Four. Five.",
		},
		{
			name:       "user with unicode",
			userName:   "üser",
			text:       "task",
			wantErr:    false,
			wantUser:   "üser",
			wantText:   "task",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, cleanup := newTestStore(t)
			defer cleanup()

			ctx := context.Background()
			todo, err := s.AddTodo(ctx, tt.userName, tt.text)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("AddTodo: %v", err)
			}
			if todo.ID == 0 {
				t.Error("expected non-zero ID")
			}
			if todo.UserName != tt.wantUser {
				t.Errorf("UserName = %q, want %q", todo.UserName, tt.wantUser)
			}
			if todo.Text != tt.wantText {
				t.Errorf("Text = %q, want %q", todo.Text, tt.wantText)
			}
			if todo.Completed {
				t.Error("expected Completed = false for new todo")
			}
			if todo.CreatedAt.IsZero() {
				t.Error("expected non-zero CreatedAt")
			}
		})
	}
}

func TestStoreListTodos(t *testing.T) {
	tests := []struct {
		name         string
		userName     string
		completed    *bool
		wantCount    int
		wantAllComp  *bool // nil means don't check
	}{
		{
			name:      "list all for user with no todos",
			userName:  "alice",
			completed: nil,
			wantCount: 0,
		},
		{
			name:      "list all todos",
			userName:  "alice",
			completed: nil,
			wantCount: 3,
		},
		{
			name:      "list active only",
			userName:  "alice",
			completed: boolPtr(false),
			wantCount: 2,
		},
		{
			name:      "list completed only",
			userName:  "alice",
			completed: boolPtr(true),
			wantCount: 1,
		},
		{
			name:      "user isolation - bob sees only own",
			userName:  "bob",
			completed: nil,
			wantCount: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, cleanup := newTestStore(t)
			defer cleanup()

			ctx := context.Background()

			// Setup: add todos for alice and bob
			if tt.name != "list all for user with no todos" {
				_, _ = s.AddTodo(ctx, "alice", "task 1")
				_, _ = s.AddTodo(ctx, "alice", "task 2")
				_, _ = s.AddTodo(ctx, "alice", "task 3")
				_, _ = s.AddTodo(ctx, "bob", "bob task")

				// Complete alice's task 3
				todos, _ := s.ListTodos(ctx, "alice", nil)
				if len(todos) == 3 {
					_ = s.CompleteTodo(ctx, "alice", todos[0].ID)
				}
			}

			got, err := s.ListTodos(ctx, tt.userName, tt.completed)
			if err != nil {
				t.Fatalf("ListTodos: %v", err)
			}
			if len(got) != tt.wantCount {
				t.Errorf("got %d todos, want %d", len(got), tt.wantCount)
			}
		})
	}
}

func TestStoreCompleteTodo(t *testing.T) {
	tests := []struct {
		name        string
		userName    string
		setupUser   string
		wantErr     bool
		errContains string
	}{
		{
			name:       "complete existing todo",
			userName:   "alice",
			setupUser:  "alice",
			wantErr:    false,
		},
		{
			name:        "complete non-existent todo",
			userName:    "alice",
			setupUser:   "alice",
			wantErr:     true,
			errContains: "not found",
		},
		{
			name:        "complete another user's todo",
			userName:    "bob",
			setupUser:   "alice",
			wantErr:     true,
			errContains: "not found",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, cleanup := newTestStore(t)
			defer cleanup()

			ctx := context.Background()

			var id int64 = 1
			if tt.name != "complete non-existent todo" {
				created, err := s.AddTodo(ctx, tt.setupUser, "do something")
				if err != nil {
					t.Fatalf("setup AddTodo: %v", err)
				}
				id = created.ID
			}

			err := s.CompleteTodo(ctx, tt.userName, id)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if tt.errContains != "" {
					// Verify error is wrapped properly
					if err.Error() == "" {
						t.Error("expected non-empty error message")
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("CompleteTodo: %v", err)
			}
		})
	}
}

func TestStoreUncompleteTodo(t *testing.T) {
	tests := []struct {
		name       string
		userName   string
		wantErr    bool
	}{
		{
			name:    "uncomplete completed todo",
			userName: "alice",
			wantErr: false,
		},
		{
			name:    "uncomplete non-existent todo",
			userName: "alice",
			wantErr: true,
		},
		{
			name:    "uncomplete another user's todo",
			userName: "bob",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, cleanup := newTestStore(t)
			defer cleanup()

			ctx := context.Background()

			var id int64 = 1
			switch tt.name {
			case "uncomplete completed todo":
				created, err := s.AddTodo(ctx, "alice", "task")
				if err != nil {
					t.Fatalf("setup: %v", err)
				}
				id = created.ID
				if err := s.CompleteTodo(ctx, "alice", id); err != nil {
					t.Fatalf("setup complete: %v", err)
				}
			case "uncomplete another user's todo":
				_, err := s.AddTodo(ctx, "alice", "task")
				if err != nil {
					t.Fatalf("setup: %v", err)
				}
			}

			err := s.UncompleteTodo(ctx, tt.userName, id)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("UncompleteTodo: %v", err)
			}
		})
	}
}

func TestStoreRemoveTodo(t *testing.T) {
	tests := []struct {
		name       string
		userName   string
		wantErr    bool
	}{
		{
			name:    "remove existing todo",
			userName: "alice",
			wantErr: false,
		},
		{
			name:    "remove non-existent todo",
			userName: "alice",
			wantErr: true,
		},
		{
			name:    "remove another user's todo",
			userName: "bob",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, cleanup := newTestStore(t)
			defer cleanup()

			ctx := context.Background()

			var id int64 = 1
			switch tt.name {
			case "remove existing todo":
				created, err := s.AddTodo(ctx, "alice", "task")
				if err != nil {
					t.Fatalf("setup: %v", err)
				}
				id = created.ID
			case "remove another user's todo":
				_, err := s.AddTodo(ctx, "alice", "task")
				if err != nil {
					t.Fatalf("setup: %v", err)
				}
			}

			err := s.RemoveTodo(ctx, tt.userName, id)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("RemoveTodo: %v", err)
			}
		})
	}
}

func TestStoreRemoveTodoVerifiesDeletion(t *testing.T) {
	s, cleanup := newTestStore(t)
	defer cleanup()

	ctx := context.Background()

	created, err := s.AddTodo(ctx, "alice", "to be removed")
	if err != nil {
		t.Fatalf("AddTodo: %v", err)
	}

	if err := s.RemoveTodo(ctx, "alice", created.ID); err != nil {
		t.Fatalf("RemoveTodo: %v", err)
	}

	todos, err := s.ListTodos(ctx, "alice", nil)
	if err != nil {
		t.Fatalf("ListTodos: %v", err)
	}
	if len(todos) != 0 {
		t.Errorf("expected 0 todos after remove, got %d", len(todos))
	}
}

func TestStoreCompleteTodoIdempotent(t *testing.T) {
	s, cleanup := newTestStore(t)
	defer cleanup()

	ctx := context.Background()

	created, err := s.AddTodo(ctx, "alice", "idempotent task")
	if err != nil {
		t.Fatalf("AddTodo: %v", err)
	}

	if err := s.CompleteTodo(ctx, "alice", created.ID); err != nil {
		t.Fatalf("first CompleteTodo: %v", err)
	}
	if err := s.CompleteTodo(ctx, "alice", created.ID); err != nil {
		t.Fatalf("second CompleteTodo (idempotent): %v", err)
	}
}

func TestStoreUncompleteTodoRestoresActive(t *testing.T) {
	s, cleanup := newTestStore(t)
	defer cleanup()

	ctx := context.Background()

	created, err := s.AddTodo(ctx, "alice", "restore me")
	if err != nil {
		t.Fatalf("AddTodo: %v", err)
	}
	if err := s.CompleteTodo(ctx, "alice", created.ID); err != nil {
		t.Fatalf("CompleteTodo: %v", err)
	}
	if err := s.UncompleteTodo(ctx, "alice", created.ID); err != nil {
		t.Fatalf("UncompleteTodo: %v", err)
	}

	active := false
	todos, err := s.ListTodos(ctx, "alice", &active)
	if err != nil {
		t.Fatalf("ListTodos: %v", err)
	}
	if len(todos) != 1 {
		t.Fatalf("expected 1 active todo, got %d", len(todos))
	}
	if todos[0].Completed {
		t.Error("expected Completed = false after UncompleteTodo")
	}
}

func boolPtr(b bool) *bool {
	return &b
}
