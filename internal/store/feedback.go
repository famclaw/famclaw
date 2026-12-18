package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/famclaw/famclaw/internal/receipt"
)

// Answer-quality feedback ledger. One row per rated assistant message,
// keyed by message_id (re-rating replaces the row). Privacy-scoped: only
// scope IDs, the rating, and the correlated-signal snapshot captured at
// rating time are stored — never conversation content. The ledger is the
// passive Observe signal source for the parent diagnostics dashboard and
// the future self-improvement loop; nothing here gates or mutates a turn.

// Rating values accepted by RecordAnswerFeedback.
const (
	RatingUp   = "up"
	RatingDown = "down"
)

// maxRecentFeedback caps the recent-entries excerpt so a crafted request
// cannot pull an unbounded list through the session-gated dashboard.
const maxRecentFeedback = 100

// FeedbackSignals are the correlated-signal snapshots captured at rating
// time by the caller. ProvenanceHit and the receipt outcome are derived
// inside the store from the stored message and the receipts table; the two
// fields here come from layers the store must not import: the repeat-guard
// stuck-message constants live in internal/agent, and the MCP call trace
// lives in the in-memory diag tracer.
type FeedbackSignals struct {
	// RepeatGuardHit is true when the rated answer is one of the repeat
	// guard's stuck-message replacements.
	RepeatGuardHit bool
	// ToolFailuresSince is the count of failed MCP calls traced at or
	// after the START of the rated answer's turn (the question that
	// preceded it), so same-turn failures count. Still a lower bound: the
	// trace ring evicts and is not conversation-scoped.
	ToolFailuresSince int
}

// FeedbackEntry is one ledger row for the dashboard's recent list. It
// carries no conversation content — only scope, rating, and the
// correlated-signal snapshot.
type FeedbackEntry struct {
	ID                int64     `json:"id"`
	UserName          string    `json:"user_name"`
	ConversationID    string    `json:"conversation_id"`
	MessageID         int64     `json:"message_id"`
	Rating            string    `json:"rating"`
	ProvenanceHit     bool      `json:"provenance_hit"`
	RepeatGuardHit    bool      `json:"repeat_guard_hit"`
	ReceiptOutcome    string    `json:"receipt_outcome"`
	ToolFailuresSince int       `json:"tool_failures_since"`
	CreatedAt         time.Time `json:"created_at"`
}

// FeedbackSummary aggregates the ledger for the diagnostics dashboard.
// The correlation counters describe the DOWN-rated rows only: they are the
// actionable signal (what accompanied an answer the family rejected), not
// a claim that the signal caused the rating.
type FeedbackSummary struct {
	Total                int     `json:"total"`
	Ups                  int     `json:"ups"`
	Downs                int     `json:"downs"`
	DownRate             float64 `json:"down_rate"`
	DownProvenanceHits   int     `json:"down_provenance_hits"`
	DownRepeatGuardHits  int     `json:"down_repeat_guard_hits"`
	DownReceiptConfirmed int     `json:"down_receipt_confirmed"`
	DownReceiptFailed    int     `json:"down_receipt_failed"`
	DownReceiptUnknown   int     `json:"down_receipt_unknown"`
	DownToolFailures     int     `json:"down_tool_failures"`
}

