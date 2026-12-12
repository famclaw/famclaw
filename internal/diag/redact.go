// Package diag provides self-diagnostics: MCP call tracing, tool health
// reporting, plain-language failure explanations, and strict secret
// redaction for anything that leaves the process through a diagnostic
// surface (chat admin tool, /api/diagnostics, captured log lines).
package diag

import "regexp"

// Redaction markers substituted for sensitive content. Diagnostics keep
// their structure ("token=<redacted>") so operators can see WHAT kind of
// secret appeared without ever seeing the secret itself.
const (
	redactedText = "<redacted>"
	redactedURL  = "<url>"
	redactedMail = "<email>"
)

// secretKeyValueRe matches secret-like assignments in free text:
// "api_key=abc123", 'password: "hunter2"', Authorization: Bearer-style
// headers, tokens, credentials, cookies and PINs. The key list is
// deliberately broad — over-redaction in a diagnostic string is
// acceptable, under-redaction is a leak.
var secretKeyValueRe = regexp.MustCompile(`(?i)\b(api[_-]?key|apikey|access[_-]?token|refresh[_-]?token|id[_-]?token|auth[_-]?token|token|client[_-]?secret|password|passwd|pwd|pass|credential|credentials|private[_-]?key|access[_-]?key|secret[_-]?key|session[_-]?key|session|cookie|x-api-key|authorization|auth|hmac[_-]?secret|hmac|pin)(["']?\s*[:=]\s*)("[^"]*"|'[^']*'|[^\s,;]+)`)

// bearerRe matches Authorization header values ("Bearer <token>",
// "Bot <token>") that services embed in error strings.
var bearerRe = regexp.MustCompile(`(?i)\b(bearer|bot)\s+[A-Za-z0-9\-_\./+=]{8,}`)

// knownTokenRe matches vendor token shapes that appear even without a
// "key=" label: OpenAI-style sk- keys, GitHub tokens, Slack tokens,
// Google API keys, Telegram bot tokens (numeric id : 35-char secret).
var knownTokenRe = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9\-_]{8,}|ghp_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|xox[baprs]-[A-Za-z0-9\-]{8,}|AIza[0-9A-Za-z\-_]{20,}|ya29\.[0-9A-Za-z\-_]{10,}|\d{8,10}:[A-Za-z0-9_\-]{35})\b`)

// urlRe matches any http(s) URL. URLs can embed credentials (user:pass@),
// tokens in the path (webhooks, Telegram bot API) or session ids in the
// query, so every URL in diagnostic text is replaced wholesale.
var urlRe = regexp.MustCompile(`\bhttps?://[^\s"'<>\]\)]+`)

// emailRe matches email addresses in free text.
var emailRe = regexp.MustCompile(`\b[A-Za-z0-9._%+\-]+@[A-Za-z0-9\-]+(?:\.[A-Za-z0-9\-]+)+\b`)

// Redact replaces every secret-shaped substring in s with a fixed marker:
// URLs → <url>, emails → <email>, tokens and secret-like key=value pairs →
// <redacted>. It is applied at every diagnostic boundary (trace records,
// captured log lines, health reports) so no API key, token, URL, email or
// password can reach a chat reply or the dashboard.
func Redact(s string) string {
	s = knownTokenRe.ReplaceAllString(s, redactedText)
	s = urlRe.ReplaceAllString(s, redactedURL)
	s = emailRe.ReplaceAllString(s, redactedMail)
	s = bearerRe.ReplaceAllString(s, "$1 "+redactedText)
	s = secretKeyValueRe.ReplaceAllString(s, "$1$2"+redactedText)
	return s
}

// RedactError returns the error's message with Redact applied, or the empty
// string for a nil error. Diagnostic surfaces must render errors only
// through this (or explain.Classify), never the raw Error() text.
func RedactError(err error) string {
	if err == nil {
		return ""
	}
	return Redact(err.Error())
}
