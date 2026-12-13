package diag

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"syscall"
)

// Failure classes used by Classify and PlainExplanation. The class names
// are stable identifiers shown in the health dashboard and traces; the
// explanations are the plain-language sentences family members see.
const (
	ClassTimeout           = "timeout"
	ClassConnectionRefused = "connection_refused"
	ClassConnectionReset   = "connection_reset"
	ClassTLS               = "tls_certificate"
	ClassAuth              = "authentication"
	ClassNotFound          = "not_found"
	ClassRateLimited       = "rate_limited"
	ClassPermission        = "permission_denied"
	ClassSandbox           = "sandbox_blocked"
	ClassCancelled         = "cancelled"
	ClassUnavailable       = "unavailable"
	ClassUnknown           = "unknown"
)

// httpStatusRe matches HTTP status codes only in a status-shaped context:
// preceded by "http" (HTTP/1.1 404), "status", "status code", "code",
// "returned", "responded with", "got", "error", or wrapped in parentheses
// ("(403)"). Bare digit substrings are never matched — "call failed after
// 4030ms" contains "403" but must not classify as authentication — so
// prose numbers can never drive a confidently wrong class.
var httpStatusRe = regexp.MustCompile(`(?i)(?:\b(?:http(?:/[\d.]+)?|status(?:[\s_-]*code)?|code|returned|responded(?:\s+with)?|got|error)\b[\s:=]{0,4}|\()(401|403|404|429|502|503|504)\b`)

// matchHTTPStatus returns the failure class for an HTTP status code that
// appears in a status-shaped context (see httpStatusRe), or "" when the
// message carries no such code.
func matchHTTPStatus(msg string) string {
	m := httpStatusRe.FindStringSubmatch(msg)
	if m == nil {
		return ""
	}
	switch m[1] {
	case "401", "403":
		return ClassAuth
	case "404":
		return ClassNotFound
	case "429":
		return ClassRateLimited
	default: // 502, 503, 504
		return ClassUnavailable
	}
}

// Classify maps an error to a stable failure class using errors.Is for
// sentinel errors and lowercase substring matching as a fallback for
// wrapped third-party errors that do not expose sentinels. The raw error
// text is never returned or logged by the caller when a class is known.
func Classify(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return ClassTimeout
	case errors.Is(err, context.Canceled):
		return ClassCancelled
	case errors.Is(err, syscall.ECONNREFUSED):
		return ClassConnectionRefused
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE):
		return ClassConnectionReset
	case errors.Is(err, syscall.EPERM), errors.Is(err, syscall.EACCES):
		return ClassPermission
	}
	msg := strings.ToLower(err.Error())
	statusClass := matchHTTPStatus(msg)
	switch {
	case strings.Contains(msg, "timed out"), strings.Contains(msg, "deadline exceeded"), strings.Contains(msg, "timeout"):
		return ClassTimeout
	case strings.Contains(msg, "connection refused"):
		return ClassConnectionRefused
	case strings.Contains(msg, "connection reset"), strings.Contains(msg, "broken pipe"):
		return ClassConnectionReset
	case strings.Contains(msg, "x509"), strings.Contains(msg, "certificate"), strings.Contains(msg, "tls handshake"), strings.Contains(msg, "unsupported protocol"):
		return ClassTLS
	case strings.Contains(msg, "rate limit"), strings.Contains(msg, "too many requests"), statusClass == ClassRateLimited:
		return ClassRateLimited
	case strings.Contains(msg, "not found"), strings.Contains(msg, "no such file"), statusClass == ClassNotFound:
		return ClassNotFound
	case strings.Contains(msg, "landlock"), strings.Contains(msg, "seccomp"), strings.Contains(msg, "sandbox"):
		return ClassSandbox
	case strings.Contains(msg, "permission denied"), strings.Contains(msg, "operation not permitted"):
		return ClassPermission
	case strings.Contains(msg, "unauthorized"), strings.Contains(msg, "forbidden"), strings.Contains(msg, "invalid api key"), strings.Contains(msg, "invalid token"), strings.Contains(msg, "authentication"), statusClass == ClassAuth:
		return ClassAuth
	case strings.Contains(msg, "no such host"), strings.Contains(msg, "server misbehaving"), strings.Contains(msg, "connection refused by peer"), strings.Contains(msg, "unreachable"), statusClass == ClassUnavailable:
		return ClassUnavailable
	}
	return ClassUnknown
}

// explanations maps each class to a plain-language sentence a family
// member can act on. Explanations never contain the underlying
// diagnostic text (endpoint, host, cause), only the class meaning.
var explanations = map[string]string{
	ClassTimeout:           "The service did not respond in time. It may be overloaded, asleep, or unreachable — try again in a moment.",
	ClassConnectionRefused: "The connection was refused, which usually means the service is stopped or listening on a different address.",
	ClassConnectionReset:   "The connection was dropped midway. The service may have restarted or rejected the request.",
	ClassTLS:               "The secure-connection certificate was not accepted. The address or its certificate may be misconfigured.",
	ClassAuth:              "The service rejected the credentials or permission. A key, token, or password may be missing or expired.",
	ClassNotFound:          "The requested item was not found. It may have been deleted, or the name or address may be wrong.",
	ClassRateLimited:       "The service is receiving too many requests and is throttling. Wait a little and try again.",
	ClassPermission:        "Permission was denied for this operation on this machine.",
	ClassSandbox:           "The security sandbox blocked this operation. The tool may need a configuration change to run safely.",
	ClassCancelled:         "The operation was cancelled before it finished.",
	ClassUnavailable:       "The service appears to be down or unreachable right now.",
	ClassUnknown:           "Something went wrong, but the details are not classified. An administrator can inspect the server logs.",
}

// PlainExplanation returns the family-friendly sentence for a class from
// Classify. Unknown or empty classes get the generic unknown explanation
// rather than leaking raw error text.
func PlainExplanation(class string) string {
	if s, ok := explanations[class]; ok {
		return s
	}
	return explanations[ClassUnknown]
}
