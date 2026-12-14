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

// sqliteBusyCode is SQLITE_BUSY from the SQLite result-code table.
// modernc.org/sqlite surfaces it through an error exposing Code() int.
const sqliteBusyCode = 5

// receiptBusyRetryDelay is the single short backoff applied after a
// lock-contention (SQLITE_BUSY) lookup failure, so transient write-lock
// contention does not surface as a denied mutation.
const receiptBusyRetryDelay = 250 * time.Millisecond

// isBusy reports whether err (directly or wrapped) is a SQLite
// lock-contention error, which a short retry can clear.
func isBusy(err error) bool {
	var coded interface{ Code() int }
	return errors.As(err, &coded) && coded.Code() == sqliteBusyCode
}

// Ensure the DB satisfies the receipt.Store interface at compile time.
var _ receipt.Store = (*DB)(nil)

// isSQLiteUniqueViolation reports whether err is a UNIQUE constraint failure
// from modernc.org/sqlite.
func isSQLiteUniqueViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

// RecordReceipt persists a mutation receipt. The receipt ID (the args
// fingerprint) is the primary key; a duplicate insert (replay) returns
// receipt.ErrExists. Raw arguments are NEVER persisted: the legacy
// args_json column is kept for schema compatibility and always written
// empty, so a credential passed as a mutation argument cannot survive in
// the database. Replay dedup works entirely on the fingerprint ID.
func (d *DB) RecordReceipt(ctx context.Context, r *receipt.Receipt) error {
	_, err := d.sql.ExecContext(ctx, `
		INSERT INTO receipts (id, user_name, conversation_id, tool_name, args_json, outcome, created_at)
		VALUES (?, ?, ?, ?, '', ?, ?)
	`, r.ID, r.UserName, r.ConversationID, r.ToolName, int64(r.Outcome), r.CreatedAt.UTC().Format(time.RFC3339))
	if err != nil {
		if isSQLiteUniqueViolation(err) {
			return receipt.ErrExists
		}
		return fmt.Errorf("recording receipt: %w", err)
	}
	return nil
}

// LookupReceipt finds a receipt by its deterministic ID.
// Returns (nil, nil) when no receipt exists, and a non-nil error only for
// an actual read failure — callers fail closed on that error. A transient
// lock-contention failure (SQLITE_BUSY) is retried once after a short
// backoff before the error is reported, so routine contention does not
// deny a valid mutation.
func (d *DB) LookupReceipt(ctx context.Context, receiptID string) (*receipt.Receipt, error) {
	return lookupWithBusyRetry(ctx, func() (*receipt.Receipt, error) {
		return d.lookupReceipt(ctx, receiptID)
	})
}

// lookupWithBusyRetry retries a lock-contention (SQLITE_BUSY) failure once
// after a short backoff so transient write-lock contention does not surface
// as a denied mutation. Any other error, or a context cancellation during
// the backoff, returns without retrying.
func lookupWithBusyRetry(ctx context.Context, lookup func() (*receipt.Receipt, error)) (*receipt.Receipt, error) {
	r, err := lookup()
	if err != nil && isBusy(err) {
		timer := time.NewTimer(receiptBusyRetryDelay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-timer.C:
			r, err = lookup()
		}
	}
	return r, err
}

func (d *DB) lookupReceipt(ctx context.Context, receiptID string) (*receipt.Receipt, error) {
	row := d.sql.QueryRowContext(ctx, `
		SELECT id, user_name, conversation_id, tool_name, outcome, created_at
		FROM receipts WHERE id = ?
	`, receiptID)
	var (
		r       receipt.Receipt
		outcome int64
		created string
	)
	err := row.Scan(&r.ID, &r.UserName, &r.ConversationID, &r.ToolName, &outcome, &created)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("looking up receipt: %w", err)
	}
	r.Outcome = receipt.Outcome(outcome)
	r.CreatedAt, _ = time.Parse(time.RFC3339, created)
	return &r, nil
}

// ForConversation lists all receipts for a (user, conversation) pair,
// ordered by creation time ascending.
func (d *DB) ForConversation(ctx context.Context, userName, convID string) ([]*receipt.Receipt, error) {
	rows, err := d.sql.QueryContext(ctx, `
		SELECT id, user_name, conversation_id, tool_name, outcome, created_at
		FROM receipts
		WHERE user_name = ? AND conversation_id = ?
		ORDER BY created_at ASC
	`, userName, convID)
	if err != nil {
		return nil, fmt.Errorf("querying receipts for conversation: %w", err)
	}
	defer rows.Close()

	var out []*receipt.Receipt
	for rows.Next() {
		var (
			r       receipt.Receipt
			outcome int64
			created string
		)
		if err := rows.Scan(&r.ID, &r.UserName, &r.ConversationID, &r.ToolName, &outcome, &created); err != nil {
			return nil, fmt.Errorf("scanning receipt row: %w", err)
		}
		r.Outcome = receipt.Outcome(outcome)
		r.CreatedAt, _ = time.Parse(time.RFC3339, created)
		out = append(out, &r)
	}
	return out, rows.Err()
}
