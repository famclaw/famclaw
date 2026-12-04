package browser

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/playwright-community/playwright-go"
)

// mockPage embeds playwright.Page so unmocked methods panic if reached.
// Only Goto and URL are overridden — the exact two methods navigate() calls.
type mockPage struct {
	playwright.Page
	gotoCalled bool
	gotoURL    string
	finalURL   string
	gotoErr    error
}

func (m *mockPage) Goto(url string, _ ...playwright.PageGotoOptions) (playwright.Response, error) {
	m.gotoCalled = true
	m.gotoURL = url
	if m.gotoErr != nil {
		return nil, m.gotoErr
	}
	return nil, nil
}

func (m *mockPage) URL() string {
	return m.finalURL
}

// denyHost returns a HostValidator that rejects a specific host.
func denyHost(denied string) HostValidator {
	return func(_ context.Context, host string) error {
		if host == denied {
			return errors.New("host not allowed: " + denied)
		}
		return nil
	}
}

// allowHost returns a HostValidator that accepts a specific host.
func allowHost(allowed string) HostValidator {
	return func(_ context.Context, host string) error {
		if host != allowed {
			return errors.New("host not allowed: " + host)
		}
		return nil
	}
}

// TestNavigate_HostGateBlocksBeforeGoto verifies that when the host gate
// rejects the target host, page.Goto is never called. This is the critical
// guarantee: ZERO disallowed requests hit the network.
func TestNavigate_HostGateBlocksBeforeGoto(t *testing.T) {
	cases := []struct {
		name     string
		raw      string
		host     string
		hostGate HostValidator
	}{
		{
			name:     "denylist blocks example.com",
			raw:      "https://example.com/page",
			host:     "example.com",
			hostGate: denyHost("example.com"),
		},
		{
			name:     "allowlist rejects non-listed host",
			raw:      "https://evil.example.com/x",
			host:     "evil.example.com",
			hostGate: allowHost("example.com"),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			page := &mockPage{finalURL: "https://example.com/page"}
			sess := &userSession{page: page, refs: make(map[string]RefEntry), prevRefs: make(map[string]string)}
			p := &Pool{}

			_, err := p.navigate(context.Background(), sess, tc.raw, tc.hostGate, 5000)
			if err == nil {
				t.Fatal("expected error for disallowed host, got nil")
			}
			if page.gotoCalled {
				t.Error("Goto was called for a disallowed host — a network request was made")
			}
		})
	}
}

// TestNavigate_HostGateAllowsPermitted verifies that when the host gate
// accepts the target, page.Goto IS called and navigation succeeds.
func TestNavigate_HostGateAllowsPermitted(t *testing.T) {
	page := &mockPage{finalURL: "https://example.com/page"}
	sess := &userSession{page: page, refs: make(map[string]RefEntry), prevRefs: make(map[string]string)}
	p := &Pool{}

	_, err := p.navigate(context.Background(), sess, "https://example.com/page", allowHost("example.com"), 5000)
	if err != nil {
		t.Fatalf("expected successful navigation, got: %v", err)
	}
	if !page.gotoCalled {
		t.Fatal("Goto was not called for an allowed host")
	}
	if page.gotoURL != "https://example.com/page" {
		t.Errorf("Goto URL = %q, want %q", page.gotoURL, "https://example.com/page")
	}
}

// TestNavigate_RedirectToDisallowedHost verifies that when the initial host
// is allowed but the page redirects to a disallowed host (address change),
// the post-redirect re-validation catches it and returns an error.
func TestNavigate_RedirectToDisallowedHost(t *testing.T) {
	// Initial host is allowed; final URL after redirect is not.
	page := &mockPage{finalURL: "https://evil.example.com/redirected"}
	sess := &userSession{page: page, refs: make(map[string]RefEntry), prevRefs: make(map[string]string)}
	p := &Pool{}

	// allowHost accepts example.com (initial) but not evil.example.com (redirect target)
	gate := allowHost("example.com")
	_, err := p.navigate(context.Background(), sess, "https://example.com/initial", gate, 5000)
	if err == nil {
		t.Fatal("expected error for redirect to disallowed host, got nil")
	}
	if !strings.Contains(err.Error(), "redirected to disallowed host") {
		t.Errorf("error should mention redirect, got: %v", err)
	}
	// Goto WAS called (the redirect happened in the browser), but the
	// post-redirect check caught it.
	if !page.gotoCalled {
		t.Error("Goto should have been called for the initially-allowed host")
	}
}

// TestNavigate_SchemeRejectsBeforeGate verifies that non-http/https schemes
// are rejected before the host gate is even consulted — no network activity.
func TestNavigate_SchemeRejectsBeforeGate(t *testing.T) {
	cases := []string{
		"ftp://example.com/file",
		"file:///etc/passwd",
		"javascript:alert(1)",
	}
	for _, raw := range cases {
		t.Run(raw, func(t *testing.T) {
			page := &mockPage{}
			sess := &userSession{page: page, refs: make(map[string]RefEntry), prevRefs: make(map[string]string)}
			p := &Pool{}

			_, err := p.navigate(context.Background(), sess, raw, allowHost("example.com"), 5000)
			if err == nil {
				t.Fatal("expected error for disallowed scheme, got nil")
			}
			if !strings.Contains(err.Error(), "scheme") {
				t.Errorf("error should mention scheme, got: %v", err)
			}
			if page.gotoCalled {
				t.Error("Goto was called for a disallowed scheme")
			}
		})
	}
}

// TestNavigate_NilHostCheck_AllowsNavigation verifies that when no host gate
// is configured (nil), navigation proceeds unconditionally.
func TestNavigate_NilHostCheck_AllowsNavigation(t *testing.T) {
	page := &mockPage{finalURL: "https://anything.example/x"}
	sess := &userSession{page: page, refs: make(map[string]RefEntry), prevRefs: make(map[string]string)}
	p := &Pool{}

	_, err := p.navigate(context.Background(), sess, "https://anything.example/x", nil, 5000)
	if err != nil {
		t.Fatalf("expected success with nil host check, got: %v", err)
	}
	if !page.gotoCalled {
		t.Error("Goto should be called when host check is nil")
	}
}

// TestNavigate_ResetPrevRefs verifies that a successful navigation clears
// the session's previous ref table (refs are invalidated on page change).
func TestNavigate_ResetPrevRefs(t *testing.T) {
	page := &mockPage{finalURL: "https://example.com/new"}
	sess := &userSession{
		page:     page,
		refs:     map[string]RefEntry{"e1": {}},
		prevRefs: map[string]string{"e1": "old-key"},
	}
	p := &Pool{}

	_, err := p.navigate(context.Background(), sess, "https://example.com/new", allowHost("example.com"), 5000)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if sess.prevRefs != nil {
		t.Error("prevRefs should be reset to nil after navigation")
	}
}
