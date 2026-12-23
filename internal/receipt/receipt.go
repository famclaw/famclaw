// Package receipt provides scoped, cross-turn mutation receipts.
//
// A receipt records the ACTUAL outcome (confirmed/failed/unknown) of a
// mutation tool call, keyed by a deterministic (user, conversation, tool, args)
// fingerprint. Later turns in the same user + conversation can look up the
// receipt to identify what happened. Cross-user isolation is structural:
// all lookups are scoped to the owner's user name. Replay is prevented by
// the deterministic ID: a second insert of the same mutation is rejected.
//
// Provider semantics (what "calendar_create" means, what its args are) stay
// in the connector. This package is provider-neutral: it stores the tool name
// opaquely and records only the execution outcome. The args themselves are
// NEVER persisted — only their fingerprint (the deterministic ID) is stored,
// so a credential passed as a mutation argument cannot survive in the
// database. Replay dedup works entirely on the fingerprint.
package receipt

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// ErrExists is returned when a receipt with the same deterministic ID has
// already been recorded (replay).
var ErrExists = errors.New("receipt already recorded")

// Outcome is the actual result of a mutation tool call.
type Outcome uint8

const (
	// OutcomeUnknown is the zero value: the call was made but the result
	// could not be determined (e.g., network timeout mid-transaction).
	OutcomeUnknown Outcome = iota
	// OutcomeConfirmed: the connector reported success.
	OutcomeConfirmed
	// OutcomeFailed: the connector reported an error.
	OutcomeFailed
)

func (o Outcome) String() string {
	switch o {
	case OutcomeConfirmed:
		return "confirmed"
	case OutcomeFailed:
		return "failed"
	default:
		return "unknown"
	}
}

// Receipt records one mutation outcome. Args are deliberately absent:
// only the fingerprint (ID) is persisted, never the raw argument values.
type Receipt struct {
	ID             string // deterministic 16-char hex (8 bytes of SHA-256)
	UserName       string // owner; receipts are never shared across users
	ConversationID string // scope; per-conversation
	ToolName       string // opaque tool name (provider semantics stay in the connector)
	Outcome        Outcome
	CreatedAt      time.Time
}

// Store persists and queries mutation receipts. Implementations must scope
// all queries to (user, conversation) — cross-user access is not permitted.
type Store interface {
	// RecordReceipt persists a receipt. If a receipt with the same ID already
	// exists, it returns ErrExists without modifying the stored value.
	RecordReceipt(ctx context.Context, r *Receipt) error
	// LookupReceipt finds a receipt by its deterministic ID.
	// Returns (nil, nil) when no receipt exists.
	LookupReceipt(ctx context.Context, receiptID string) (*Receipt, error)
	// ForConversation lists all receipts for a specific (user, conversation)
	// pair, ordered by creation time ascending.
	ForConversation(ctx context.Context, userName, convID string) ([]*Receipt, error)
}

// Fingerprint computes the deterministic receipt ID for a
// (user, conversation, tool, args) tuple. Two calls with identical inputs
// always produce the same 16-character hex string.
//
// The canonical args encoding sorts map keys, so key-order differences in the
// input map do not affect the fingerprint.
func Fingerprint(userName, conversationID, toolName string, args map[string]any) string {
	argsJSON := CanonicalArgsJSON(args)
	h := sha256.Sum256([]byte(userName + ":" + conversationID + ":" + toolName + ":" + argsJSON))
	return hex.EncodeToString(h[:8])
}

// CanonicalArgsJSON produces a deterministic JSON encoding of the args map:
// keys are sorted, empty maps encode as "{}".
func CanonicalArgsJSON(args map[string]any) string {
	if len(args) == 0 {
		return "{}"
	}
	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	ordered := make(map[string]any, len(args))
	for _, k := range keys {
		ordered[k] = args[k]
	}
	b, err := json.Marshal(ordered)
	if err != nil {
		return "null"
	}
	return string(b)
}