// RecordAnswerFeedback records (or replaces, on re-rate) the feedback for
// one assistant message. Scope is enforced fail-closed: the message must
// exist, be an assistant answer, and belong to a conversation owned by
// userName — a rating can never be attached across users or conversations.
// At capture time the row snapshots the correlated signals the store can
// derive itself: the latest mutation-receipt outcome for the conversation
// and whether the answer carried the outbound provenance disclosure.
func (d *DB) RecordAnswerFeedback(ctx context.Context, userName string, messageID int64, rating string, signals FeedbackSignals) error {
	if rating != RatingUp && rating != RatingDown {
		return fmt.Errorf("recording answer feedback: invalid rating %q", rating)
	}
	var convID, role, content, owner string
	err := d.sql.QueryRowContext(ctx, `
		SELECT m.conversation_id, m.role, m.content, c.user_name
		FROM messages m
		JOIN conversations c ON c.id = m.conversation_id
		WHERE m.id = ?`, messageID).
		Scan(&convID, &role, &content, &owner)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("recording answer feedback: message %d not found", messageID)
		}
		return fmt.Errorf("recording answer feedback: loading message %d: %w", messageID, err)
	}
	if role != "assistant" {
		return fmt.Errorf("recording answer feedback: message %d is not an assistant answer", messageID)
	}
	if owner != userName {
		return fmt.Errorf("recording answer feedback: message %d is outside %s's conversations", messageID, userName)
	}

	receiptOutcome, err := d.latestReceiptOutcome(ctx, userName, convID)
	if err != nil {
		return err
	}

	// TrimSpace mirrors agent.IsRepeatGuardStuckMessage, which tolerates
	// leading whitespace before the note, so the two derived signals cannot
	// disagree on a whitespace-prefixed answer.
	provenanceHit := strings.HasPrefix(strings.TrimSpace(content), receipt.UnverifiedResultNote)
	_, err = d.sql.ExecContext(ctx, `
		INSERT INTO answer_feedback
			(user_name, conversation_id, message_id, rating, provenance_hit,
			 repeat_guard_hit, receipt_outcome, tool_failures_since, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(message_id) DO UPDATE SET
			rating = excluded.rating,
			provenance_hit = excluded.provenance_hit,
			repeat_guard_hit = excluded.repeat_guard_hit,
			receipt_outcome = excluded.receipt_outcome,
			tool_failures_since = excluded.tool_failures_since,
			created_at = excluded.created_at`,
		userName, convID, messageID, rating,
		boolToInt(provenanceHit), boolToInt(signals.RepeatGuardHit),
		receiptOutcome, signals.ToolFailuresSince,
		time.Now().UTC().Format("2006-01-02 15:04:05"))
	if err != nil {
		return fmt.Errorf("recording answer feedback: %w", err)
	}
	return nil
}

// latestReceiptOutcome returns the outcome of the most recent mutation
// receipt for the (user, conversation) pair, or "" when the conversation
// has none. Rowid order is insertion order; the outcome string matches
// receipt.Outcome's String() values.
func (d *DB) latestReceiptOutcome(ctx context.Context, userName, convID string) (string, error) {
	var outcome int64
	err := d.sql.QueryRowContext(ctx, `
		SELECT outcome FROM receipts
		WHERE user_name = ? AND conversation_id = ?
		ORDER BY rowid DESC LIMIT 1`, userName, convID).Scan(&outcome)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("recording answer feedback: reading receipts: %w", err)
	}
	return receipt.Outcome(outcome).String(), nil
}

// LatestAssistantMessage returns the newest assistant message in the
// (user, conversation) pair, or (nil, nil) when there is none. The user
// scope is asserted through the conversations join so a caller can never
// resolve a message outside the named user's conversations.
func (d *DB) LatestAssistantMessage(ctx context.Context, userName, convID string) (*Message, error) {
	row := d.sql.QueryRowContext(ctx, `
		SELECT m.id, m.conversation_id, m.role, m.content,
		       COALESCE(m.category,''), COALESCE(m.policy_action,''), m.gateway, m.created_at
		FROM messages m
		JOIN conversations c ON c.id = m.conversation_id
		WHERE m.conversation_id = ? AND m.role = 'assistant' AND c.user_name = ?
		ORDER BY m.id DESC LIMIT 1`, convID, userName)
	m := &Message{}
	if err := row.Scan(&m.ID, &m.ConversationID, &m.Role, &m.Content,
		&m.Category, &m.PolicyAction, &m.Gateway, &m.CreatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("querying latest assistant message: %w", err)
	}
	return m, nil
}

