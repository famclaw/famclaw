package gateway

import "strings"

// MentionsToken reports whether text contains token as a standalone,
// case-insensitive token with a word-character boundary on both sides, so
// neither "@botnameX" nor "anna@botname.example" counts as a mention of
// "@botname", and "fam" does not fire on "family". Matching folds each
// candidate in place instead of lowercasing the whole text, so offsets
// always index the original string even when case-folding changes its
// byte length (e.g. "İ").
func MentionsToken(text, token string) bool {
	if token == "" {
		return false
	}
	for i := 0; i+len(token) <= len(text); i++ {
		if !strings.EqualFold(text[i:i+len(token)], token) {
			continue
		}
		end := i + len(token)
		leftOK := i == 0 || !isWordChar(text[i-1])
		rightOK := end == len(text) || !isWordChar(text[end])
		if leftOK && rightOK {
			return true
		}
	}
	return false
}

// StripToken removes every standalone occurrence of token from text and
// consumes exactly one space left behind by each removed token, so the
// prompt carries the question text only (issue #560). Tokens embedded in
// longer words ("famclawson", "anna@botname.example") are kept verbatim,
// and runs of spaces elsewhere in the text (pasted code, aligned tables)
// are preserved. When the text consists solely of the token (a
// mention-only message), the original text is returned so the turn is
// never dispatched with empty content.
func StripToken(text, token string) string {
	if token == "" {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	i := 0
	for i < len(text) {
		if i+len(token) <= len(text) && strings.EqualFold(text[i:i+len(token)], token) {
			end := i + len(token)
			leftOK := i == 0 || !isWordChar(text[i-1])
			rightOK := end == len(text) || !isWordChar(text[end])
			if leftOK && rightOK {
				i = end
				if i < len(text) && text[i] == ' ' {
					i++
				}
				continue
			}
		}
		b.WriteByte(text[i])
		i++
	}
	stripped := strings.TrimSpace(b.String())
	if stripped == "" {
		return text
	}
	return stripped
}

// isWordChar reports whether c continues a word, used as the boundary
// guard for mention/trigger matching (Telegram usernames are
// [A-Za-z0-9_], and trigger names use the same rule).
func isWordChar(c byte) bool {
	return c == '_' ||
		(c >= '0' && c <= '9') ||
		(c >= 'a' && c <= 'z') ||
		(c >= 'A' && c <= 'Z')
}
