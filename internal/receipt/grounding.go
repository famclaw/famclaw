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
// whose answer asserts concrete external identifiers, completed external
// mutations, cited URLs, tool/MCP-inventory states, or task-creation
// completions that appear nowhere in the grounded corpus (the user's prompt
// and the conversation history) is ungrounded, regardless of language or tool
// names. They are deliberately conservative — ordinary conversational,
// knowledge, and coding answers must never fire.

var (
	// uuidRe matches canonical 8-4-4-4-12 hyphenated UUIDs.
	uuidRe = regexp.MustCompile(`\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\b`)
	// longHexRe matches 16–64 character hex runs (e.g. the 24-hex card IDs
	// seen in fabrication incidents). Shorter hex-like words are not IDs.
	// The class includes 0-9, so pure decimal runs also match; a match only
	// counts as an ID candidate when it carries at least one hex letter
	// (see hasHexLetter) — order/account/transaction numbers are numbers,
	// not identifiers.
	longHexRe = regexp.MustCompile(`\b[0-9a-fA-F]{16,64}\b`)
	// alnumTokenRe matches candidate shortLink-style tokens: 10–40
	// alphanumeric characters. Only tokens mixing letters AND digits are
	// treated as ID candidates, so ordinary words never qualify.
	alnumTokenRe = regexp.MustCompile(`\b[A-Za-z0-9]{10,40}\b`)
	// externalMutationRe matches first-person completed-mutation claims whose
	// verb denotes an unambiguously external action (messages, payments,
	// bookings, external data): these always fire when ungrounded.
	externalMutationRe = regexp.MustCompile(`(?i)\bi(?:'ve| have| just)?\s+(?:deleted|sent|scheduled|booked|reserved|ordered|submitted|posted|published|uploaded|emailed|transferred|cancelled|canceled|invited|paid|forwarded)\b`)
	// artifactMutationRe matches first-person completed-mutation claims whose
	// verb commonly takes in-answer content as object ("added error
	// handling", "saved the file", "created a summary"). These fire only when
	// the claim's object looks like a concrete external entity (see
	// externalObjectRe).
	artifactMutationRe = regexp.MustCompile(`(?i)\bi(?:'ve| have| just)?\s+(?:created|removed|registered|added|saved)\b`)
	// externalObjectRe matches objects denoting concrete external entities or
	// side effects ("the new event to your calendar", "a booking for
	// Saturday"). The heuristic for artifact-capable verbs is inverted on
	// purpose: in-reply content nouns are open-ended (a list, a summary, a
	// checklist, a recipe, a poem, ...), so a closed allowlist of them can
	// never be exhaustive. Artifact-capable verbs therefore default to
	// NON-external and fire only when the claim's object looks external.
	externalObjectRe = regexp.MustCompile(`(?i)\b(?:calendar|event|appointment|booking|reservation|payment|invoice|bill|order|purchase|transfer|subscription|account|contact|invite|invitation|ticket|card)\b`)
	// compactDatetimeRe matches compact ISO-8601-style timestamps (e.g.
	// 20261214T103000Z). Such tokens are digit-dense but are date/time
	// values, never identifiers, and must not qualify as alnum ID
	// candidates.
	compactDatetimeRe = regexp.MustCompile(`(?i)\d{8}T\d{4,6}Z?`)
	// fenceRe matches fenced code spans (```...```) including their markers.
	// The exemption for coding answers is scoped to these spans: only the
	// prose OUTSIDE the fence is analyzed, so a fenced snippet cannot be used
	// as a decoy to bypass the guard for fabricated prose beside it.
	fenceRe = regexp.MustCompile("(?s)```.*?```")
	// inlineCodeRe matches single-backtick inline code spans (`...`). Code
	// quoted inline in a coding answer ("return the constant `abc123`") is
	// code, not prose, and must not be analyzed as assertions.
	inlineCodeRe = regexp.MustCompile("`[^`]+`")
	// indentedBlockRe matches indented (4+ space/tab) lines — the markdown
	// form of preformatted code blocks. Like fenced spans, indented code is
	// exempt from prose analysis, but only when the line actually carries code
	// syntax (see codeSignalRe): indented markdown prose (list items,
	// blockquotes) must stay analyzable so it cannot launder a fabrication.
	indentedBlockRe = regexp.MustCompile(`(?m)^[ \t]{4,}.*$`)
	// codeSignalRe matches characters natural-language prose essentially never
	// carries but code syntax does: assignment/terminators (= ;), blocks
	// ({}[]), pipes/bitwise (|&), and the comment/arrow sequences (// :: ->).
	// An indented line carrying any of these is code and exempt from prose
	// analysis; an indented line without them is prose and stays analyzed.
	// Deliberately excluded because prose legitimately carries them: '
	// (apostrophes in "I've"), < > (blockquote and HTML markers), : and /
	// (common in prose), " (quoted text), # (hashtags and headings), @
	// (emails and handles), and \ (paths) — treating any of them as a code
	// signal reopens a bypass where indented fabricated prose hides inside
	// quotes, tags, or email addresses. Quoted CODE strings (no whitespace
	// inside, e.g. "693ef...") are still exempt via quotedCodeRe so coding
	// answers keep their false-positive exemption.
	codeSignalRe = regexp.MustCompile(`[=;{}\[\]|&]|//|::|->`)
	// quotedCodeRe matches double-quoted spans whose content carries no
	// whitespace — code string literals ("693ef2f11a20d0408b3d5159",
	// "C:\path", identifiers, URLs). Quoted spans WITH whitespace or
	// apostrophes are prose quotations and must stay analyzable. Applied
	// only inside the indented-code exemption path, so a quoted hex token in
	// ordinary prose is still flagged.
	quotedCodeRe = regexp.MustCompile(`"[A-Za-z0-9_./:@%+~=\\-]*"`)
	// inReplyRefRe matches references to content inside the answer itself
	// ("the helper below", "the following snippet"). A mutation claim whose
	// object points at in-reply content is not an external-mutation claim.
	inReplyRefRe = regexp.MustCompile(`(?i)\b(below|above|here|following|attached|enclosed)\b`)
	// interrogativeAuxRe matches a trimmed prefix that ends with an
	// interrogative auxiliary or conditional marker — subject-auxiliary
	// inversion ("Have I deleted anything?", "Should I have sent the
	// payment?", "Am I paid?") or a leading "if" clause marks a question or
	// hypothetical, not an assertion.
	interrogativeAuxRe = regexp.MustCompile(`(?i)(?:^|\s)(?:have|has|had|do|does|did|will|would|shall|should|can|could|am|is|are|was|were|might|must|if)\s*$`)
	// urlRe matches http(s) URLs cited in prose (schemes are case-
	// insensitive; containment lowercases both sides). The character class
	// excludes whitespace, quotes, angle brackets, markdown/link delimiters,
	// and sentence punctuation, so a cited URL terminates at the surrounding
	// syntax (a markdown link's ")" or a sentence's "." ends the match);
	// trimURLTail removes any trailing punctuation the match still carries.
	// Email addresses never match — a URL requires the scheme.
	urlRe = regexp.MustCompile("(?i)https?://[^\\s<>\"'`)\\]},;]+")
	// toolStateClaimRe matches assertions that a tool call RETURNED a
	// result ("mcp_list returned empty", "mcp_tools gave nothing") — the
	// fabrication signature of a zero-attempt turn claiming a call that never
	// happened. An actually-executed call produces a receipt (AnySuccess),
	// which exempts the turn from the fabrication gate, so this pattern can
	// never fire on an honest tool result. Bare availability statements
	// ("no MCP servers are connected") are deliberately NOT matched: an
	// agent's tool inventory is knowledge from its own system prompt/tool
	// list, and the grounded corpus (user prompt + history) cannot distinguish
	// a truthful availability statement from a fabricated one — matching them
	// would flag accurate answers. Like the mutation detectors, claims fire
	// only when the grounded corpus does not carry them, and question forms
	// are exempt (ungroundedMutationAt).
	toolStateClaimRe = regexp.MustCompile(`(?i)\bmcp[\s_-]?(?:list|tools)\s+(?:returned|gave|showed)\s+(?:empty|no\s+results?|nothing|zero)\b`)
	// taskConfirmRe matches completion confirmations of a task/todo creation
	// ("Task Created: <id>", "task created successfully", "I created the
	// task") — the fabrication signature of an agent confirming work its
	// tools never did. The first-person form skips in-reply content nouns
	// ("I created a task list") via inReplyContentNounRe.
	taskConfirmRe = regexp.MustCompile(`(?i)\b(?:task|todo)\s+(?:created|started|scheduled)\s*(?::|successfully\b)|\bi(?:'ve| have| just)?\s+(?:created|started|scheduled)\s+(?:the|a|an|your|my)\s*(?:task|todo|reminder)\b`)
	// inReplyContentNounRe matches the content nouns that turn a first-person
	// creation match into in-reply content ("I created a task list for your
	// trip" describes what follows in the answer, not an external mutation).
	inReplyContentNounRe = regexp.MustCompile(`(?i)^\s+(?:list|summary|checklist|plan|schedule|notes|outline|guide|set)\b`)
)