// LatestUserMessageBefore returns the newest role='user' message with id
// < beforeID in the (user, conversation) pair, or (nil, nil) when there is
// none. The user scope is asserted through the conversations join so a
// caller can never resolve a message outside the named user's
// conversations. It backs the feedback ledger's turn-start cutoff: the
// rated answer's turn began with the question that preceded it.
func (d *DB) LatestUserMessageBefore(ctx context.Context, userName, convID string, beforeID int64) (*Message, error) {
	row := d.sql.QueryRowContext(ctx, `
		SELECT m.id, m.conversation_id, m.role, m.content,
		       COALESCE(m.category,''), COALESCE(m.policy_action,''), m.gateway, m.created_at
		FROM messages m
		JOIN conversations c ON c.id = m.conversation_id
		WHERE m.conversation_id = ? AND m.role = 'user' AND c.user_name = ? AND m.id < ?
		ORDER BY m.id DESC LIMIT 1`, convID, userName, beforeID)
	m := &Message{}
	if err := row.Scan(&m.ID, &m.ConversationID, &m.Role, &m.Content,
		&m.Category, &m.PolicyAction, &m.Gateway, &m.CreatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("querying latest user message before %d: %w", beforeID, err)
	}
	return m, nil
}

// AnswerFeedbackSummary aggregates the whole ledger into the dashboard
// metrics. DownRate is 0 on an empty ledger (never a division by zero).
func (d *DB) AnswerFeedbackSummary(ctx context.Context) (*FeedbackSummary, error) {
	var s FeedbackSummary
	err := d.sql.QueryRowContext(ctx, `
		SELECT
			COUNT(*),
			COALESCE(SUM(rating = 'up'), 0),
			COALESCE(SUM(rating = 'down'), 0),
			COALESCE(SUM(rating = 'down' AND provenance_hit = 1), 0),
			COALESCE(SUM(rating = 'down' AND repeat_guard_hit = 1), 0),
			COALESCE(SUM(rating = 'down' AND receipt_outcome = 'confirmed'), 0),
			COALESCE(SUM(rating = 'down' AND receipt_outcome = 'failed'), 0),
			COALESCE(SUM(rating = 'down' AND receipt_outcome = 'unknown'), 0),
			COALESCE(SUM(rating = 'down' AND tool_failures_since > 0), 0)
		FROM answer_feedback`).Scan(
		&s.Total, &s.Ups, &s.Downs, &s.DownProvenanceHits, &s.DownRepeatGuardHits,
		&s.DownReceiptConfirmed, &s.DownReceiptFailed, &s.DownReceiptUnknown, &s.DownToolFailures)
	if err != nil {
		return nil, fmt.Errorf("summarizing answer feedback: %w", err)
	}
	if s.Total > 0 {
		s.DownRate = float64(s.Downs) / float64(s.Total)
	}
	return &s, nil
}

// RecentAnswerFeedback returns the newest ledger entries, newest first.
// limit <= 0 selects the default (20); the request is capped at
// maxRecentFeedback so the excerpt stays bounded.
func (d *DB) RecentAnswerFeedback(ctx context.Context, limit int) ([]*FeedbackEntry, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > maxRecentFeedback {
		limit = maxRecentFeedback
	}
	rows, err := d.sql.QueryContext(ctx, `
		SELECT id, user_name, conversation_id, message_id, rating,
		       provenance_hit, repeat_guard_hit, receipt_outcome, tool_failures_since, created_at
		FROM answer_feedback
		ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("querying recent answer feedback: %w", err)
	}
	defer rows.Close()

	out := make([]*FeedbackEntry, 0, limit)
	for rows.Next() {
		e := &FeedbackEntry{}
		var prov, guard int
		if err := rows.Scan(&e.ID, &e.UserName, &e.ConversationID, &e.MessageID, &e.Rating,
			&prov, &guard, &e.ReceiptOutcome, &e.ToolFailuresSince, &e.CreatedAt); err != nil {
			return nil, fmt.Errorf("querying recent answer feedback: %w", err)
		}
		e.ProvenanceHit = prov != 0
		e.RepeatGuardHit = guard != 0
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("querying recent answer feedback: %w", err)
	}
	return out, nil
}
