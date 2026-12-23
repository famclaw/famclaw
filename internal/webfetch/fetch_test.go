package webfetch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// localOpts returns Options with AllowPrivateNetworks=true so tests can
// reach httptest servers on 127.0.0.1.
func localOpts(o Options) Options {
	o.AllowPrivateNetworks = true
	return o
}

func TestFetch(t *testing.T) {
	t.Run("HTML", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			w.Write([]byte("<html><body><p>Hello</p><script>x()</script><p>World</p></body></html>"))
		}))
		defer srv.Close()
		res, err := Fetch(context.Background(), srv.URL, localOpts(Options{}))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.StatusCode != 200 {
			t.Errorf("status: got %d", res.StatusCode)
		}
		if !strings.Contains(res.Text, "Hello") {
			t.Errorf("missing Hello: %q", res.Text)
		}
		if !strings.Contains(res.Text, "World") {
			t.Errorf("missing World: %q", res.Text)
		}
		if strings.Contains(res.Text, "x()") {
			t.Errorf("script leaked: %q", res.Text)
		}
		if res.Truncated {
			t.Errorf("should not be truncated")
		}
	})

	t.Run("PlainText", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			w.Write([]byte("raw text"))
		}))
		defer srv.Close()
		res, err := Fetch(context.Background(), srv.URL, localOpts(Options{}))
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		if res.Text != "raw text" {
			t.Errorf("text: %q", res.Text)
		}
	})

	t.Run("JSON", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"ok":true}`))
		}))
		defer srv.Close()
		res, err := Fetch(context.Background(), srv.URL, localOpts(Options{}))
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		if res.Text != `{"ok":true}` {
			t.Errorf("text: %q", res.Text)
		}
	})

	t.Run("DisallowedType", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			w.Write([]byte("\x89PNG"))
		}))
		defer srv.Close()
		res, err := Fetch(context.Background(), srv.URL, localOpts(Options{}))
		if err == nil {
			t.Fatalf("expected error")
		}
		if !strings.Contains(err.Error(), "content type") {
			t.Errorf("err msg: %v", err)
		}
		if res == nil || res.StatusCode != 200 {
			t.Errorf("res: %+v", res)
		}
	})

	t.Run("Truncation", func(t *testing.T) {
		big := strings.Repeat("a", 1024*1024)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			w.Write([]byte(big))
		}))
		defer srv.Close()
		res, err := Fetch(context.Background(), srv.URL, localOpts(Options{MaxBytes: 1024}))
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		if !res.Truncated {
			t.Errorf("expected truncated")
		}
		if int64(len(res.Text)) > 1024 {
			t.Errorf("text too big: %d", len(res.Text))
		}
		// Bytes reports the wire size capped at MaxBytes (the server's 1 MiB
		// body is truncated to 1024 bytes).
		if res.Bytes != 1024 {
			t.Errorf("Bytes = %d, want 1024 (capped wire size)", res.Bytes)
		}
	})

	t.Run("Timeout", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(200 * time.Millisecond)
			w.Header().Set("Content-Type", "text/plain")
			w.Write([]byte("late"))
		}))
		defer srv.Close()
		_, err := Fetch(context.Background(), srv.URL, localOpts(Options{Timeout: 20 * time.Millisecond}))
		if err == nil {
			t.Fatalf("expected timeout error")
		}
	})

	t.Run("NonOKStatus", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(503)
			w.Write([]byte("nope"))
		}))
		defer srv.Close()
		res, err := Fetch(context.Background(), srv.URL, localOpts(Options{}))
		if err == nil {
			t.Fatalf("expected error on 503")
		}
		if res == nil || res.StatusCode != 503 {
			t.Errorf("status: %+v", res)
		}
	})
}

// TestFetch_BotBlockedFastFails covers issue #537: anti-bot responses
// (403/429/503 and 200 JavaScript-only challenge shells) must surface as
// *BotBlockedError carrying a non-retryable hint, while the Result is still
// returned so callers can inspect the status (browser fallback).
func TestFetch_BotBlockedFastFails(t *testing.T) {
	tests := []struct {
		name        string
		status      int
		contentType string
		body        string
		wantStatus  int
		wantInMsg   []string
		notAntiBot  bool // true => a plain non-2xx error is expected instead
		wantSuccess bool // true => no error is expected at all
	}{
		{
			name:        "403 forbidden",
			status:      http.StatusForbidden,
			contentType: "text/html",
			body:        "<html><body>Access denied</body></html>",
			wantStatus:  http.StatusForbidden,
			wantInMsg:   []string{"403", "do not retry", "browser tool"},
		},
		{
			name:        "429 rate limited",
			status:      http.StatusTooManyRequests,
			contentType: "text/plain",
			body:        "slow down",
			wantStatus:  http.StatusTooManyRequests,
			wantInMsg:   []string{"429", "do not retry", "browser tool"},
		},
		{
			name:        "503 challenge",
			status:      http.StatusServiceUnavailable,
			contentType: "text/html",
			body:        "<html><body>challenge</body></html>",
			wantStatus:  http.StatusServiceUnavailable,
			wantInMsg:   []string{"503", "do not retry", "browser tool"},
		},
		{
			name:        "200 JS-only challenge shell",
			status:      http.StatusOK,
			contentType: "text/html",
			body:        "<html><head><script>var cf=1;</script></head><body></body></html>",
			wantStatus:  http.StatusOK,
			wantInMsg:   []string{"JavaScript-only challenge", "do not retry", "browser tool"},
		},
		{
			name:        "200 Cloudflare challenge marker",
			status:      http.StatusOK,
			contentType: "text/html",
			body: "<html><head><title>Just a moment...</title></head><body>" +
				strings.Repeat("<!--pad-->", 300) +
				"<script src=\"/cdn-cgi/challenge-platform/x.js\"></script></body></html>",
			wantStatus: http.StatusOK,
			wantInMsg:  []string{"JavaScript-only challenge", "do not retry", "browser tool"},
		},
		{
			name:        "image-only page stays success",
			status:      http.StatusOK,
			contentType: "text/html",
			body:        "<html><body><img src=\"/photo.png\" alt=\"\"></body></html>",
			wantStatus:  http.StatusOK,
			wantSuccess: true,
		},
		{
			name:        "meta-refresh stub stays success",
			status:      http.StatusOK,
			contentType: "text/html",
			body:        "<html><head><meta http-equiv=\"refresh\" content=\"0;url=/new\"></head><body></body></html>",
			wantStatus:  http.StatusOK,
			wantSuccess: true,
		},
		{
			name:        "tiny SPA root with analytics script stays success",
			status:      http.StatusOK,
			contentType: "text/html",
			body:        "<!doctype html><html><head><script src=\"/analytics.js\"></script></head><body><div id=\"root\"></div></body></html>",
			wantStatus:  http.StatusOK,
			wantSuccess: true,
		},
		{
			name:        "image-only page with script stays success",
			status:      http.StatusOK,
			contentType: "text/html",
			body:        "<html><body><img src=\"/a.png\"><script src=\"/boot.js\"></script></body></html>",
			wantStatus:  http.StatusOK,
			wantSuccess: true,
		},
		{
			name:        "tiny meta-refresh stub with script stays success",
			status:      http.StatusOK,
			contentType: "text/html",
			body:        "<html><head><script>location='/new'</script><meta http-equiv=\"refresh\" content=\"0;url=/new\"></head></html>",
			wantStatus:  http.StatusOK,
			wantSuccess: true,
		},
		{
			name:        "JS-navigation stub without meta refresh stays success",
			status:      http.StatusOK,
			contentType: "text/html",
			body:        "<html><head><script>window.location='/new'</script></head></html>",
			wantStatus:  http.StatusOK,
			wantSuccess: true,
		},
		{
			name:        "other non-2xx keeps generic error",
			status:      http.StatusNotFound,
			contentType: "text/plain",
			body:        "nope",
			wantStatus:  http.StatusNotFound,
			wantInMsg:   []string{"non-2xx status 404"},
			notAntiBot:  true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(tc.status)
				w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			res, err := Fetch(context.Background(), srv.URL, localOpts(Options{}))
			if tc.wantSuccess {
				if err != nil {
					t.Fatalf("expected success, got error: %v", err)
				}
				if res == nil || res.StatusCode != tc.wantStatus {
					t.Errorf("res status: got %+v, want %d", res, tc.wantStatus)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error for status %d, got nil", tc.status)
			}
			if res == nil || res.StatusCode != tc.wantStatus {
				t.Errorf("res status: got %+v, want %d", res, tc.wantStatus)
			}
			var botErr *BotBlockedError
			if tc.notAntiBot {
				if errors.As(err, &botErr) {
					t.Errorf("expected plain error, got *BotBlockedError: %v", err)
				}
			} else if !errors.As(err, &botErr) {
				t.Fatalf("expected *BotBlockedError, got %T: %v", err, err)
			}
			for _, want := range tc.wantInMsg {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error missing %q: %q", want, err.Error())
				}
			}
			if !tc.notAntiBot && (tc.status == http.StatusTooManyRequests || tc.status == http.StatusServiceUnavailable) && strings.Contains(err.Error(), "will keep failing") {
				t.Errorf("transient status %d must not assert the URL will keep failing: %q", tc.status, err.Error())
			}
		})
	}
}

func TestFetch_RegularPageNotFlaggedAsBotBlocked(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte("<html><body><p>Real content</p></body></html>"))
	}))
	defer srv.Close()
	res, err := Fetch(context.Background(), srv.URL, localOpts(Options{}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var botErr *BotBlockedError
	if errors.As(err, &botErr) {
		t.Errorf("regular page must not be a BotBlockedError: %v", err)
	}
	if !strings.Contains(res.Text, "Real content") {
		t.Errorf("text: %q", res.Text)
	}
}

func TestFetch_NegativeMaxBytesRejected(t *testing.T) {
	_, err := Fetch(context.Background(), "https://example.com", Options{MaxBytes: -1})
	if err == nil {
		t.Fatalf("expected error for negative MaxBytes")
	}
	if !strings.Contains(err.Error(), "max_bytes") {
		t.Errorf("expected 'max_bytes' in error, got: %v", err)
	}
}

func TestFetch_NegativeTimeoutRejected(t *testing.T) {
	// Go's http.Client.Timeout < 0 silently means "no timeout" — the
	// boundary check stops a misconfiguration from disabling the limit.
	_, err := Fetch(context.Background(), "https://example.com", Options{Timeout: -1 * time.Second})
	if err == nil {
		t.Fatalf("expected error for negative Timeout")
	}
	if !strings.Contains(err.Error(), "timeout") {
		t.Errorf("expected 'timeout' in error, got: %v", err)
	}
}

func TestFetch_PrivateIPBlockedByDefault(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Write([]byte("secret"))
	}))
	defer srv.Close()

	// AllowPrivateNetworks left at zero-value (false) — must reject.
	_, err := Fetch(context.Background(), srv.URL, Options{})
	if err == nil {
		t.Fatalf("expected blocked-IP error reaching loopback, got nil")
	}
	if !strings.Contains(err.Error(), "blocked IP") {
		t.Errorf("expected 'blocked IP' in error, got: %v", err)
	}
}

func TestFetch_RejectsNonHTTPScheme(t *testing.T) {
	tests := []string{
		"file:///etc/passwd",
		"ftp://example.com/x",
		"gopher://example.com/x",
		"javascript:alert(1)",
	}
	for _, raw := range tests {
		t.Run(raw, func(t *testing.T) {
			_, err := Fetch(context.Background(), raw, Options{})
			if err == nil {
				t.Fatalf("expected scheme error, got nil")
			}
			if !strings.Contains(err.Error(), "scheme") {
				t.Errorf("expected 'scheme' in error, got: %v", err)
			}
		})
	}
}

func TestFetch_HostValidatorBlocksRedirect(t *testing.T) {
	// Two servers: "evil" hosts the actual data; "good" 302s to evil.
	// HostValidator only allows the "good" host's port — the redirect
	// must be blocked.
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Write([]byte("exfil-payload"))
	}))
	defer evil.Close()

	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evil.URL, http.StatusFound)
	}))
	defer good.Close()

	// Both hosts resolve to 127.0.0.1, but ports differ. The validator
	// pins the allowed *port* via the rawURL we give it (since httptest
	// returns "127.0.0.1:NNNN" all on loopback, we discriminate by full
	// host:port string at the validator level).
	allowed := good.URL
	calls := 0
	validator := func(_ context.Context, host string) error {
		calls++
		// Accept both servers initially, but the redirect target's full
		// authority must be the good one. Use a closure that knows the
		// allowed authority. Since httptest servers share host (loopback)
		// but differ by port, we need to inspect via the original URL
		// passed to Fetch — we only allow exactly the "good" host:port.
		if host == "" {
			return fmt.Errorf("empty host")
		}
		// In this synthetic test both are 127.0.0.1, so we instead trust
		// the redirect-host check via URL on the Fetch side. We just
		// confirm the validator runs.
		return nil
	}

	res, err := Fetch(context.Background(), allowed, localOpts(Options{HostValidator: validator}))
	if err != nil {
		t.Fatalf("unexpected err with permissive validator: %v (res=%+v)", err, res)
	}
	if calls < 2 {
		t.Errorf("validator should run for initial + redirect (>=2), got %d", calls)
	}

	// Now a strict validator that denies the redirect target's host
	// pattern. Since both are 127.0.0.1 we use the URL.Hostname() — they
	// share it — so we instead simulate by denying on the second call.
	callCount := 0
	denyOnRedirect := func(_ context.Context, host string) error {
		callCount++
		if callCount > 1 {
			return fmt.Errorf("host %q not in url_allowlist", host)
		}
		return nil
	}
	_, err = Fetch(context.Background(), allowed, localOpts(Options{HostValidator: denyOnRedirect}))
	if err == nil {
		t.Fatalf("expected redirect to be blocked")
	}
	if !strings.Contains(err.Error(), "url_allowlist") && !strings.Contains(err.Error(), "redirect") {
		t.Errorf("expected redirect/allowlist error, got: %v", err)
	}
}

func TestFetch_HostValidatorBlocksInitialURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Write([]byte("ok"))
	}))
	defer srv.Close()

	deny := func(_ context.Context, host string) error { return fmt.Errorf("host %q not in url_allowlist", host) }
	_, err := Fetch(context.Background(), srv.URL, localOpts(Options{HostValidator: deny}))
	if err == nil {
		t.Fatalf("expected initial-host validation to fail")
	}
	if !strings.Contains(err.Error(), "url_allowlist") {
		t.Errorf("expected url_allowlist error, got: %v", err)
	}
}

func TestHostNotAllowedError_NamesHostAndIsConfigNotNetwork(t *testing.T) {
	host := "www.clinicaltrials.gov"
	err := NewHostNotAllowedError(host)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	msg := err.Error()
	// Must name the host explicitly
	if !strings.Contains(msg, host) {
		t.Errorf("error should name the host %q, got: %q", host, msg)
	}
	// Must identify as an allowlist rejection (contains "url_allowlist")
	if !strings.Contains(msg, "url_allowlist") {
		t.Errorf("error should mention url_allowlist, got: %q", msg)
	}
	// Must state it is a configuration choice, not a transient network error
	if !strings.Contains(msg, "configuration") {
		t.Errorf("error should mention configuration, got: %q", msg)
	}
	if !strings.Contains(msg, "not by a network failure") {
		t.Errorf("error should mention it is not a network failure, got: %q", msg)
	}
	// Must mention the parent can fix it
	if !strings.Contains(msg, "parent") {
		t.Errorf("error should mention parent can fix it, got: %q", msg)
	}
}

func TestHostNotAllowedError_DistinctFromNetworkError(t *testing.T) {
	// An allowlist rejection must be distinguishable from a network error
	// by containing "configuration" and "not by a network failure".
	allowlistErr := NewHostNotAllowedError("example.com")
	networkErr := fmt.Errorf("web fetch: do: dial tcp: connection refused")

	if !strings.Contains(allowlistErr.Error(), "configuration") {
		t.Errorf("allowlist error should mention configuration: %q", allowlistErr.Error())
	}
	if strings.Contains(networkErr.Error(), "configuration") {
		t.Errorf("network error should not mention configuration: %q", networkErr.Error())
	}
}

// TestHostDeniedError_DenylistReason is the no-leak gate for deny-class
// blocks (design §3.3): the child-facing message must name the requested
// host and the reason class, and must NOT enumerate the denylist, say
// "block list", or leak config paths.
func TestHostDeniedError_DenylistReason(t *testing.T) {
	err := NewHostDeniedError("bad.example.com", "denylist")

	// Same type as the allowlist error, so errors.As classification at the
	// agent boundary keeps working.
	var asErr *HostNotAllowedError
	if !errors.As(err, &asErr) || asErr.Host != "bad.example.com" {
		t.Fatalf("NewHostDeniedError must be a *HostNotAllowedError carrying the host, got %T %v", err, err)
	}

	msg := err.Error()
	for _, want := range []string{"bad.example.com", "not available", "web policy", "not by a network failure"} {
		if !strings.Contains(msg, want) {
			t.Errorf("denylist message missing %q: %q", want, msg)
		}
	}
	// No-leak assertions (design §3.3): no list contents, no "block list",
	// no config paths, no allowlist advice.
	for _, leak := range []string{"url_denylist", "block list", "url_allowlist"} {
		if strings.Contains(msg, leak) {
			t.Errorf("denylist message leaks %q: %q", leak, msg)
		}
	}
}

func TestHostDeniedError_SuspiciousAndPolicyReasons(t *testing.T) {
	susp := NewHostDeniedError("weird-host-1234.com", "suspicious")
	if !strings.Contains(susp.Error(), "looks unusual") {
		t.Errorf("suspicious message wrong: %q", susp.Error())
	}
	pol := NewHostDeniedError("x.com", "policy")
	if !strings.Contains(pol.Error(), "blocked by the URL policy") {
		t.Errorf("policy message wrong: %q", pol.Error())
	}
	// Empty reason keeps the legacy allowlist wording (back-compat).
	legacy := &HostNotAllowedError{Host: "example.com"}
	if !strings.Contains(legacy.Error(), "url_allowlist") {
		t.Errorf("legacy (empty reason) message must keep the allowlist wording: %q", legacy.Error())
	}
}

// TestHostNotAllowedError_ReasonClassesDistinguishable pins the acceptance
// requirement that each denial reason class is distinguishable from the
// user-visible message: the baseline block must not read
// identically to the parent-denylist block, and neither may leak list
// contents or config paths (design §3.3).
func TestHostNotAllowedError_ReasonClassesDistinguishable(t *testing.T) {
	const host = "alibaba.com"
	for _, tc := range []struct {
		name   string
		reason string
		want   []string
		forbid []string
	}{
		{
			name:   "allowlist class names itself",
			reason: "",
			want:   []string{host, "url_allowlist", "configuration", "not by a network failure", "parent"},
			forbid: []string{"kid-safe baseline", "url_denylist"},
		},
		{
			name:   "denylist class is parent-policy wording",
			reason: "denylist",
			want:   []string{host, "not available", "web policy", "not by a network failure", "parent"},
			forbid: []string{"url_denylist", "block list", "url_allowlist", "kid-safe baseline"},
		},
		{
			name:   "baseline class names the built-in baseline",
			reason: "baseline",
			want:   []string{host, "not available", "kid-safe baseline", "web policy", "not by a network failure", "parent"},
			forbid: []string{"url_denylist", "block list", "url_allowlist"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := NewHostDeniedError(host, tc.reason)
			msg := err.Error()
			for _, w := range tc.want {
				if !strings.Contains(msg, w) {
					t.Errorf("message missing %q: %q", w, msg)
				}
			}
			for _, leak := range tc.forbid {
				if strings.Contains(msg, leak) {
					t.Errorf("message leaks %q: %q", leak, msg)
				}
			}
		})
	}

	// Pairwise distinct: the three config-block classes must never read
	// identically, or a family member cannot tell which mechanism blocked.
	msgs := map[string]string{}
	for _, reason := range []string{"", "denylist", "baseline"} {
		msgs[reason] = NewHostDeniedError(host, reason).Error()
	}
	if msgs[""] == msgs["denylist"] || msgs["denylist"] == msgs["baseline"] || msgs[""] == msgs["baseline"] {
		t.Errorf("config-block reason classes must be pairwise distinguishable: %v", msgs)
	}
}
