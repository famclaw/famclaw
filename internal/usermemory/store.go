package usermemory

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/famclaw/famclaw/internal/store"
)

// Store is the data-access layer for per-user memory.
// It wraps the project's *store.DB; it does not own the connection.
type Store struct {
	db *store.DB
}

// NewStore wraps a *store.DB. The caller is responsible for having run
// the migration (store.Open() does this automatically).
func NewStore(db *store.DB) *Store {
	return &Store{db: db}
}

// Memory is one row of user_memories.
type Memory struct {
	ID        int64
	UserName  string
	Category  string
	Label     string
	Value     string
	Pinned    bool
	CreatedAt time.Time
	UpdatedAt time.Time
}

// MaxMemoriesPerUser is the per-user memory cap. UpsertMemory evicts the
// least-recently-updated rows beyond this count; the web UI surfaces the
// count against this cap (e.g. "X / 100").
const MaxMemoriesPerUser = 100

// UpsertMemory inserts or updates a memory row.
// UNIQUE(user_name, category, label) determines upsert key;
// value/updated_at overwritten on conflict.
// On return, *m is fully reloaded from the persisted row.
func (s *Store) UpsertMemory(ctx context.Context, m *Memory) error {
	tx, err := s.db.SQL().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("upsert memory begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().Unix()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO user_memories (user_name, category, label, value, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(user_name, category, label) DO UPDATE SET
		  value      = excluded.value,
		  updated_at = excluded.updated_at`,
		m.UserName, m.Category, m.Label, m.Value, now, now); err != nil {
		return fmt.Errorf("upsert memory: %w", err)
	}

	// Reload the persisted row so callers see exactly what's in the DB.
	var (
		id        int64
		userName  string
		category  string
		label     string
		value     string
		pinned    int
		createdAt int64
		updatedAt int64
	)
	if err := tx.QueryRowContext(ctx, `
		SELECT id, user_name, category, label, value, pinned, created_at, updated_at
		FROM user_memories WHERE user_name = ? AND category = ? AND label = ?`,
		m.UserName, m.Category, m.Label).Scan(
		&id, &userName, &category, &label, &value, &pinned, &createdAt, &updatedAt); err != nil {
		return fmt.Errorf("upsert memory reload: %w", err)
	}

	// Enforce the per-user cap: keep the most-recently-updated rows, evict
	// the rest. Pinned memories are exempt — they always ride in the core
	// prompt block, so the cap only applies to unpinned rows.
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM user_memories
		WHERE user_name = ? AND pinned = 0 AND id NOT IN (
			SELECT id FROM user_memories
			WHERE user_name = ? AND pinned = 0
			ORDER BY updated_at DESC, id DESC
			LIMIT ?
		)`, m.UserName, m.UserName, MaxMemoriesPerUser); err != nil {
		return fmt.Errorf("upsert memory evict: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("upsert memory commit: %w", err)
	}

	m.ID = id
	m.UserName = userName
	m.Category = category
	m.Label = label
	m.Value = value
	m.Pinned = pinned != 0
	m.CreatedAt = time.Unix(createdAt, 0)
	m.UpdatedAt = time.Unix(updatedAt, 0)
	return nil
}

// ListMemories returns memories for a user, optionally filtered by category.
// Ordered by category, label.
func (s *Store) ListMemories(ctx context.Context, userName, category string) ([]Memory, error) {
	q := `SELECT id, user_name, category, label, value, pinned, created_at, updated_at
	      FROM user_memories WHERE user_name = ?`
	var args []any = []any{userName}
	if category != "" {
		q += ` AND category = ?`
		args = append(args, category)
	}
	q += ` ORDER BY category, label`

	rows, err := s.db.SQL().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list memories: %w", err)
	}
	defer rows.Close()

	var out []Memory
	for rows.Next() {
		var m Memory
		var pinned int
		var createdAt, updatedAt int64
		if err := rows.Scan(&m.ID, &m.UserName, &m.Category, &m.Label, &m.Value, &pinned, &createdAt, &updatedAt); err != nil {
			return nil, fmt.Errorf("scan memory: %w", err)
		}
		m.Pinned = pinned != 0
		m.CreatedAt = time.Unix(createdAt, 0)
		m.UpdatedAt = time.Unix(updatedAt, 0)
		out = append(out, m)
	}
	return out, rows.Err()
}

