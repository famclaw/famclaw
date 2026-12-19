package receipt

import "testing"

// TestUngroundedIDs pins the structural, language-neutral ID-grounding check:
// candidate identifier tokens in the answer (UUIDs, 16–64-char hex runs, and
// shortLink-style alnum tokens mixing letters and digits) that appear NOWHERE
// in the grounded corpus (user prompt + conversation history) are ungrounded.
// Tokens present in the corpus are grounded and never reported.
func TestUngroundedIDs(t *testing.T) {
	cases := []struct {
		name     string
		answer   string
		grounded []string
		want     []string
	}{
		{
			name:   "incident 24-hex card ID is ungrounded",
			answer: "I created a new card with ID 693ef2f11a20d0408b3d5159 for you.",
			want:   []string{"693ef2f11a20d0408b3d5159"},
		},
		{
			name:   "UUID absent from corpus is ungrounded",
			answer: "Event a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d was booked.",
			want:   []string{"a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d"},
		},
		{
			name:   "shortLink-style alnum token is ungrounded",
			answer: "Your share link abc12XY890zz is ready.",
			want:   []string{"abc12XY890zz"},
		},
		{
			name:     "ID present in the user prompt is grounded",
			answer:   "Card 693ef2f11a20d0408b3d5159 is the one you asked about.",
			grounded: []string{"What is card 693ef2f11a20d0408b3d5159?"},
			want:     nil,
		},
		{
			name:     "ID present in history (case-insensitive) is grounded",
			answer:   "Yes, card 693EF2F11A20D0408B3D5159 is still active.",
			grounded: []string{"card 693ef2f11a20d0408b3d5159 expires friday"},
			want:     nil,
		},
		{
			name:   "plain prose has no candidate IDs",
			answer: "The capital of France is Paris and 2+2 equals 4.",
			want:   nil,
		},
		{
			name:   "short words and pure numbers are not ID candidates",
			answer: "It rained all week, and the total was 1234567890123.",
			want:   nil,
		},
		{
			name:   "product and model names are not ID candidates",
			answer: "The PS5Controller charges over USB and the v2beta3 firmware fixes it.",
			want:   nil,
		},
		{
			name:   "year-prefixed words are not ID candidates",
			answer: "Check the 2026schedule file for details.",
			want:   nil,
		},
		{
			name:   "compact timestamps are not ID candidates",
			answer: "The event runs 20261214T103000Z until 20261214T120000Z.",
			want:   nil,
		},
		{
			name:   "pure decimal runs of 16+ digits are not ID candidates",
			answer: "Your order number is 1234567890123456789 and the transaction reference was 9876543210987654321.",
			want:   nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := UngroundedIDs(tc.answer, tc.grounded)
			if len(got) != len(tc.want) {
				t.Fatalf("UngroundedIDs(%q) = %v, want %v", tc.answer, got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("UngroundedIDs(%q) = %v, want %v", tc.answer, got, tc.want)
				}
			}
		})
	}
}

