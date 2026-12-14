package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/famclaw/famclaw/internal/receipt"
)

// codedErr simulates a driver error exposing a SQLite result code the way
// modernc.org/sqlite's *sqlite.Error does (unexported fields make the real
// type unconstructable in tests).
type codedErr struct{ code int }

func (e codedErr) Error() string { return fmt.Sprintf("sqlite code %d", e.code) }
func (e codedErr) Code() int     { return e.code }

func TestIsBusy(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"busy direct", codedErr{5}, true},
		{"busy wrapped", fmt.Errorf("looking up receipt: %w", codedErr{5}), true},
		{"locked code is not busy", codedErr{6}, false},
		{"plain error", errors.New("disk I/O error"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isBusy(tt.err); got != tt.want {
				t.Fatalf("isBusy(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

func TestLookupWithBusyRetry(t *testing.T) {
	ok := &receipt.Receipt{ID: "r1", ToolName: "calendar_create"}

	tests := []struct {
		name      string
		results   []error
		wantErr   bool
		wantCalls int
	}{
		{
			name:      "success on first attempt does not retry",
			results:   nil,
			wantErr:   false,
			wantCalls: 1,
		},
		{
			name:      "busy then success retries once",
			results:   []error{codedErr{5}, nil},
			wantErr:   false,
			wantCalls: 2,
		},
		{
			name:      "persistent busy fails closed after one retry",
			results:   []error{codedErr{5}, codedErr{5}},
			wantErr:   true,
			wantCalls: 2,
		},
		{
			name:      "non-busy error is not retried",
			results:   []error{errors.New("disk I/O error"), nil},
			wantErr:   true,
			wantCalls: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			lookup := func() (*receipt.Receipt, error) {
				i := calls
				calls++
				if i < len(tt.results) && tt.results[i] != nil {
					return nil, tt.results[i]
				}
				return ok, nil
			}
			r, err := lookupWithBusyRetry(context.Background(), lookup)
			if tt.wantErr && err == nil {
				t.Fatal("want error, got nil")
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("want no error, got %v", err)
			}
			if !tt.wantErr && r != ok {
				t.Fatalf("got %+v, want the successful receipt", r)
			}
			if calls != tt.wantCalls {
				t.Fatalf("lookup calls = %d, want %d", calls, tt.wantCalls)
			}
		})
	}
}

func TestLookupWithBusyRetry_ContextCancelledDuringBackoff(t *testing.T) {
	calls := 0
	lookup := func() (*receipt.Receipt, error) {
		calls++
		return nil, codedErr{5}
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	r, err := lookupWithBusyRetry(ctx, lookup)
	if err == nil {
		t.Fatal("want error, got nil")
	}
	if r != nil {
		t.Fatalf("got %+v, want nil", r)
	}
	if calls != 1 {
		t.Fatalf("lookup calls = %d, want 1 (no retry after cancel)", calls)
	}
}
