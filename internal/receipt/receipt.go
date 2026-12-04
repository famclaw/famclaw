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
// and args opaquely and records only the execution outcome.
package receipt

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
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

// Receipt records one mutation outcome.
type Receipt struct {
	ID             string // deterministic 16-char hex (8 bytes of SHA-256)
	UserName       string // owner; receipts are never shared across users
	ConversationID string // scope; per-conversation
	ToolName       string // opaque tool name (provider semantics stay in the connector)
	ArgsJSON       string // canonical JSON of the args (preserves object/calendar/timezone)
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
// (user, conversation, tool, args) tuple. Returns the receipt if found,
// nil otherwise. A nil store or lookup error returns nil (the caller
// proceeds without receipt-based suppression).
func HasReceipt(ctx context.Context, store Store, userName, convID, toolName string, args map[string]any) *Receipt {
	if store == nil {
		return nil
	}
	id := Fingerprint(userName, convID, toolName, args)
	r, err := store.LookupReceipt(ctx, id)
	if err != nil {
		return nil
	}
	return r
}