// HasReceipt checks whether a receipt already exists for the given
// (user, conversation, tool, args) tuple. Returns (nil, nil) when no
// receipt exists and (receipt, nil) when one is found. A nil store
// short-circuits to (nil, nil): receipt tracking is not configured.
//
// A lookup error is returned as a non-nil error — callers MUST fail closed
// (suppress dispatch) rather than treat an unreadable receipt store as
// "no receipt", which would let a previously recorded mutation execute
// again after a transient database read failure.
func HasReceipt(ctx context.Context, store Store, userName, convID, toolName string, args map[string]any) (*Receipt, error) {
	if store == nil {
		return nil, nil
	}
	id := Fingerprint(userName, convID, toolName, args)
	r, err := store.LookupReceipt(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("looking up receipt: %w", err)
	}
	return r, nil
}

// UnverifiedResultNote is the language-neutral provenance disclosure used by
// the outbound claim gate. Both consumers prepend it ahead of the final
// answer (the parent tool loop and the subagent narration), so it points at
// the unverified result described BELOW the note. It is applied when the turn
// requested at least one tool interaction but no call returned evidence —
// a success whose evidence was empty counts as none — so a result-bearing
// claim cannot pass unflagged. The wording is plain, natural English for the
// end user; the detailed machine-readable diagnostics are logged and fed back
// to the model inside the tool loop instead of being shown verbatim.
const UnverifiedResultNote = "I couldn't verify that result, so I can't confirm those details."

// ClaimLedger tracks, within a single turn, which tool interactions actually
// completed with a real tool_ok receipt AND returned evidence to the model.
// It backs the outbound provenance gate: an outbound claim about a tool or
// subagent result is supported only when at least one interaction this turn
// both succeeded and put a non-empty result in front of the model.
//
// It is deliberately language- and domain-neutral: it records success flags
// and evidence-emptiness, never tool semantics or names, so the parent tool
// loop and the subagent executor share one provenance rule without any
// tool-name allowlist or provider logic.
type ClaimLedger struct {
	attempted bool
	success   bool
}

// NewClaimLedger returns an empty ledger for one turn.
func NewClaimLedger() *ClaimLedger {
	return &ClaimLedger{}
}

// Record notes one tool interaction the turn requested or executed.
// succeeded is true only for a real tool_ok (the call was dispatched and the
// protocol reported success); denied, skipped, pending, uncertain, and failed
// interactions record an attempt with succeeded=false. evidence is the result
// text that call actually returned to the model ("" when it returned none).
// Grounding requires both: a success whose evidence is empty or whitespace
// never put a verifiable result in front of the model, so it must not clear
// the disclosure. Only structural emptiness is inspected — never the
// evidence's meaning — which keeps the gate language-neutral.
func (l *ClaimLedger) Record(succeeded bool, evidence string) {
	if l == nil {
		return
	}
	l.attempted = true
	if succeeded && strings.TrimSpace(evidence) != "" {
		l.success = true
	}
}

// AnyAttempt reports whether the turn requested at least one tool
// interaction. A purely conversational turn (no tool called) has no attempt.
func (l *ClaimLedger) AnyAttempt() bool {
	return l != nil && l.attempted
}

// AnySuccess reports whether at least one recorded interaction both succeeded
// and returned evidence.
func (l *ClaimLedger) AnySuccess() bool {
	return l != nil && l.success
}

// Note returns the provenance disclosure to prepend when the model stopped
// with a result-bearing answer that no real tool_ok receipt backs. It is empty
// when the answer is grounded (a success exists), when nothing was attempted
// (pure conversation), or when the model has not stopped yet. The decision
// inspects receipts only — never the answer text — so it is identical in every
// language.
func (l *ClaimLedger) Note(stopped, asserted bool) string {
	if !stopped || !asserted || !l.AnyAttempt() || l.AnySuccess() {
		return ""
	}
	return UnverifiedResultNote
}
