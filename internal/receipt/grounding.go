package receipt

import (
	"regexp"
	"sort"
	"strings"
)

// This file closes the 0-tool-call fabrication gap in the outbound
// provenance gate. ClaimLedger.Note answers "was this answer backed by a real
// tool_ok?" but is receipt-only: a turn that called NO tool at all has no
// attempt, so Note returns "" and a fabricated confirmation would pass
// unflagged. The detectors below add the structural half of the rule: a turn
// whose answer asserts concrete external identifiers or completed external
// mutations that appear nowhere in the grounded corpus (the user's prompt and
// the conversation history) is ungrounded, regardless of language or tool
// names. They are deliberately conservative — ordinary conversational,
// knowledge, and coding answers must never fire.

var (
	// uuidRe matches canonical 8-4-4-4-12 hyphenated UUIDs.
	uuidRe = regexp.MustCompile(`\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\b`)
	// longHexRe matches 16–64 character hex runs (e.g. the 24-hex card IDs
	// seen in fabrication incidents). Shorter hex-like words are not IDs.
	longHexRe = regexp.MustCompile(`\b[0-9a-fA-F]{16,64}\b`)
	// alnumTokenRe matches candidate shortLink-style tokens: 10–40
	// alphanumeric characters. Only tokens mixing letters AND digits are
	// treated as ID candidates, so ordinary words never qualify.
	alnumTokenRe = regexp.MustCompile(`\b[A-Za-z0-9]{10,40}\b`)
	// mutationRe matches first-person completed-mutation claims in English
	// ("I deleted", "I've created", "I have sent", "I just booked"). It is
	// deliberately narrow: bare third-person or passive statements ("the card
	// was deleted") and future intentions ("I will delete") do not match, and
	// question forms ("Have I deleted anything?") are excluded by the caller.
	mutationRe = regexp.MustCompile(`(?i)\bi(?:'ve| have| just)?\s+(?:deleted|created|removed|sent|scheduled|booked|reserved|ordered|submitted|posted|published|uploaded|emailed|transferred|cancelled|canceled|registered|invited|paid|forwarded|added|saved)\b`)
)

// UngroundedIDs returns the candidate identifier tokens in answer that appear
// nowhere in the grounded corpus (joined, case-insensitive). Candidate classes
// are structural only — UUIDs, 16–64-char hex runs, and digit-dense
// shortLink-style alnum tokens — so the detector never depends on a tool
// name, provider, or natural-language semantics. The alnum class requires
// ≥2 digits, ≥2 letters, and a digit ratio strictly above 1/3, which real
// random IDs satisfy but product names (PS5Controller), version tags, and
// year-prefixed words (2026schedule) do not. Results are deduplicated and
// sorted for stable comparison in tests.
func UngroundedIDs(answer string, grounded []string) []string {
	corpus := strings.ToLower(strings.Join(grounded, "\n"))
	seen := make(map[string]bool)
	var out []string
	add := func(tok string) {
		t := strings.ToLower(tok)
		if seen[t] || strings.Contains(corpus, t) {
			return
		}
		seen[t] = true
		out = append(out, tok)
	}
	for _, re := range []*regexp.Regexp{uuidRe, longHexRe} {
		for _, m := range re.FindAllString(answer, -1) {
			add(m)
		}
	}
	// UUID spans are matched as whole units; their hyphen-separated segments
	// must not also be reported as separate shortLink-style candidates.
	uuidSpans := uuidRe.FindAllStringIndex(answer, -1)
	for _, m := range alnumTokenRe.FindAllStringIndex(answer, -1) {
		inUUID := false
		for _, u := range uuidSpans {
			if m[0] >= u[0] && m[1] <= u[1] {
				inUUID = true
				break
			}
		}
		if inUUID {
			continue
		}
		tok := answer[m[0]:m[1]]
		var digitCount, letterCount int
		for _, r := range tok {
			switch {
			case r >= '0' && r <= '9':
				digitCount++
			case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'):
				letterCount++
			}
		}
		// Real shortLink-style IDs are digit-dense. Product and model names
		// (PS5Controller), version tags (v2beta3), year-prefixed words
		// (2026schedule), and filenames carry few or no digits and must
		// never qualify: require ≥2 digits, ≥2 letters, and a digit ratio
		// strictly above 1/3.
		if digitCount >= 2 && letterCount >= 2 && digitCount*3 > len(tok) {
			add(tok)
		}
	}
	sort.Strings(out)
	return out
}

// HasUngroundedClaim reports whether answer asserts a concrete external action
// or identifier with no grounding: either an identifier token absent from the
// grounded corpus, or a first-person completed-mutation claim that the corpus
// does not already carry. Answers containing fenced code blocks are exempt —
// coding answers legitimately describe code they wrote in the reply, and the
// fabrication class this guard targets is prose confirmations of external
// state. The mutation check skips question forms ("Have I deleted anything?")
// and claims the grounded corpus already contains verbatim (truthful
// cross-turn recall of an action reported earlier).
func HasUngroundedClaim(answer string, grounded []string) bool {
	if strings.TrimSpace(answer) == "" {
		return false
	}
	if strings.Contains(answer, "```") {
		return false
	}
	corpus := strings.ToLower(strings.Join(grounded, "\n"))
	if mutationClaimUngrounded(answer, corpus) {
		return true
	}
	return len(UngroundedIDs(answer, grounded)) > 0
}

// mutationClaimUngrounded reports whether answer contains a first-person
// completed-mutation claim that is neither a question form nor present
// verbatim in the lowercased corpus.
func mutationClaimUngrounded(answer, corpus string) bool {
	for _, loc := range mutationRe.FindAllStringIndex(answer, -1) {
		// Question forms ("Have I deleted anything?") are not claims.
		prefix := strings.ToLower(strings.TrimRight(answer[:loc[0]], " \t"))
		if strings.HasSuffix(prefix, "have") || strings.HasSuffix(prefix, "has") {
			continue
		}
		// A claim the grounded corpus already carries verbatim is truthful
		// recall of an earlier, actually-reported action.
		if strings.Contains(corpus, strings.ToLower(answer[loc[0]:loc[1]])) {
			continue
		}
		return true
	}
	return false
}