// SearchMemories returns memories for a user matching a case-insensitive
// substring across label, value, and category, optionally narrowed by
// category. When query is empty, behaves like ListMemories.
// Ordered by category, label.
func (s *Store) SearchMemories(ctx context.Context, userName, category, query string) ([]Memory, error) {
	q := `SELECT id, user_name, category, label, value, pinned, created_at, updated_at
	      FROM user_memories WHERE user_name = ?`
	var args []any = []any{userName}
	if category != "" {
		q += ` AND category = ?`
		args = append(args, category)
	}
	if query != "" {
		pattern := "%" + escapeLike(query) + "%"
		q += ` AND (LOWER(label) LIKE LOWER(?) ESCAPE '\'`
		q += ` OR LOWER(value) LIKE LOWER(?) ESCAPE '\'`
		q += ` OR LOWER(category) LIKE LOWER(?) ESCAPE '\')`
		args = append(args, pattern, pattern, pattern)
	}
	q += ` ORDER BY category, label`

	rows, err := s.db.SQL().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("search memories: %w", err)
	}
	defer rows.Close()

	var out []Memory
	for rows.Next() {
		m, err := scanMemory(rows)
		if err != nil {
			return nil, fmt.Errorf("scan memory: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// escapeLike escapes LIKE wildcard characters in s so the result can be used
// as a literal substring within a LIKE pattern that uses backslash as the
// escape character. % and _ are LIKE metacharacters; \ is the escape character.
func escapeLike(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case '\\', '%', '_':
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// DeleteMemory removes one memory row by id, scoped to userName so a caller
// can never delete another user's row. Returns whether a row was deleted
// (false when the id didn't exist or belonged to another user).
func (s *Store) DeleteMemory(ctx context.Context, userName string, id int64) (bool, error) {
	res, err := s.db.SQL().ExecContext(ctx,
		`DELETE FROM user_memories WHERE id = ? AND user_name = ?`, id, userName)
	if err != nil {
		return false, fmt.Errorf("delete memory: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("delete memory rows affected: %w", err)
	}
	return n > 0, nil
}

// SetMemoryPinned flips the pinned flag of one memory row, scoped to
// userName so a caller can never touch another user's row. Pinned memories
// always ride in the core prompt block and are exempt from the per-user
// eviction cap. Returns whether a row was updated (false when the id didn't
// exist or belonged to another user).
func (s *Store) SetMemoryPinned(ctx context.Context, userName string, id int64, pinned bool) (bool, error) {
	pinnedInt := 0
	if pinned {
		pinnedInt = 1
	}
	res, err := s.db.SQL().ExecContext(ctx,
		`UPDATE user_memories SET pinned = ?, updated_at = ? WHERE id = ? AND user_name = ?`,
		pinnedInt, time.Now().Unix(), id, userName)
	if err != nil {
		return false, fmt.Errorf("set memory pinned: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("set memory pinned rows affected: %w", err)
	}
	return n > 0, nil
}

// UpdateMemoryValue replaces the value of one memory row, scoped to userName
// so a caller can never update another user's row. Returns whether a row was
// updated (false when the id didn't exist or belonged to another user).
func (s *Store) UpdateMemoryValue(ctx context.Context, userName string, id int64, value string) (bool, error) {
	res, err := s.db.SQL().ExecContext(ctx,
		`UPDATE user_memories SET value = ?, updated_at = ? WHERE id = ? AND user_name = ?`,
		value, time.Now().Unix(), id, userName)
	if err != nil {
		return false, fmt.Errorf("update memory value: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("update memory value rows affected: %w", err)
	}
	return n > 0, nil
}

// GetMemoryByID returns one memory row by id, scoped to userName. Returns
// sql.ErrNoRows when the id doesn't exist or belongs to another user.
func (s *Store) GetMemoryByID(ctx context.Context, userName string, id int64) (*Memory, error) {
	var m Memory
	var pinned int
	var createdAt, updatedAt int64
	err := s.db.SQL().QueryRowContext(ctx, `
		SELECT id, user_name, category, label, value, pinned, created_at, updated_at
		FROM user_memories WHERE id = ? AND user_name = ?`, id, userName).Scan(
		&m.ID, &m.UserName, &m.Category, &m.Label, &m.Value, &pinned, &createdAt, &updatedAt)
	if err == sql.ErrNoRows {
		return nil, sql.ErrNoRows
	}
	if err != nil {
		return nil, fmt.Errorf("get memory by id: %w", err)
	}
	m.Pinned = pinned != 0
	m.CreatedAt = time.Unix(createdAt, 0)
	m.UpdatedAt = time.Unix(updatedAt, 0)
	return &m, nil
}

// DeleteMemoryByKey removes a memory by user_name, category, label.
// Returns sql.ErrNoRows if no rows were deleted (idempotent behavior preserved).
func (s *Store) DeleteMemoryByKey(ctx context.Context, userName, category, label string) error {
	result, err := s.db.SQL().ExecContext(ctx,
		`DELETE FROM user_memories WHERE user_name = ? AND category = ? AND label = ?`,
		userName, category, label)
	if err != nil {
		return fmt.Errorf("delete memory by key: %w", err)
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("delete memory by key rows affected: %w", err)
	}
	if rowsAffected == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// GetMemoryByKey retrieves a single memory by user_name, category, label.
// Returns sql.ErrNoRows if not found.
func (s *Store) GetMemoryByKey(ctx context.Context, userName, category, label string) (*Memory, error) {
	var m Memory
	var pinned int
	var createdAt, updatedAt int64
	err := s.db.SQL().QueryRowContext(ctx, `
		SELECT id, user_name, category, label, value, pinned, created_at, updated_at
		FROM user_memories WHERE user_name = ? AND category = ? AND label = ?`,
		userName, category, label).Scan(
		&m.ID, &m.UserName, &m.Category, &m.Label, &m.Value, &pinned, &createdAt, &updatedAt)
	if err == sql.ErrNoRows {
		return nil, sql.ErrNoRows
	}
	if err != nil {
		return nil, fmt.Errorf("get memory by key: %w", err)
	}
	m.Pinned = pinned != 0
	m.CreatedAt = time.Unix(createdAt, 0)
	m.UpdatedAt = time.Unix(updatedAt, 0)
	return &m, nil
}

// memoryUserNames returns the distinct user names that have at least one
// memory row. Used by the consolidation pass to enumerate targets.
func (s *Store) memoryUserNames(ctx context.Context) ([]string, error) {
	rows, err := s.db.SQL().QueryContext(ctx,
		`SELECT DISTINCT user_name FROM user_memories ORDER BY user_name`)
	if err != nil {
		return nil, fmt.Errorf("list memory users: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("scan memory user: %w", err)
		}
		if name != "" {
			out = append(out, name)
		}
	}
	return out, rows.Err()
}

// MemoryCategories returns distinct categories used by a user.
func (s *Store) MemoryCategories(ctx context.Context, userName string) ([]string, error) {
	rows, err := s.db.SQL().QueryContext(ctx,
		`SELECT DISTINCT category FROM user_memories WHERE user_name = ? ORDER BY category`, userName)
	if err != nil {
		return nil, fmt.Errorf("list categories: %w", err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var cat string
		if err := rows.Scan(&cat); err != nil {
			return nil, fmt.Errorf("scan category: %w", err)
		}
		out = append(out, cat)
	}
	return out, rows.Err()
}

// scanMemory is a helper for scanning a memory row.
func scanMemory(rows *sql.Rows) (Memory, error) {
	var m Memory
	var pinned int
	var createdAt, updatedAt int64
	if err := rows.Scan(&m.ID, &m.UserName, &m.Category, &m.Label, &m.Value, &pinned, &createdAt, &updatedAt); err != nil {
		return Memory{}, err
	}
	m.Pinned = pinned != 0
	m.CreatedAt = time.Unix(createdAt, 0)
	m.UpdatedAt = time.Unix(updatedAt, 0)
	return m, nil
}
