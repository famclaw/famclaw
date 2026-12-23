package webfetch

import (
	"context"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const defaultMaxBytes = 256 * 1024
const defaultTimeout = 15 * time.Second
const defaultUserAgent = "famclaw-webfetch/1 (+https://github.com/famclaw/famclaw)"

// HostNotAllowedError is returned when a host is rejected by the URL policy
// (allowlist or denylist) — a configuration decision, not a transient network
// failure. The message names only the requested host plus the reason class,
// never the list contents, so the LLM (and thus the family chat) can tell it
// apart from a real connectivity error without leaking configuration (design
// §3.3 no-leak rule).
//
// Callers should construct it via NewHostNotAllowedError (allowlist
// rejection, legacy message) or NewHostDeniedError (deny-class rejection) so
// that errors.As can distinguish it from genuine network failures.
type HostNotAllowedError struct {
	Host string
	// Reason is the policy reason class: "" or "allowlist" (allowlist
	// rejection — legacy wording), "denylist" (parent-added deny entry),
	// "baseline" (bundled kid-unsafe baseline), "suspicious" (offline
	// detector verdict), or "policy" (generic). It drives the message
	// wording only; it is never the list contents.
	Reason string
}

func (e *HostNotAllowedError) Error() string {
	switch e.Reason {
	case "allowlist", "":
		// Parent-maintained allowlist mode; "" is the legacy back-compat
		// value. Enumerated explicitly (PR-Agent finding adf817ce10d5) so
		// `default` stays a true fallback instead of silently reporting an
		// unknown reason as an allowlist block. The allowlist is a
		// parent-maintained allow-set the parent edits to fix this, so
		// naming the config key here is correct (and historical).
		return fmt.Sprintf(`host %q is not on the URL allowlist (tools.web_fetch.url_allowlist): access was blocked by configuration, not by a network failure. A parent can add this host to tools.web_fetch.url_allowlist to permit it`, e.Host)
	case "denylist":
		// Kid-safe neutral message (design §3.3): names the requested host and
		// the family web-policy block. Never says "on the block list", never
		// enumerates entries, never names config paths.
		return fmt.Sprintf(`host %q is not available on this family's FamClaw (blocked by the family's web policy, not by a network failure). If you think it should be available, ask a parent`, e.Host)
	case "baseline":
		// Distinguished from the parent-denylist wording so a family member can
		// tell WHICH mechanism blocked the host: the bundled
		// kid-safe baseline is famclaw's built-in safety layer, not a
		// parent-maintained entry. Same no-leak rules (design §3.3): names the
		// host and the reason class, never enumerates entries, never names
		// config paths.
		return fmt.Sprintf(`host %q is not available on this family's FamClaw (blocked by the built-in kid-safe baseline of the family's web policy, not by a network failure). If you think it should be available, ask a parent`, e.Host)
	case "suspicious":
		return fmt.Sprintf(`host %q looks unusual, so it was not opened (family web policy, not a network failure). A parent can allow it if they approve`, e.Host)
	case "policy":
		return fmt.Sprintf(`host %q was blocked by the URL policy (a configuration decision, not a network failure)`, e.Host)
	default:
		// Unrecognized reason class: never misattribute the blocking
		// mechanism. Neutral family-web-policy wording, same no-leak rules
		// (design §3.3).
		return fmt.Sprintf(`host %q is not available on this family's FamClaw (blocked by the family's web policy configuration, not by a network failure). If you think it should be available, ask a parent`, e.Host)
	}
}

// BotBlockedError is returned when the remote site answered with an
// anti-bot response (HTTP 403/429/503, or a 200 JavaScript-only challenge
// shell with no readable text). Retrying the same URL immediately is
// usually futile, so the message tells the model not to retry and to fall
// back to the browser tool or search snippets instead (issue #537). For
// the often-transient 429/503 it avoids asserting that the URL will keep
// failing. Callers distinguish it from genuine network failures with
// errors.As.
type BotBlockedError struct {
	StatusCode int
}

func (e *BotBlockedError) Error() string {
	if e.StatusCode == http.StatusOK {
		return "site returned a page with no readable text (typically a JavaScript-only challenge shell, but possibly just an empty page): do not retry this URL. Use the browser tool if available, or answer concisely from search snippets"
	}
	if e.StatusCode == http.StatusTooManyRequests || e.StatusCode == http.StatusServiceUnavailable {
		// 429/503 are often transient (rate-limit window, overload, deploy
		// blip), so do not assert as fact that the URL will keep failing —
		// just discourage repeated immediate retries.
		return fmt.Sprintf("site refused the fetch (HTTP %d, often a transient rate-limit or overload response): do not retry repeatedly right now. Use the browser tool if available, or answer concisely from search snippets", e.StatusCode)
	}
	return fmt.Sprintf("site blocked the fetch (HTTP %d anti-bot response): do not retry this URL, it will keep failing. Use the browser tool if available, or answer concisely from search snippets", e.StatusCode)
}

// isAntiBotStatus reports whether an HTTP status is the kind of
// anti-bot/bot-block response that will not succeed on retry (issue #537).
// Deliberately distinct from the agent package's browser-fallback predicate:
// 503 is anti-bot here, but the browser fallback must not fire for 5xx.
func isAntiBotStatus(status int) bool {
	return status == http.StatusForbidden ||
		status == http.StatusTooManyRequests ||
		status == http.StatusServiceUnavailable
}

// challengeMarkers are case-insensitive substrings characteristic of common
// anti-bot / JavaScript challenge pages (Cloudflare and similar). Matching is
// only done against bodies that yielded no readable text.
var challengeMarkers = []string{
	"just a moment",
	"cf-browser-verification",
	"challenge-platform",
	"cdn-cgi/challenge",
	"checking your browser",
	"attention required",
	"ddos-guard",
}

// challengeShellMaxBytes bounds the script-only-stub heuristic: interstitial
// shells are tiny, while an ordinary (text-free) page with an analytics
// script tag is usually larger.
const challengeShellMaxBytes = 2048

// challengeShellExclusions are markers of ORDINARY tiny pages (client-side
// rendered SPA roots, image galleries, meta-refresh or JS redirects,
// noscript fallbacks). A small script-carrying body containing any of them
// is not classified as a challenge shell, so legitimate text-free pages
// keep the previous success-with-empty-text behavior.
var challengeShellExclusions = []string{
	"<div",
	"<img",
	"<noscript",
	"<meta http-equiv",
	"location=",
	"location.href",
	"location.replace",
}

// looksLikeChallengeShell reports whether a text-free HTML body is a
// JavaScript challenge shell rather than an ordinary text-free page (e.g.
// image-only pages, meta-refresh stubs, SPA roots). It requires either a
// known challenge marker, or a very small body carrying a <script> tag
// with no ordinary page markup (see challengeShellExclusions).
func looksLikeChallengeShell(body []byte) bool {
	lower := strings.ToLower(string(body))
	for _, m := range challengeMarkers {
		if strings.Contains(lower, m) {
			return true
		}
	}
	if len(body) > challengeShellMaxBytes || !strings.Contains(lower, "<script") {
		return false
	}
	for _, x := range challengeShellExclusions {
		if strings.Contains(lower, x) {
			return false
		}
	}
	return true
}

// NewHostNotAllowedError creates a HostNotAllowedError for the given host
// with the legacy allowlist reason (empty Reason preserves the historical
// message for back-compat with existing errors.As callers and messages).
func NewHostNotAllowedError(host string) *HostNotAllowedError {
	return &HostNotAllowedError{Host: host}
}

// NewHostDeniedError creates a HostNotAllowedError carrying a deny-class
// reason (e.g. "denylist", "baseline", "suspicious") so the butler-facing
// message is chosen precisely without leaking the full list (design §1.2,
// §3.3). It is the SAME type as NewHostNotAllowedError so all
// errors.As(*webfetch.HostNotAllowedError) classification sites keep working.
func NewHostDeniedError(host, reason string) *HostNotAllowedError {
	return &HostNotAllowedError{Host: host, Reason: reason}
}

// defaultAllowedTypes returns a fresh slice each call so callers cannot
// mutate a shared package-level default. Project policy: no global state.
func defaultAllowedTypes() []string {
	return []string{"text/html", "text/plain", "application/json", "application/xhtml+xml", "application/pdf"}
}

// Options controls a single Fetch call.
type Options struct {
	MaxBytes     int64
	Timeout      time.Duration
	AllowedTypes []string
	UserAgent    string

	// HostValidator, if non-nil, is invoked for the initial URL host AND
	// every redirect target host. Returning a non-nil error aborts the
	// fetch. Callers use this to enforce per-host allowlists across
	// redirects (preventing an allowed host from 302-ing to a disallowed
	// one).
	HostValidator func(ctx context.Context, host string) error

	// AllowPrivateNetworks disables the default DNS-resolution-time IP
	// guard that rejects loopback, private (RFC1918/ULA), link-local,
	// multicast, and unspecified addresses. Test-only seam — production
	// callers must leave this false to prevent SSRF into the home LAN.
	AllowPrivateNetworks bool
}

// Result carries the fetch outcome.
type Result struct {
	URL         string `json:"url"`
	StatusCode  int    `json:"status_code"`
	ContentType string `json:"content_type"`
	// Bytes is the size of the fetched content in transferred (wire) bytes.
	// It is intended for operator logging only — not for cache or quota
	// accounting. On the HTTP fetch path it is the response-body (wire) byte
	// count (capped at MaxBytes when truncated); on the browser-fallback
	// path it is the navigated page's HTTP response body size — the
	// Content-Length header, or the sum of the chunk payloads for a chunked
	// transfer-encoding response — as reported by the browser. It is never
	// the extracted-text length. See issue #246.
	Bytes     int64  `json:"bytes"`
	Truncated bool   `json:"truncated"`
	Text      string `json:"text"`
}

// Fetch retrieves rawURL with the given options. Initial scheme is checked
// (http/https only); HostValidator is applied to the initial host and to
// every redirect target; the dialer rejects private/loopback/link-local IPs
// unless opts.AllowPrivateNetworks is set.
func Fetch(ctx context.Context, rawURL string, opts Options) (*Result, error) {
	if opts.MaxBytes < 0 {
		return nil, fmt.Errorf("web fetch: max_bytes must be >= 0 (got %d)", opts.MaxBytes)
	}
	if opts.Timeout < 0 {
		return nil, fmt.Errorf("web fetch: timeout must be >= 0 (got %s)", opts.Timeout)
	}
	if opts.MaxBytes == 0 {
		opts.MaxBytes = defaultMaxBytes
	}
	if opts.Timeout == 0 {
		opts.Timeout = defaultTimeout
	}
	if len(opts.AllowedTypes) == 0 {
		opts.AllowedTypes = defaultAllowedTypes()
	}
	if opts.UserAgent == "" {
		opts.UserAgent = defaultUserAgent
	}

	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("web fetch: parse url: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, fmt.Errorf("web fetch: scheme %q not allowed", parsed.Scheme)
	}
	if opts.HostValidator != nil {
		if err := opts.HostValidator(ctx, parsed.Hostname()); err != nil {
			return nil, err
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("web fetch: build request: %w", err)
	}
	req.Header.Set("User-Agent", opts.UserAgent)

	// Proxy is intentionally nil. http.ProxyFromEnvironment would let
	// HTTP(S)_PROXY env vars route the connection through an external
	// proxy, which would bypass safeDialContext's private-IP / DNS
	// rebinding guard — the proxy, not our dialer, would decide where
	// the connection actually terminates. Direct connections only.
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           safeDialContext(opts.AllowPrivateNetworks),
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          10,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   opts.Timeout,
		ExpectContinueTimeout: 1 * time.Second,
	}

	client := &http.Client{
		Timeout:   opts.Timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("too many redirects")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return fmt.Errorf("redirect to disallowed scheme %q", req.URL.Scheme)
			}
			if opts.HostValidator != nil {
				if err := opts.HostValidator(req.Context(), req.URL.Hostname()); err != nil {
					return fmt.Errorf("redirect blocked: %w", err)
				}
			}
			return nil
		},
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("web fetch: do: %w", err)
	}
	defer resp.Body.Close()

	// resp.Request.URL is the final URL after redirects — accurate for
	// audit trails. Fall back to rawURL if the transport didn't populate
	// it (defensive — current Go always sets it for client.Do results).
	finalURL := rawURL
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}
	res := &Result{
		URL:         finalURL,
		StatusCode:  resp.StatusCode,
		ContentType: resp.Header.Get("Content-Type"),
	}

	mediaType, _, mtErr := mime.ParseMediaType(res.ContentType)
	if mtErr != nil {
		mediaType = res.ContentType
	}

	allowed := false
	for _, t := range opts.AllowedTypes {
		if t == mediaType {
			allowed = true
			break
		}
	}
	if !allowed {
		return res, fmt.Errorf("web fetch: content type %q not allowed", mediaType)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if isAntiBotStatus(resp.StatusCode) {
			// Non-retryable hint (issue #537): the same URL will keep
			// failing, so tell the model not to retry it. The Result is
			// still returned so callers (e.g. the agent's browser
			// fallback) can inspect the status.
			return res, &BotBlockedError{StatusCode: resp.StatusCode}
		}
		return res, fmt.Errorf("web fetch: non-2xx status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, opts.MaxBytes+1))
	if err != nil {
		return res, fmt.Errorf("web fetch: read body: %w", err)
	}

	if int64(len(body)) > opts.MaxBytes {
		res.Truncated = true
		body = body[:opts.MaxBytes]
	}
	res.Bytes = int64(len(body))

	switch mediaType {
	case "text/html", "application/xhtml+xml":
		text, err := ExtractText(body)
		if err != nil {
			return res, fmt.Errorf("web fetch: extract: %w", err)
		}
		if strings.TrimSpace(text) == "" && looksLikeChallengeShell(body) {
			// A 2xx HTML page with no readable text whose body carries an
			// anti-bot challenge marker (or is a tiny script-only stub) is
			// a JavaScript challenge shell (issue #537). Surface it as the
			// same non-retryable hint so the model does not burn retries.
			// Pages that are merely text-free (image-only pages, meta-refresh
			// stubs) keep returning success with empty text.
			return res, &BotBlockedError{StatusCode: resp.StatusCode}
		}
		res.Text = text
	case "application/pdf":
		text, err := ExtractPDFText(body)
		if err != nil {
			if res.Truncated {
				// A body cut at MaxBytes loses the xref table at the end
				// of the file, so a partial PDF cannot be parsed. Say so
				// explicitly — the cap was applied (Truncated above), and
				// this is a size problem, not a network or page problem.
				return res, fmt.Errorf("web fetch: pdf is larger than the %d-byte cap and a truncated PDF cannot be parsed: fetch a smaller document or raise tools.web_fetch.max_bytes", opts.MaxBytes)
			}
			return res, err
		}
		res.Text = text
	default:
		res.Text = string(body)
	}

	return res, nil
}

// safeDialContext returns a DialContext that rejects private, loopback,
// link-local, multicast, and unspecified IPs unless allowPrivate is true.
// Defends against SSRF into the home LAN where routers, NAS, Home
// Assistant, and other services run on private ranges.
func safeDialContext(allowPrivate bool) func(ctx context.Context, network, addr string) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	if allowPrivate {
		return dialer.DialContext
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("web fetch: split host:port %q: %w", addr, err)
		}
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("web fetch: resolve %q: %w", host, err)
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("web fetch: no addresses resolved for host %q", host)
		}
		// Vet every resolved IP. If any one is in a blocked range, refuse
		// the entire request (fail-closed: a host that resolves to both
		// public and LAN addresses must not be reachable, since DNS
		// could shift to the LAN entry between connections).
		vetted := make([]net.IP, 0, len(ips))
		for _, ipa := range ips {
			if blockedIP(ipa.IP) {
				return nil, fmt.Errorf("web fetch: blocked IP %s for host %q", ipa.IP, host)
			}
			vetted = append(vetted, ipa.IP)
		}
		// Try each vetted IP in turn so the standard A/AAAA fallback
		// works when the first address is unreachable. Dial the IP
		// directly (not the hostname) so the connection target is the
		// one we already vetted — avoids a DNS-rebinding race.
		var lastErr error
		for _, ip := range vetted {
			conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		return nil, fmt.Errorf("web fetch: dial %q: %w", host, lastErr)
	}
}

// blockedIP reports whether the given IP falls in a range web_fetch must
// not reach: loopback, private (RFC1918 / RFC4193 ULA), link-local,
// multicast, or unspecified.
func blockedIP(ip net.IP) bool {
	return ip.IsLoopback() ||
		ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() ||
		ip.IsUnspecified()
}