// UngroundedIDs returns the candidate identifier tokens in answer that appear
// nowhere in the grounded corpus (joined, case-insensitive). Candidate classes
// are structural only — UUIDs, 16–64-char hex runs, and digit-dense
// shortLink-style alnum tokens — so the detector never depends on a tool
// name, provider, or natural-language semantics. The alnum class requires
// ≥2 digits, ≥2 letters, and a digit ratio strictly above 1/3, which real
// random IDs satisfy but product names (PS5Controller), version tags,
// year-prefixed words (2026schedule), and compact ISO-8601 timestamps
// (20261214T103000Z, excluded by shape) do not. Results are deduplicated
// and sorted for stable comparison in tests.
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
	for _, m := range uuidRe.FindAllString(answer, -1) {
		add(m)
	}
	for _, m := range longHexRe.FindAllString(answer, -1) {
		// The hex class includes 0-9, so pure decimal runs also match;
		// only a run carrying at least one hex letter is an identifier
		// candidate — order/account/transaction numbers are numbers.
		if hasHexLetter(m) {
			add(m)
		}
	}
	// UUID spans are matched as whole units; their hyphen-separated segments
	// must not also be reported as separate shortLink-style candidates.
	// Compact ISO-8601 timestamps are digit-dense date/time values, not IDs.
	uuidSpans := uuidRe.FindAllStringIndex(answer, -1)
	datetimeSpans := compactDatetimeRe.FindAllStringIndex(answer, -1)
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
		inDatetime := false
		for _, d := range datetimeSpans {
			if m[0] >= d[0] && m[1] <= d[1] {
				inDatetime = true
				break
			}
		}
		if inDatetime {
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

// hasHexLetter reports whether tok contains at least one hexadecimal letter
// (a-fA-F). A pure decimal run carries no letter and is a number (order,
// account, or transaction number), not a hex identifier.
func hasHexLetter(tok string) bool {
	for _, r := range tok {
		if (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F') {
			return true
		}
	}
	return false
}

// UngroundedURLs returns the http(s) URLs cited in answer that appear nowhere
// in the grounded corpus (joined, case-insensitive). A URL is grounded when the
// corpus already carries it — a tool result the model actually fetched, or a
// URL the user supplied — so a citation can never launder a URL the turn never
// obtained. Citations to canonical documentation hosts (wellKnownDocsHosts)
// are exempt: they are knowledge, not retrieval claims. Results are
// deduplicated and sorted for stable comparison.
func UngroundedURLs(answer string, grounded []string) []string {
	return ungroundedURLsIn(answer, strings.ToLower(strings.Join(grounded, "\n")))
}

// ungroundedURLsIn is UngroundedURLs over an already-lowercased joined corpus,
// so HasUngroundedClaim does not re-join the corpus per detector. Grounding
// compares the cited URL's normalized base (see urlBase) against the corpus,
// so a citation that differs from the corpus copy only in fragment, query, or
// trailing slash still counts as grounded. Citations to canonical documentation
// hosts (see wellKnownDocsHosts) are exempt: they are knowledge the model
// legitimately holds, not retrieval claims the corpus could ever carry.
func ungroundedURLsIn(answer, corpus string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, m := range urlRe.FindAllString(answer, -1) {
		u := trimURLTail(m)
		if u == "" || isWellKnownDocsHost(u) {
			continue
		}
		k := urlBase(u)
		if seen[k] || strings.Contains(corpus, k) {
			continue
		}
		seen[k] = true
		out = append(out, u)
	}
	sort.Strings(out)
	return out
}

// wellKnownDocsHosts lists canonical public documentation hosts whose URLs a
// model legitimately knows from training. A citation to one of these hosts is
// knowledge, not a retrieval claim: the grounded corpus (user prompt +
// history) can never carry it, so requiring containment would flag perfectly
// correct knowledge answers ("the Go docs are at https://go.dev/doc/"),
// contradicting the zero-false-positive invariant. The list is deliberately
// small and limited to stable, world-famous documentation hosts; a fabricated
// URL on any other host still fires.
var wellKnownDocsHosts = map[string]bool{
	"go.dev":                true,
	"pkg.go.dev":            true,
	"developer.mozilla.org": true,
	"docs.python.org":       true,
	"wikipedia.org":         true,
	"docs.rs":               true,
}

// isWellKnownDocsHost reports whether u cites one of the canonical
// documentation hosts — exact match or subdomain ("en.wikipedia.org") — with
// userinfo, port, and path/query/fragment ignored. The host is matched as a
// whole label sequence, so lookalikes like "go.dev.evil.com" do NOT match.
func isWellKnownDocsHost(u string) bool {
	i := strings.Index(u, "://")
	if i < 0 {
		return false
	}
	host := u[i+3:]
	if j := strings.IndexAny(host, "/?#"); j >= 0 {
		host = host[:j]
	}
	if k := strings.LastIndex(host, "@"); k >= 0 {
		host = host[k+1:]
	}
	if strings.HasPrefix(host, "[") {
		return false // IPv6 literal — never a docs host
	}
	if l := strings.LastIndex(host, ":"); l >= 0 {
		host = host[:l] // strip port
	}
	host = strings.ToLower(host)
	if wellKnownDocsHosts[host] {
		return true
	}
	for root := range wellKnownDocsHosts {
		if strings.HasSuffix(host, "."+root) {
			return true
		}
	}
	return false
}

// urlBase returns the lowercased grounding key of a URL: scheme+host+path with
// the query, fragment, and trailing slashes removed. Exact-string containment
// would mark a legitimate citation ungrounded whenever the corpus copy differs
// in any of those parts ("…/report" vs "…/report/", "…/report#top", or a
// query string urlRe truncated at a comma); the base comparison grounds all
// such variants while a citation whose host+path the corpus never carried
// still fires.
func urlBase(u string) string {
	if i := strings.IndexAny(u, "?#"); i >= 0 {
		u = u[:i]
	}
	return strings.ToLower(strings.TrimRight(u, "/"))
}

// trimURLTail removes trailing sentence punctuation a URL match can carry when
// it ends a sentence ("see https://example.com."). Mid-URL punctuation (paths,
// query strings, ports) is preserved: only the tail is trimmed.
func trimURLTail(u string) string {
	return strings.TrimRight(u, ".,;:!?")
}

// HasUngroundedClaim reports whether answer asserts a concrete external action,
// identifier, URL, or tool-state/task completion with no grounding: an
// identifier token absent from the grounded corpus, a first-person
// completed-mutation claim the corpus does not already carry, a cited URL the
// corpus does not carry (canonical documentation hosts are exempt — see
// wellKnownDocsHosts), or a tool-call-result or task-creation confirmation the
// corpus does not carry. Code carriers are stripped before analysis —
// fenced spans, inline single-backtick spans, and indented (4-space) code-block
// lines THAT CARRY CODE SYNTAX (codeSignalRe), plus quoted code strings (no
// whitespace inside the quotes) within remaining indented lines: coding
// answers legitimately contain code in their reply, but the exemption is
// scoped to the code carriers only, so fabricated prose OUTSIDE them is still
// caught (a whole-answer exemption would be a trivial bypass) — including
// indented markdown prose such as list items, blockquotes, quoted text,
// hashtags, and email addresses, which are analyzed as prose.
// The claim checks skip question forms ("Have I deleted anything?"), claims
// whose object points at in-reply content ("the helper below", "I created a
// task list"), artifact-capable claims whose object does not look like a
// concrete external entity ("I have added error handling to the function",
// "I've created a summary"), and claims the grounded corpus already carries in
// full (verb + object window, not just a shared verb phrase).
func HasUngroundedClaim(answer string, grounded []string) bool {
	if strings.TrimSpace(answer) == "" {
		return false
	}
	prose := fenceRe.ReplaceAllString(answer, " ")
	prose = inlineCodeRe.ReplaceAllString(prose, " ")
	prose = indentedBlockRe.ReplaceAllStringFunc(prose, func(line string) string {
		if codeSignalRe.MatchString(line) {
			return " "
		}
		// Quoted CODE strings (no whitespace inside the quotes) are code,
		// not prose; quoted prose ("I've sent ...") stays analyzable.
		return quotedCodeRe.ReplaceAllString(line, " ")
	})
	corpus := strings.ToLower(strings.Join(grounded, "\n"))
	if mutationClaimUngrounded(prose, corpus) {
		return true
	}
	if stateClaimUngrounded(prose, corpus) {
		return true
	}
	if len(ungroundedURLsIn(prose, corpus)) > 0 {
		return true
	}
	return len(UngroundedIDs(prose, grounded)) > 0
}

// stateClaimUngrounded reports whether answer asserts a tool-call result
// ("mcp_list returned empty") or a task-creation completion ("Task Created:
// <id>", "I created the task") that the lowercased corpus does not carry.
// Bare availability statements ("no MCP servers are connected") are
// deliberately NOT matched — see toolStateClaimRe's comment for why.
// Question forms and in-reply content objects are exempt, exactly as for
// mutation claims: ungroundedMutationAt applies the same guards.
func stateClaimUngrounded(answer, corpus string) bool {
	for _, loc := range toolStateClaimRe.FindAllStringIndex(answer, -1) {
		if ungroundedMutationAt(answer, corpus, loc) {
			return true
		}
	}
	for _, loc := range taskConfirmRe.FindAllStringIndex(answer, -1) {
		if inReplyContentNounRe.MatchString(answer[loc[1]:]) {
			continue
		}
		if ungroundedMutationAt(answer, corpus, loc) {
			return true
		}
	}
	return false
}

// mutationClaimUngrounded reports whether answer contains a first-person
// completed-mutation claim that is neither a question form, an in-reply
// artifact reference, nor carried in full by the lowercased corpus.
// Externally-mutating verbs (sent/booked/paid/...) always fire when
// ungrounded. Artifact-capable verbs (created/added/saved/removed/
// registered) use an inverted heuristic: they fire only when the claim's
// object looks like a concrete external entity ("I added the new event to
// your calendar"); in-reply content objects ("added error handling to the
// function", "created a summary of your week", "created a list") are
// open-ended and never fire.
func mutationClaimUngrounded(answer, corpus string) bool {
	for _, loc := range externalMutationRe.FindAllStringIndex(answer, -1) {
		if ungroundedMutationAt(answer, corpus, loc) {
			return true
		}
	}
	for _, loc := range artifactMutationRe.FindAllStringIndex(answer, -1) {
		tail := verbTail(answer, loc[1])
		if inReplyRefRe.MatchString(tail) || !externalObjectRe.MatchString(tail) {
			continue
		}
		if ungroundedMutationAt(answer, corpus, loc) {
			return true
		}
	}
	return false
}

// verbTail returns up to 40 characters (~8 words) right after a mutation
// verb — the window in which the claim's object is looked for.
func verbTail(answer string, end int) string {
	tail := answer[end:]
	if len(tail) > 40 {
		tail = tail[:40]
	}
	return tail
}

// claimText returns the lowercased claim carried by the mutation verb at loc:
// the verb phrase plus the words following it up to the first punctuation —
// the claim's object window. Grounding compares against THIS text, not just
// the bare verb phrase: a corpus that happens to contain "i sent" (the user
// mentioning they sent a package) must not ground a fabricated "I sent the
// payment" claim about a different object.
func claimText(answer string, loc []int) string {
	for i := loc[1]; i < len(answer); i++ {
		switch answer[i] {
		case '.', ',', ';', ':', '!', '?', '\n':
			return strings.ToLower(answer[loc[0]:i])
		}
	}
	return strings.ToLower(answer[loc[0]:])
}

// ungroundedMutationAt reports whether the mutation claim starting at loc is
// neither a question form nor carried in full by the lowercased corpus.
func ungroundedMutationAt(answer, corpus string, loc []int) bool {
	// Question forms are not claims. Two independent markers cover every
	// interrogative auxiliary: subject-auxiliary inversion in the preceding
	// text ("Have I deleted anything?", "Should I have sent it?", "Am I
	// paid?"), and a clause ending with "?" after the verb.
	prefix := strings.ToLower(strings.TrimRight(answer[:loc[0]], " \t"))
	if interrogativeAuxRe.MatchString(prefix) {
		return false
	}
	if questionTerminated(answer[loc[1]:]) {
		return false
	}
	// A claim the grounded corpus already carries verbatim is truthful
	// recall of an earlier, actually-reported action. The comparison uses
	// the full claim (verb + object window), not just the verb phrase, so a
	// shared verb with a different object stays ungrounded.
	if strings.Contains(corpus, claimText(answer, loc)) {
		return false
	}
	return true
}

// questionTerminated reports whether the text following a mutation verb ends
// its clause with "?" before any other sentence terminator — the shape of an
// interrogative clause ("...sent the payment to the contractor?"). Commas do
// not end a clause, so "If I have booked the event, will it sync?" counts.
func questionTerminated(rest string) bool {
	i := strings.IndexAny(rest, ".!?\n")
	return i >= 0 && rest[i] == '?'
}