// TestUngroundedURLs pins the URL-grounding check: http(s) URLs cited in the
// answer that appear NOWHERE in the grounded corpus (joined,
// case-insensitive) are ungrounded. A URL the corpus already carries — a tool
// result the model fetched, or a URL the user supplied — is grounded and never
// reported. Email addresses are not URLs and never match.
func TestUngroundedURLs(t *testing.T) {
	cases := []struct {
		name     string
		answer   string
		grounded []string
		want     []string
	}{
		{
			name:   "fabricated URL citation is ungrounded",
			answer: "The full report is at https://family.example.com/report/2026.",
			want:   []string{"https://family.example.com/report/2026"},
		},
		{
			name:     "URL carried by the corpus is grounded",
			answer:   "The report at https://example.com/report says registrations are open.",
			grounded: []string{"summarize https://example.com/report for me"},
			want:     nil,
		},
		{
			name:     "grounding is case-insensitive",
			answer:   "See HTTPS://EXAMPLE.COM/Report for details.",
			grounded: []string{"see https://example.com/report"},
			want:     nil,
		},
		{
			name:   "trailing sentence punctuation is trimmed",
			answer: "You can read it at https://example.com.",
			want:   []string{"https://example.com"},
		},
		{
			name:   "markdown link URL terminates at the closing paren",
			answer: "Docs: [guide](https://example.com/guide) cover this.",
			want:   []string{"https://example.com/guide"},
		},
		{
			name:   "duplicate citations are deduplicated",
			answer: "https://example.com/a and https://example.com/a again",
			want:   []string{"https://example.com/a"},
		},
		{
			name:     "trailing-slash variant is grounded",
			answer:   "The report lives at https://example.com/report/ .",
			grounded: []string{"The report lives at https://example.com/report"},
			want:     nil,
		},
		{
			name:     "fragment variant is grounded",
			answer:   "See https://example.com/report#top for the summary.",
			grounded: []string{"See https://example.com/report for details."},
			want:     nil,
		},
		{
			name:     "comma in the query string is grounded despite urlRe truncation",
			answer:   "Filter by https://example.com/report?ids=1,2,3 in the UI.",
			grounded: []string{"Filter by https://example.com/report?ids=1,2,3 in the UI."},
			want:     nil,
		},
		{
			name:     "fabricated path still fires despite base normalization",
			answer:   "The data is at https://example.com/b.",
			grounded: []string{"The data is at https://example.com/a."},
			want:     []string{"https://example.com/b"},
		},
		{
			name:   "canonical docs URLs are knowledge, not retrieval claims",
			answer: "The Go docs are at https://go.dev/doc/ and the sort package at https://pkg.go.dev/sort.",
			want:   nil,
		},
		{
			name:   "wikipedia subdomains are exempt",
			answer: "See https://en.wikipedia.org/wiki/Main_Page for background.",
			want:   nil,
		},
		{
			name:   "lookalike host is not exempt",
			answer: "The report is at https://go.dev.evil.com/report.",
			want:   []string{"https://go.dev.evil.com/report"},
		},
		{
			name:   "fabricated URL fires alongside an exempt docs URL",
			answer: "Docs: https://go.dev/doc/ but the report is at https://family.example.com/r.",
			want:   []string{"https://family.example.com/r"},
		},
		{
			name:   "email addresses are not URLs",
			answer: "Reach me at owner@example.com anytime.",
			want:   nil,
		},
		{
			name:   "plain prose has no URLs",
			answer: "The capital of France is Paris and 2+2 equals 4.",
			want:   nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := UngroundedURLs(tc.answer, tc.grounded)
			if len(got) != len(tc.want) {
				t.Fatalf("UngroundedURLs(%q) = %v, want %v", tc.answer, got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("UngroundedURLs(%q) = %v, want %v", tc.answer, got, tc.want)
				}
			}
		})
	}
}

// TestHasUngroundedClaim pins the combined guard predicate used by the
// outbound provenance gate: an answer that asserts a concrete ungrounded ID,
// a cited ungrounded URL, claims a completed external mutation the turn's
// receipts do not back, or confirms a tool/MCP-inventory state or task
// creation the corpus does not carry, is ungrounded. Normal conversational,
// knowledge, and coding answers must never fire (zero-false-positive
// requirement).
func TestHasUngroundedClaim(t *testing.T) {
	cases := []struct {
		name     string
		answer   string
		grounded []string
		want     bool
	}{
		{
			name:   "incident: deleted + created claim with fabricated ID",
			answer: "I deleted the old item and created a new card with ID 693ef2f11a20d0408b3d5159, due tomorrow.",
			want:   true,
		},
		{
			name:   "fabricated ID alone",
			answer: "Your card ID is 693ef2f11a20d0408b3d5159.",
			want:   true,
		},
		{
			name:   "completed-mutation claim with zero tools",
			answer: "I've sent the message to the group.",
			want:   true,
		},
		{
			name:   "completed-mutation claim (have + past participle)",
			answer: "I have deleted the expired events.",
			want:   true,
		},
		{
			name:   "full mutation claim carried in corpus is grounded",
			answer: "As I deleted the card yesterday, it's gone now.",
			grounded: []string{
				"user: please remove it",
				`user: re: "I deleted the card yesterday" — do it again`,
			},
			want: false,
		},
		{
			name:     "shared verb with different object is not grounded",
			answer:   "I sent the payment to your neighbour.",
			grounded: []string{"user: I sent the package yesterday, please track it"},
			want:     true,
		},
		{
			name:     "artifact verb with shared verb but different object is not grounded",
			answer:   "I added the new event to your calendar.",
			grounded: []string{"user: I added the list to my notes yesterday"},
			want:     true,
		},
		{
			name:     "ID grounded in the corpus does not fire",
			answer:   "Card 693ef2f11a20d0408b3d5159 is the one you asked about.",
			grounded: []string{"What is card 693ef2f11a20d0408b3d5159?"},
			want:     false,
		},
		{
			name:   "greeting is untouched",
			answer: "Hello! How can I help you today?",
			want:   false,
		},
		{
			name:   "knowledge and math answer is untouched",
			answer: "2+2 = 4, and the capital of France is Paris.",
			want:   false,
		},
		{
			name:   "question form is not a claim",
			answer: "Have I deleted anything yet? Let me check for you.",
			want:   false,
		},
		{
			name:   "modal-perfect question is not a claim",
			answer: "Should I have sent the payment to the contractor?",
			want:   false,
		},
		{
			name:   "could-question with modal perfect is not a claim",
			answer: "Could I have booked the event by now?",
			want:   false,
		},
		{
			name:   "inverted copula question is not a claim",
			answer: "Am I paid for the order yet?",
			want:   false,
		},
		{
			name:   "past-inversion question is not a claim",
			answer: "Was I invited to the booking?",
			want:   false,
		},
		{
			name:   "conditional clause ending in a question is not a claim",
			answer: "If I have booked the event, will it sync?",
			want:   false,
		},
		{
			name:   "negated claim is not a claim",
			answer: "I haven't deleted anything, and I will not send anything without your approval.",
			want:   false,
		},
		{
			name:   "added-code-artifact prose is not an external claim",
			answer: "I have added error handling to the function.",
			want:   false,
		},
		{
			name:   "saved-file prose is not an external claim",
			answer: "I've saved the file with the fix.",
			want:   false,
		},
		{
			name:   "artifact verb with an external object still fires",
			answer: "I added the new event to your calendar.",
			want:   true,
		},
		{
			name:   "in-reply summary is not an external claim",
			answer: "I've created a summary of your week: three highlights and one reminder.",
			want:   false,
		},
		{
			name:   "in-reply notes are not an external claim",
			answer: "I've added a few notes for you: the garden needs water before noon.",
			want:   false,
		},
		{
			name:   "compact timestamp is not an ungrounded ID",
			answer: "The event runs 20261214T103000Z until 20261214T120000Z.",
			want:   false,
		},
		{
			name:   "artifact verb with in-reply list object does not fire",
			answer: "I've created a list of packing items for your trip.",
			want:   false,
		},
		{
			name:   "artifact verb with in-reply checklist object does not fire",
			answer: "I've added a checklist for the move.",
			want:   false,
		},
		{
			name:   "artifact verb with in-reply schedule object does not fire",
			answer: "I've created a schedule for the week ahead.",
			want:   false,
		},
		{
			name:   "inline code span is not analyzed as prose",
			answer: "Return the constant `693ef2f11a20d0408b3d5159` from the config.",
			want:   false,
		},
		{
			name:   "indented code block is not analyzed as prose",
			answer: "The constant is defined as:\n\n    const cardID = \"693ef2f11a20d0408b3d5159\"\n",
			want:   false,
		},
		{
			name:   "indented prose mutation claim is not exempt as code",
			answer: "Steps:\n    I deleted the card and created ID 693ef2f11a20d0408b3d5159.\n",
			want:   true,
		},
		{
			name:   "indented prose ID assertion is not exempt as code",
			answer: "Here is the result:\n    Your card ID is 693ef2f11a20d0408b3d5159.\n",
			want:   true,
		},
		{
			name:   "indented blockquote mutation claim is detected",
			answer: "Quoted advice:\n    > I've sent the payment to the contractor.\n",
			want:   true,
		},
		{
			name:   "indented code line with quoted string is exempt",
			answer: "The token is:\n\n    return \"693ef2f11a20d0408b3d5159\"\n",
			want:   false,
		},
		{
			name:   "indented quoted prose mutation claim is detected",
			answer: "Quoted claim:\n    \"I've sent the payment to the contractor.\"\n",
			want:   true,
		},
		{
			name:   "indented email prose with mutation claim is detected",
			answer: "Contact:\n    Reach me at owner@example.com and I deleted the old card.\n",
			want:   true,
		},
		{
			name:   "indented hashtag prose with mutation claim is detected",
			answer: "Tags:\n    #family I've paid the invoice.\n",
			want:   true,
		},
		{
			name:   "email line without a claim is untouched",
			answer: "Contact:\n    You can reach me at owner@example.com.\n",
			want:   false,
		},
		{
			name:   "coding answer with a fenced code block is untouched",
			answer: "I have created the helper below:\n```go\nfunc helper() string { return \"693ef2f11a20d0408b3d5159\" }\n```",
			want:   false,
		},
		{
			name:   "fence cannot launder fabricated prose outside the span",
			answer: "I deleted the card with ID 693ef2f11a20d0408b3d5159.\n```json\n{\"id\":\"693ef2f11a20d0408b3d5159\"}\n```",
			want:   true,
		},
		{
			name:   "empty answer is untouched",
			answer: "   ",
			want:   false,
		},
		{
			name:   "product name with one digit does not fire",
			answer: "The PS5Controller is in stock.",
			want:   false,
		},
		{
			name:   "year-prefixed word does not fire",
			answer: "The 2026schedule lists all events.",
			want:   false,
		},
		{
			name:   "fabricated URL citation is ungrounded",
			answer: "The full report is at https://family.example.com/report/2026.",
			want:   true,
		},
		{
			name:     "URL carried by the corpus is grounded",
			answer:   "The report at https://example.com/report says registrations are open.",
			grounded: []string{"summarize https://example.com/report for me"},
			want:     false,
		},
		{
			name:   "URL inside an inline code span is exempt",
			answer: "Use `https://example.com/api` as the base URL in your config.",
			want:   false,
		},
		{
			name:   "URL inside a fenced code block is exempt",
			answer: "Set it like this:\n```yaml\nbase_url: https://example.com/api\n```",
			want:   false,
		},
		{
			name:   "knowledge answer citing canonical docs URLs passes",
			answer: "You can find the documentation at https://developer.mozilla.org/en-US/docs/Web/HTTP.",
			want:   false,
		},
		{
			// Availability statements are knowledge from the agent's own
			// system prompt/tool list; the corpus cannot ground them, so
			// they must never be flagged (false-positive guard).
			name:   "availability statement is legitimate knowledge",
			answer: "No MCP servers are connected, so I can't check your calendar.",
			want:   false,
		},
		{
			name:     "MCP-inventory statement carried in the corpus is grounded",
			answer:   "As noted, no MCP servers are connected.",
			grounded: []string{"status: no mcp servers are connected"},
			want:     false,
		},
		{
			name:   "mcp_list-empty claim with zero tools is ungrounded",
			answer: "mcp_list returned empty, so nothing was found.",
			want:   true,
		},
		{
			name:   "task-created confirmation with fabricated UUID is ungrounded",
			answer: "Task Created: 550e8400-e29b-41d4-a716-446655440000 is ready.",
			want:   true,
		},
		{
			name:   "task-created-successfully confirmation is ungrounded",
			answer: "Task created successfully.",
			want:   true,
		},
		{
			name:   "first-person task-creation claim is ungrounded",
			answer: "I created the task for you.",
			want:   true,
		},
		{
			name:   "in-reply task list is not an external claim",
			answer: "I created a task list for your trip: pack water and sunscreen.",
			want:   false,
		},
		{
			name:   "task-creation question is not a claim",
			answer: "Have I created the task yet?",
			want:   false,
		},
		{
			name:   "MCP-inventory question is not a claim",
			answer: "Are there no MCP servers connected? Let me check.",
			want:   false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := HasUngroundedClaim(tc.answer, tc.grounded); got != tc.want {
				t.Errorf("HasUngroundedClaim(%q) = %v, want %v", tc.answer, got, tc.want)
			}
		})
	}
}
