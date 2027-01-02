// Package store provides a SQLite-backed persistent store for FamClaw.
// Uses modernc.org/sqlite — pure Go, no CGO, cross-compiles to arm/arm64/android.
package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// ErrApprovalAlreadyDecided is returned by DecideApprovalWithNote when the
// target approval is missing OR is no longer in `pending` state. Distinguishing
// this from a generic error lets callers surface "already decided" instead of
// "not found" and prevents two parents from racing to overwrite each other's
// decisions.
var ErrApprovalAlreadyDecided = errors.New("approval not found or already decided")

// DB is the FamClaw database.
type DB struct {
	sql               *sql.DB
	approvalNotifyMu  sync.Mutex
	approvalNotifying map[approvalNotificationKey]struct{}
}

type approvalNotificationKey struct {
	id     string
	expiry string
}

// Open opens (or creates) the SQLite database at the given path.
func Open(path string) (*DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, fmt.Errorf("creating db dir: %w", err)
	}

	db, err := sql.Open("sqlite", path+"?_journal=WAL&_timeout=5000&_fk=true")
	if err != nil {
		return nil, fmt.Errorf("opening sqlite: %w", err)
	}

	// Single writer, multiple readers — optimal for RPi
	db.SetMaxOpenConns(1)

	s := &DB{sql: db}
	if err := s.migrate(); err != nil {
		return nil, fmt.Errorf("migration: %w", err)
	}
	return s, nil
}

// Close closes the database.
func (d *DB) Close() error { return d.sql.Close() }

// SQL returns the underlying *sql.DB. Exposed so callers in other packages
// (notably web.Server, which needs raw access for vault_secrets and session
// helpers) can run ad-hoc queries without DB having to grow a wrapper method
// for every shape. Use sparingly — prefer adding a typed method on *DB when
// the query has more than one call site.
func (d *DB) SQL() *sql.DB { return d.sql }

// ── Schema ────────────────────────────────────────────────────────────────────

func (d *DB) migrate() error {
	_, err := d.sql.Exec(`
	CREATE TABLE IF NOT EXISTS conversations (
		id          TEXT PRIMARY KEY,
		user_name   TEXT NOT NULL,
		created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		updated_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS messages (
		id              INTEGER PRIMARY KEY AUTOINCREMENT,
		conversation_id TEXT NOT NULL REFERENCES conversations(id),
		role            TEXT NOT NULL,  -- user | assistant | system
		content         TEXT NOT NULL,
		category        TEXT,
		policy_action   TEXT,           -- allow | block | request_approval | pending
		gateway         TEXT NOT NULL DEFAULT 'unknown',  -- telegram | discord | whatsapp | web
		channel_key     TEXT NOT NULL DEFAULT '',  -- platform group/channel ID; '' for DMs
		sender          TEXT NOT NULL DEFAULT '',  -- speaker display name for shared group turns; '' otherwise
		user_name       TEXT NOT NULL DEFAULT '',  -- config name of the family member whose turn this row is; '' for legacy rows
		tool_summary    TEXT,                      -- compact tool-execution receipt replayed into LLM context with this assistant row; NULL/'' = none
		created_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS approvals (
		id             TEXT PRIMARY KEY,
		user_name      TEXT NOT NULL,
		user_display   TEXT NOT NULL,
		age_group      TEXT NOT NULL,
		category       TEXT NOT NULL,
		query_text     TEXT NOT NULL,
		status         TEXT NOT NULL DEFAULT 'pending', -- pending|approved|denied|expired
		created_at     DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		updated_at     DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		expires_at     DATETIME NOT NULL,
		decided_by     TEXT,
		decision_note  TEXT
	);

	CREATE TABLE IF NOT EXISTS skills (
		id              TEXT PRIMARY KEY,   -- slug, e.g. "web-search"
		name            TEXT NOT NULL,
		description     TEXT,
		source_url      TEXT,
		version         TEXT,
		enabled         INTEGER NOT NULL DEFAULT 1,
		seccheck_score  INTEGER,
		seccheck_verdict TEXT,
		installed_at    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		updated_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS seccheck_reports (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		skill_id    TEXT,
		repo_url    TEXT NOT NULL,
		commit_sha  TEXT,
		score       INTEGER NOT NULL,
		verdict     TEXT NOT NULL,
		summary     TEXT NOT NULL,
		report_json TEXT NOT NULL,       -- full JSON report
		created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS gateway_accounts (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		user_name   TEXT NOT NULL,
		gateway     TEXT NOT NULL,
		external_id TEXT NOT NULL,
		created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		UNIQUE(gateway, external_id)
	);

	CREATE INDEX IF NOT EXISTS idx_messages_conv ON messages(conversation_id);
	CREATE INDEX IF NOT EXISTS idx_approvals_status ON approvals(status);
	CREATE INDEX IF NOT EXISTS idx_approvals_user ON approvals(user_name);
	CREATE INDEX IF NOT EXISTS idx_gateway_accounts_lookup ON gateway_accounts(gateway, external_id);

	CREATE TABLE IF NOT EXISTS unknown_accounts (
		id           INTEGER PRIMARY KEY AUTOINCREMENT,
		gateway      TEXT NOT NULL,
		external_id  TEXT NOT NULL,
		display_name TEXT NOT NULL DEFAULT '',
		first_seen   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		last_seen    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		attempts     INTEGER NOT NULL DEFAULT 1,
		UNIQUE(gateway, external_id)
	);
	CREATE INDEX IF NOT EXISTS idx_unknown_accounts_lookup ON unknown_accounts(gateway, external_id);

	CREATE TABLE IF NOT EXISTS used_tokens (
		token_hash TEXT PRIMARY KEY,
		used_at    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);
	CREATE INDEX IF NOT EXISTS idx_used_tokens_used_at ON used_tokens(used_at);

	CREATE TABLE IF NOT EXISTS installed_skills (
		id              INTEGER PRIMARY KEY AUTOINCREMENT,
		name            TEXT NOT NULL UNIQUE,
		repo_url        TEXT NOT NULL,
		installed_at    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		installed_by    TEXT,
		version         TEXT NOT NULL,
		version_sha     TEXT NOT NULL,
		tool_def_hash   TEXT,
		hb_verdict      TEXT,
		update_policy   TEXT NOT NULL DEFAULT 'ask',
		last_checked    DATETIME,
		update_available TEXT,
		previous_version TEXT,
		previous_sha    TEXT,
		disabled        BOOLEAN DEFAULT FALSE,
		forced_install  BOOLEAN DEFAULT FALSE
	);

	CREATE TABLE IF NOT EXISTS skill_update_checks (
		id              INTEGER PRIMARY KEY AUTOINCREMENT,
		skill_name      TEXT NOT NULL,
		checked_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		current_version TEXT NOT NULL,
		found_version   TEXT,
		verdict         TEXT,
		tool_def_changed BOOLEAN DEFAULT FALSE,
		installed       BOOLEAN DEFAULT FALSE,
		notes           TEXT
	);

	CREATE TABLE IF NOT EXISTS quarantine (
		scan_target  TEXT PRIMARY KEY,
		tool_name    TEXT NOT NULL,
		verdict      TEXT NOT NULL,
		reasoning    TEXT,
		key_finding  TEXT,
		blocked_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS research_tasks (
		user_name       TEXT NOT NULL,
		agent_id        TEXT NOT NULL,
		prompt          TEXT NOT NULL,
		status          TEXT NOT NULL,                  -- running|completed|failed|timed_out|interrupted
		result          TEXT,                           -- subagent output (completed) or error text (failed/timed_out/interrupted)
		deliverable     TEXT,                           -- formatted message intended for the originating conversation
		delivered       INTEGER NOT NULL DEFAULT 0,     -- whether the result reached the originating channel
		delivery_err    TEXT,                           -- delivery failure reason when not delivered
		gateway         TEXT,                           -- originating gateway name
		chat_id         TEXT,                           -- originating chat id
		attempts        INTEGER NOT NULL DEFAULT 0,     -- how many times this (user, agent_id) task has been started
		preset          TEXT NOT NULL DEFAULT '',       -- subagent preset name, if any
		tools           TEXT NOT NULL DEFAULT '',       -- JSON array of allowed tool names
		handoff_payload TEXT NOT NULL DEFAULT '',       -- JSON structured handoff for the parent agent
		artifact_refs   TEXT NOT NULL DEFAULT '',       -- JSON array of delivered artifact file paths
		created_at      INTEGER NOT NULL,               -- unix seconds
		started_at      INTEGER NOT NULL,               -- unix seconds
		ended_at        INTEGER                         -- unix seconds; null while running
	);
	CREATE UNIQUE INDEX IF NOT EXISTS idx_research_tasks_pk ON research_tasks(user_name, agent_id);
	CREATE INDEX IF NOT EXISTS idx_research_tasks_status ON research_tasks(status);
	CREATE INDEX IF NOT EXISTS idx_research_tasks_user ON research_tasks(user_name);

	CREATE TABLE IF NOT EXISTS audit_log (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		actor_name  TEXT NOT NULL,
		gateway     TEXT NOT NULL,
		tool_name   TEXT NOT NULL,
		args        TEXT NOT NULL,
		ts          DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);
	CREATE INDEX IF NOT EXISTS idx_audit_log_actor ON audit_log(actor_name);
	CREATE INDEX IF NOT EXISTS idx_audit_log_ts ON audit_log(ts);

	CREATE TABLE IF NOT EXISTS user_role_overrides (
		user_name   TEXT PRIMARY KEY,
		role        TEXT NOT NULL,
		age_group   TEXT NOT NULL,
		set_by      TEXT NOT NULL,
		set_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS web_sessions (
		id          TEXT PRIMARY KEY NOT NULL,
		user_id     INTEGER NOT NULL DEFAULT 0,
		user_name   TEXT NOT NULL DEFAULT '',
		created_at  INTEGER NOT NULL,
		expires_at  INTEGER NOT NULL,
		last_seen   INTEGER NOT NULL,
		ip          TEXT NOT NULL DEFAULT '',
		user_agent  TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX IF NOT EXISTS idx_web_sessions_expires_at ON web_sessions(expires_at);

	CREATE TABLE IF NOT EXISTS vault_secrets (
		name        TEXT PRIMARY KEY NOT NULL,
		ciphertext  BLOB NOT NULL,
		updated_at  INTEGER NOT NULL DEFAULT 0
	);

	-- Phase 2 — tool result spillover cache + audit log.
	-- See docs/superpowers/specs/2026-05-12-context-management-design.md §3.
	CREATE TABLE IF NOT EXISTS tool_result_cache (
		id            TEXT PRIMARY KEY,
		user_name     TEXT NOT NULL,
		conv_id       TEXT NOT NULL,
		tool_name     TEXT NOT NULL,
		args_hash     TEXT NOT NULL,
		payload_path  TEXT NOT NULL,
		bytes         INTEGER NOT NULL,
		content_type  TEXT NOT NULL,
		created_at    INTEGER NOT NULL,
		expires_at    INTEGER NOT NULL,
		accessed_at   INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_tool_cache_user_conv ON tool_result_cache (user_name, conv_id);
	CREATE INDEX IF NOT EXISTS idx_tool_cache_dedup     ON tool_result_cache (user_name, tool_name, args_hash);
	CREATE INDEX IF NOT EXISTS idx_tool_cache_expires   ON tool_result_cache (expires_at);

	CREATE TABLE IF NOT EXISTS tool_result_audit (
		id                TEXT PRIMARY KEY,
		user_name         TEXT NOT NULL,
		conv_id           TEXT NOT NULL,
		tool_name         TEXT NOT NULL,
		args_hash         TEXT NOT NULL,
		args_summary      TEXT NOT NULL,
		bytes             INTEGER NOT NULL,
		content_type      TEXT NOT NULL,
		category          TEXT,
		created_at        INTEGER NOT NULL,
		payload_id        TEXT,
		payload_purged_at INTEGER
	);
	CREATE INDEX IF NOT EXISTS idx_tool_audit_user_conv ON tool_result_audit (user_name, conv_id);
	CREATE INDEX IF NOT EXISTS idx_tool_audit_created   ON tool_result_audit (created_at);

	-- Phase 3.3 — family state (shared family memory).
	-- See docs/superpowers/specs/2026-05-13-family-state-design.md.
	CREATE TABLE IF NOT EXISTS family_fact_categories (
		name          TEXT PRIMARY KEY,
		description   TEXT NOT NULL,
		always_inject INTEGER NOT NULL DEFAULT 0,
		is_builtin    INTEGER NOT NULL DEFAULT 0,
		created_at    INTEGER NOT NULL,
		updated_at    INTEGER NOT NULL
	);

	CREATE TABLE IF NOT EXISTS family_facts (
		id         INTEGER PRIMARY KEY AUTOINCREMENT,
		category   TEXT NOT NULL REFERENCES family_fact_categories(name) ON DELETE RESTRICT,
		subject    TEXT NOT NULL,
		label      TEXT NOT NULL,
		value      TEXT NOT NULL,
		recurrence TEXT DEFAULT NULL,
		created_by TEXT NOT NULL,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		UNIQUE(category, subject, label)
	);
	CREATE INDEX IF NOT EXISTS idx_family_facts_subject  ON family_facts(subject);
	CREATE INDEX IF NOT EXISTS idx_family_facts_category ON family_facts(category);

	-- Phase 3.4 — todo lists (per-user).
	CREATE TABLE IF NOT EXISTS todos (
		id         INTEGER PRIMARY KEY AUTOINCREMENT,
		user_name  TEXT NOT NULL,
		text       TEXT NOT NULL,
		completed  INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_todos_user ON todos(user_name);
	CREATE INDEX IF NOT EXISTS idx_todos_user_completed ON todos(user_name, completed);

	-- Phase 4 — reminders (fire-once scheduled notifications).
	-- See internal/reminder/ for scheduler and delivery logic.
	CREATE TABLE IF NOT EXISTS reminders (
		id             INTEGER PRIMARY KEY AUTOINCREMENT,
		user_name      TEXT NOT NULL,
		gateway        TEXT NOT NULL,
		external_id    TEXT NOT NULL,
		group_id       TEXT DEFAULT '',
		is_group       INTEGER NOT NULL DEFAULT 0,
		message        TEXT NOT NULL,
		due_at         TEXT NOT NULL,
		dispatched     INTEGER NOT NULL DEFAULT 0,
		dispatched_at  TEXT DEFAULT '',
		created_at         TEXT NOT NULL,
		setter_gateway     TEXT DEFAULT '',
		setter_external_id TEXT DEFAULT '',
		delivery_attempts  INTEGER NOT NULL DEFAULT 0,
		delivery_state     TEXT NOT NULL DEFAULT 'pending',
		terminal_attempts  INTEGER NOT NULL DEFAULT 0,
		undelivered_reason TEXT DEFAULT ''
	);
	CREATE INDEX IF NOT EXISTS idx_reminders_due_at ON reminders(due_at);
	CREATE INDEX IF NOT EXISTS idx_reminders_user_dispatched ON reminders(user_name, dispatched);

-- Reminders that could not be delivered (dead channel, exhausted retries).
-- The content is kept here so a delivery failure is never silently lost and
-- the user can query what they missed (web: /api/reminders/undelivered).
	CREATE TABLE IF NOT EXISTS undelivered_reminders (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		reminder_id INTEGER NOT NULL,
		user_name   TEXT NOT NULL,
		gateway     TEXT NOT NULL,
		chat_id     TEXT NOT NULL,
		message     TEXT NOT NULL,
		reason      TEXT NOT NULL,
		created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);
	CREATE INDEX IF NOT EXISTS idx_undelivered_reminders_user ON undelivered_reminders(user_name);
	CREATE INDEX IF NOT EXISTS idx_undelivered_reminders_created_at ON undelivered_reminders(created_at);

	-- Phase 4 — per-user memory (scoped by user identity, not shared family-wide).
	-- See docs/superpowers/specs/2026-07-14-user-memory-design.md.
	CREATE TABLE IF NOT EXISTS user_memories (
		id         INTEGER PRIMARY KEY AUTOINCREMENT,
		user_name  TEXT NOT NULL,
		category   TEXT NOT NULL,
		label      TEXT NOT NULL,
		value      TEXT NOT NULL,
				created_at INTEGER NOT NULL,
				updated_at INTEGER NOT NULL,
				pinned     INTEGER NOT NULL DEFAULT 0,
				UNIQUE(user_name, category, label)
			);
			CREATE INDEX IF NOT EXISTS idx_user_memories_user ON user_memories(user_name);
			CREATE INDEX IF NOT EXISTS idx_user_memories_category ON user_memories(category);

			-- Shared task table for task assignments with owner acceptance tracking
			CREATE TABLE IF NOT EXISTS shared_tasks (
				id          INTEGER PRIMARY KEY AUTOINCREMENT,
				owner       TEXT NOT NULL,
				text        TEXT NOT NULL,
				due_at      TEXT NOT NULL,
				source      TEXT NOT NULL,
				completed   INTEGER NOT NULL DEFAULT 0,
				accepted    INTEGER NOT NULL DEFAULT 0,
				declined    INTEGER NOT NULL DEFAULT 0,
				handed_back INTEGER NOT NULL DEFAULT 0,
				created_at  INTEGER NOT NULL,
				updated_at  INTEGER NOT NULL
			);
			CREATE INDEX IF NOT EXISTS idx_shared_tasks_owner ON shared_tasks(owner);
			CREATE INDEX IF NOT EXISTS idx_shared_tasks_completed ON shared_tasks(completed);
			CREATE INDEX IF NOT EXISTS idx_shared_tasks_accepted ON shared_tasks(accepted);
			CREATE INDEX IF NOT EXISTS idx_shared_tasks_due_at ON shared_tasks(due_at);
			CREATE INDEX IF NOT EXISTS idx_shared_tasks_updated_at ON shared_tasks(updated_at);

		-- Shared task index for outstanding tasks (not completed, not declined, not handed back)
		CREATE INDEX IF NOT EXISTS idx_shared_tasks_outstanding ON shared_tasks(owner, completed, declined, handed_back);

		-- Scoped mutation receipts: records the actual outcome of a mutation tool
		-- call, keyed by a deterministic (user, conversation, tool, args) hash.
		-- Cross-user isolation is enforced by the user_name column in all queries.
		-- Replay prevention: the PK constraint rejects a second insert of the same
		-- deterministic ID.
		CREATE TABLE IF NOT EXISTS receipts (
			id              TEXT PRIMARY KEY,
			user_name       TEXT NOT NULL,
			conversation_id TEXT NOT NULL,
			tool_name       TEXT NOT NULL,
			args_json       TEXT NOT NULL,
			outcome         INTEGER NOT NULL,
			created_at      TEXT NOT NULL
		);
		CREATE INDEX IF NOT EXISTS idx_receipts_user_conv ON receipts(user_name, conversation_id);

		-- One-time data-migration markers: name is a stable migration id,
		-- applied_at an RFC3339 timestamp. Guards one-shot backfills/redactions
		-- so they run exactly once instead of scanning on every Open.
		CREATE TABLE IF NOT EXISTS migration_markers (
			name       TEXT PRIMARY KEY,
			applied_at TEXT NOT NULL
		);

		-- Phase 5 — recurring schedules and their occurrence ledger.
		-- schedules holds the recurrence definition; next_fire_at is
		-- precomputed in UTC by the reminder layer
		-- (internal/reminder/recurrence.go). occurrences is the truthful
		-- ledger: scheduled vs fired vs missed, never fabricated. Delivery
		-- truth lives in reminders.delivery_state and is JOINed for the
		-- ledger — occurrence.state never conflates "fired" with "delivered".
		CREATE TABLE IF NOT EXISTS schedules (
			id           INTEGER PRIMARY KEY AUTOINCREMENT,
			owner_user   TEXT NOT NULL,
			timezone     TEXT NOT NULL,
			recurrence   TEXT NOT NULL,
			message      TEXT NOT NULL,
			gateway      TEXT NOT NULL DEFAULT '',
			external_id  TEXT NOT NULL DEFAULT '',
			group_id     TEXT DEFAULT '',
			is_group     INTEGER NOT NULL DEFAULT 0,
			next_fire_at TEXT NOT NULL,
			status       TEXT NOT NULL DEFAULT 'active',
			created_by   TEXT NOT NULL DEFAULT '',
			created_at   TEXT NOT NULL,
			updated_at   TEXT NOT NULL
		);
		CREATE INDEX IF NOT EXISTS idx_schedules_owner ON schedules(owner_user);
		CREATE INDEX IF NOT EXISTS idx_schedules_due ON schedules(status, next_fire_at);

		-- UNIQUE(schedule_id, occurrence_at) is the no-double-fire guard: a
		-- backward clock jump (or a restart re-encountering an old instant)
		-- can never materialize the same occurrence twice.
		CREATE TABLE IF NOT EXISTS occurrences (
			id            INTEGER PRIMARY KEY AUTOINCREMENT,
			schedule_id   INTEGER NOT NULL,
			occurrence_at TEXT NOT NULL,
			state         TEXT NOT NULL DEFAULT 'pending',
			fired_at      TEXT,
			reminder_id   INTEGER NOT NULL DEFAULT 0,
			skip_reason   TEXT NOT NULL DEFAULT '',
			UNIQUE(schedule_id, occurrence_at)
		);
		CREATE INDEX IF NOT EXISTS idx_occurrences_schedule ON occurrences(schedule_id, occurrence_at);

		-- Answer-quality feedback ledger: one row per rated assistant message
		-- (message_id UNIQUE — re-rating replaces the row). Privacy-scoped: only
		-- scope IDs, the rating, and the correlated-signal snapshot captured at
		-- rating time are stored — never conversation content. Read-only
		-- additive signal source for the parent diagnostics dashboard and the
		-- future self-improvement loop.
		CREATE TABLE IF NOT EXISTS answer_feedback (
			id                  INTEGER PRIMARY KEY AUTOINCREMENT,
			user_name           TEXT NOT NULL,
			conversation_id     TEXT NOT NULL,
			message_id          INTEGER NOT NULL UNIQUE,
			rating              TEXT NOT NULL,  -- up | down
			provenance_hit      INTEGER NOT NULL DEFAULT 0,
			repeat_guard_hit    INTEGER NOT NULL DEFAULT 0,
			receipt_outcome     TEXT NOT NULL DEFAULT '',  -- '' | confirmed | failed | unknown
			tool_failures_since INTEGER NOT NULL DEFAULT 0,
			created_at          DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);
		CREATE INDEX IF NOT EXISTS idx_answer_feedback_conv ON answer_feedback(conversation_id);
		CREATE INDEX IF NOT EXISTS idx_answer_feedback_user ON answer_feedback(user_name);
		`)
	if err != nil {
		return err
	}

	// Guard for existing deployments that predate the decision_note column.
	// SQLite does not support ADD COLUMN IF NOT EXISTS, so we attempt the
	// ALTER TABLE and ignore the error when the column already exists.
	if _, err := d.sql.ExecContext(context.Background(), `ALTER TABLE approvals ADD COLUMN decision_note TEXT NOT NULL DEFAULT ''`); err != nil {
		if !strings.Contains(err.Error(), "duplicate column name") {
			return fmt.Errorf("migrate add decision_note: %w", err)
		}
	}

	// Existing decisions have unknown relative order; new decisions get a sequence.
	if _, err := d.sql.ExecContext(context.Background(), `ALTER TABLE approvals ADD COLUMN decision_sequence INTEGER NOT NULL DEFAULT 0`); err != nil {
		if !strings.Contains(err.Error(), "duplicate column name") {
			return fmt.Errorf("migrate add approval decision sequence: %w", err)
		}
	}

	// Persist successful parent notifications with their approval generation.
	if _, err := d.sql.ExecContext(context.Background(), `ALTER TABLE approvals ADD COLUMN notification_sent INTEGER NOT NULL DEFAULT 0`); err != nil {
		if !strings.Contains(err.Error(), "duplicate column name") {
			return fmt.Errorf("migrate add approval notification state: %w", err)
		}
	}

	// Guard for existing deployments that predate the reminders table migration.
	// SQLite does not support ADD COLUMN IF NOT EXISTS, so we attempt the
	// ALTER TABLE and ignore the error when the column already exists.
	if _, err := d.sql.ExecContext(context.Background(), `ALTER TABLE reminders ADD COLUMN dispatched INTEGER NOT NULL DEFAULT 0`); err != nil {
		if !strings.Contains(err.Error(), "duplicate column name") {
			return fmt.Errorf("migrate add reminders dispatched: %w", err)
		}
	}

	// Guard for existing deployments that predate the setter_gateway columns.
	// SQLite does not support ADD COLUMN IF NOT EXISTS, so we attempt the
	// ALTER TABLE and ignore the error when the column already exists.
	if _, err := d.sql.ExecContext(context.Background(), `ALTER TABLE reminders ADD COLUMN setter_gateway TEXT DEFAULT ''`); err != nil {
		if !strings.Contains(err.Error(), "duplicate column name") {
			return fmt.Errorf("migrate add reminders setter_gateway: %w", err)
		}
	}
	if _, err := d.sql.ExecContext(context.Background(), `ALTER TABLE reminders ADD COLUMN setter_external_id TEXT DEFAULT ''`); err != nil {
		if !strings.Contains(err.Error(), "duplicate column name") {
			return fmt.Errorf("migrate add reminders setter_external_id: %w", err)
		}
	}

	// Guard for existing deployments that predate the delivery_attempts column.
	// Bounded retry state: each failed dispatch increments this; once it
	// reaches reminder.MaxDeliveryAttempts the scheduler gives up and marks the
	// reminder dispatched, preventing an indefinite retry loop against a
	// permanently-failing destination (e.g. a Discord channel that 404s).
	// SQLite does not support ADD COLUMN IF NOT EXISTS, so we attempt the
	// ALTER TABLE and ignore the error when the column already exists.
	if _, err := d.sql.ExecContext(context.Background(), `ALTER TABLE reminders ADD COLUMN delivery_attempts INTEGER NOT NULL DEFAULT 0`); err != nil {
		if !strings.Contains(err.Error(), "duplicate column name") {
			return fmt.Errorf("migrate add reminders delivery_attempts: %w", err)
		}
	}

	// Guard for existing deployments that predate the truthful
	// delivery-state columns (terminal-state fix). delivery_state separates
	// "delivered to target" from "undelivered but handled": a reminder whose
	// content could not be recorded and whose user could not be notified is
	// undelivered, never dispatched-as-success. terminal_attempts bounds the
	// retry of that terminalization; undelivered_reason carries the
	// delivery-failure reason on the row itself.
	// SQLite does not support ADD COLUMN IF NOT EXISTS, so we attempt the
	// ALTER TABLE and ignore the error when the column already exists.
	if _, err := d.sql.ExecContext(context.Background(), `ALTER TABLE reminders ADD COLUMN delivery_state TEXT NOT NULL DEFAULT 'pending'`); err != nil {
		if !strings.Contains(err.Error(), "duplicate column name") {
			return fmt.Errorf("migrate add reminders delivery_state: %w", err)
		}
	}
	if _, err := d.sql.ExecContext(context.Background(), `ALTER TABLE reminders ADD COLUMN terminal_attempts INTEGER NOT NULL DEFAULT 0`); err != nil {
		if !strings.Contains(err.Error(), "duplicate column name") {
			return fmt.Errorf("migrate add reminders terminal_attempts: %w", err)
		}
	}
	if _, err := d.sql.ExecContext(context.Background(), `ALTER TABLE reminders ADD COLUMN undelivered_reason TEXT DEFAULT ''`); err != nil {
		if !strings.Contains(err.Error(), "duplicate column name") {
			return fmt.Errorf("migrate add reminders undelivered_reason: %w", err)
		}
	}

	// Guard for existing deployments that predate the conversations
	// channel_key column. channel_key holds the channel identity within a
	// gateway (the platform group/channel ID; empty for direct messages) so
	// conversation carry-over never crosses channels: a private DM tail must
	// never be seeded into a group prompt (and vice versa). Legacy rows keep
	// '', which matches DM semantics.
	if _, err := d.sql.ExecContext(context.Background(), `ALTER TABLE conversations ADD COLUMN channel_key TEXT NOT NULL DEFAULT ''`); err != nil {
		if !strings.Contains(err.Error(), "duplicate column name") {
			return fmt.Errorf("migrate add conversations channel_key: %w", err)
		}
	}

	// Guard for existing deployments that predate the conversation summary
	// columns (issue #549). summary holds a compact running digest of the
	// messages that fell out of the recent verbatim window (key decisions,
	// dates, prices, confirmations, open checklist items); summary_upto is
	// the count of leading conversation messages the summary already covers,
	// so refreshes are incremental. Legacy rows keep '' / 0, which means
	// "no summary yet" — the no-op path.
	if _, err := d.sql.ExecContext(context.Background(), `ALTER TABLE conversations ADD COLUMN summary TEXT NOT NULL DEFAULT ''`); err != nil {
		if !strings.Contains(err.Error(), "duplicate column name") {
			return fmt.Errorf("migrate add conversations summary: %w", err)
		}
	}
	if _, err := d.sql.ExecContext(context.Background(), `ALTER TABLE conversations ADD COLUMN summary_upto INTEGER NOT NULL DEFAULT 0`); err != nil {
		if !strings.Contains(err.Error(), "duplicate column name") {
			return fmt.Errorf("migrate add conversations summary_upto: %w", err)
		}
	}
	// Guard for existing deployments that predate the summarizer failure
	// backoff columns (PR #561 review). A persistently broken summarizer
	// (endpoint down, bad key, missing model) must not make every chat turn
	// pay a full failed round trip: summary_failures counts consecutive
	// refresh failures and summary_next_attempt is the unix time before
	// which the refresh is skipped. Legacy rows keep 0 / 0 (no backoff).
	if _, err := d.sql.ExecContext(context.Background(), `ALTER TABLE conversations ADD COLUMN summary_failures INTEGER NOT NULL DEFAULT 0`); err != nil {
		if !strings.Contains(err.Error(), "duplicate column name") {
			return fmt.Errorf("migrate add conversations summary_failures: %w", err)
		}
	}
	if _, err := d.sql.ExecContext(context.Background(), `ALTER TABLE conversations ADD COLUMN summary_next_attempt INTEGER NOT NULL DEFAULT 0`); err != nil {
		if !strings.Contains(err.Error(), "duplicate column name") {
			return fmt.Errorf("migrate add conversations summary_next_attempt: %w", err)
		}
	}

	// Guard for existing deployments that predate the durable research-task
	// checkpoint columns (issue #557). attempts counts how many times the
	// (user_name, agent_id) task has been started (the in-memory scheduler
	// counter resets on restart, so IDs can be reused); preset/tools record
	// the subagent configuration; handoff_payload carries the structured
	// parent handoff JSON; artifact_refs lists the artifact files delivered
	// to the originating conversation. SQLite does not support ADD COLUMN
	// IF NOT EXISTS, so each ALTER ignores the "duplicate column" error.
	for _, stmt := range []string{
		`ALTER TABLE research_tasks ADD COLUMN attempts INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE research_tasks ADD COLUMN preset TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE research_tasks ADD COLUMN tools TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE research_tasks ADD COLUMN handoff_payload TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE research_tasks ADD COLUMN artifact_refs TEXT NOT NULL DEFAULT ''`,
	} {
		if _, err := d.sql.ExecContext(context.Background(), stmt); err != nil {
			if !strings.Contains(err.Error(), "duplicate column name") {
				return fmt.Errorf("migrate research_tasks checkpoint columns: %w", err)
			}
		}
	}

	// Guard for existing deployments that predate the tiered memory layer
	// (issue #556). pinned marks memories that always ride in the bounded
	// core prompt block; unpinned memories fall back to the recall tool
	// once the char budget is used. Legacy rows keep 0 (unpinned), which
	// selects them by recency like before.
	if _, err := d.sql.ExecContext(context.Background(), `ALTER TABLE user_memories ADD COLUMN pinned INTEGER NOT NULL DEFAULT 0`); err != nil {
		if !strings.Contains(err.Error(), "duplicate column name") {
			return fmt.Errorf("migrate add user_memories pinned: %w", err)
		}
	}

	// Same guard for the messages-level channel_key. Carry-over isolation is
	// enforced per MESSAGE (not per conversation anchor): a conversation_id
	// is per-user and can legitimately span DM and group messages within one
	// idle window, so each message row records its own channel identity and
	// the carry-over query matches it strictly. Legacy rows keep '', which
	// matches DM semantics.
	if _, err := d.sql.ExecContext(context.Background(), `ALTER TABLE messages ADD COLUMN channel_key TEXT NOT NULL DEFAULT ''`); err != nil {
		if !strings.Contains(err.Error(), "duplicate column name") {
			return fmt.Errorf("migrate add messages channel_key: %w", err)
		}
	}

	// Same guard for the messages-level sender column. Group
	// conversations are shared across family members, so each user-role
	// message records WHO said it (display name); history rendering
	// prefixes it ("Alice: ...") so the model can attribute speakers.
	// Empty for DMs and assistant rows, which keeps DM rendering
	// byte-identical to the pre-group-attribution behavior.
	if _, err := d.sql.ExecContext(context.Background(), `ALTER TABLE messages ADD COLUMN sender TEXT NOT NULL DEFAULT ''`); err != nil {
		if !strings.Contains(err.Error(), "duplicate column name") {
			return fmt.Errorf("migrate add messages sender: %w", err)
		}
	}

	// Same guard for the messages-level user_name column. Group
	// conversations are shared: the conversations row is owned by whoever
	// posted first, so user-scoped lookups keyed on conversations.user_name
	// miss threads a member only joined after the fact. Recording the
	// posting member on every message row lets those lookups treat any
	// conversation the member has posted in as theirs. Legacy rows keep ''
	// and stay reachable through the conversations.user_name fallback.
	if _, err := d.sql.ExecContext(context.Background(), `ALTER TABLE messages ADD COLUMN user_name TEXT NOT NULL DEFAULT ''`); err != nil {
		if !strings.Contains(err.Error(), "duplicate column name") {
			return fmt.Errorf("migrate add messages user_name: %w", err)
		}
	}

	// Guard for existing deployments that predate the messages-level
	// tool_summary column. The column persists a compact tool-execution
	// receipt ("[Tools executed this turn: ...]") on assistant rows so
	// history replay shows local models that tools actually ran on that
	// turn — without it, replayed history can look like the model produced
	// tool output as plain text and it starts imitating results instead of
	// calling tools. Nullable: legacy rows and rows without tools keep NULL,
	// which readers normalize to ''.
	if _, err := d.sql.ExecContext(context.Background(), `ALTER TABLE messages ADD COLUMN tool_summary TEXT`); err != nil {
		if !strings.Contains(err.Error(), "duplicate column name") {
			return fmt.Errorf("migrate add messages tool_summary: %w", err)
		}
	}
	// One-time data migration: rows already marked dispatched=1 on old
	// deployments keep the legacy semantics (delivered to target, or
	// closed-out). They must not re-enter the delivery queue, and the new
	// truthful states start from 'pending' only for genuinely-pending rows.
	//
	// The legacy "dispatched but state unknown" signature is
	// dispatched=1 AND delivery_state='pending': adding delivery_state above
	// with DEFAULT 'pending' backfills every pre-existing row to 'pending',
	// so a legacy dispatched row reads exactly like that. The guard
	// `AND delivery_state = 'pending'` is what makes this block both
	// idempotent and truthful on every re-run — it lives in migrate(), which
	// runs on each process startup:
	//   - an already-migrated row is now 'delivered', so it no longer matches
	//     'pending' and re-running is a no-op on it;
	//   - rows the truthful lifecycle has moved to 'undelivered' (which sets
	//     dispatched=1 alongside delivery_state='undelivered') are NEVER
	//     re-labelled delivered, so a reminder whose dispatch was recorded
	//     but never delivered is not fabricated into "delivered" on restart.
	// Without the guard, `WHERE dispatched = 1` alone would flip a genuine
	// 'undelivered' row back to 'delivered' on the next Open, defeating the
	// core no-false-delivery invariant this PR exists to protect.
	if _, err := d.sql.ExecContext(context.Background(),
		`UPDATE reminders SET delivery_state = 'delivered' WHERE dispatched = 1 AND delivery_state = 'pending'`); err != nil {
		return fmt.Errorf("migrate map legacy dispatched reminders to delivered: %w", err)
	}

	// One-time data migration: receipt rows written before fail-closed
	// receipt storage persisted the canonical args JSON verbatim, which could
	// retain credentials passed as mutation arguments. Redact the content of
	// every existing row (the column stays for schema compatibility). Replay
	// dedup is unaffected: it works on the deterministic fingerprint ID, not
	// on args_json.
	//
	// Gated by a migration_markers row so the table is scanned exactly once
	// per database instead of on every Open. The predicate also covers a NULL
	// args_json (a NULL comparison yields NULL, so `!= ''` alone would skip
	// such rows). The old bytes remain recoverable from freed pages until
	// VACUUM rewrites the file; VACUUM is deliberately NOT run here — it
	// needs an exclusive lock and rewrites the whole database, which would
	// stall or fail startup — so a warning tells the operator to vacuum
	// during a maintenance window instead.
	var marker int
	markerErr := d.sql.QueryRowContext(context.Background(),
		`SELECT 1 FROM migration_markers WHERE name = 'receipts_args_redacted'`).Scan(&marker)
	if markerErr != nil && !errors.Is(markerErr, sql.ErrNoRows) {
		return fmt.Errorf("migrate check receipt redaction marker: %w", markerErr)
	}
	if markerErr == nil {
		// Already redacted on a previous Open — skip the scan entirely.
	} else {
		res, err := d.sql.ExecContext(context.Background(),
			`UPDATE receipts SET args_json = '' WHERE args_json IS NULL OR args_json != ''`)
		if err != nil {
			return fmt.Errorf("migrate redact legacy receipt args: %w", err)
		}
		if n, _ := res.RowsAffected(); n > 0 {
			log.Printf("store: warning: redacted %d legacy receipt argument row(s); their former values remain recoverable from the database file until VACUUM runs — schedule a VACUUM during a maintenance window (service stopped)", n)
		}
		if _, err := d.sql.ExecContext(context.Background(),
			`INSERT OR IGNORE INTO migration_markers (name, applied_at) VALUES ('receipts_args_redacted', ?)`,
			time.Now().UTC().Format(time.RFC3339)); err != nil {
			return fmt.Errorf("migrate record receipt redaction marker: %w", err)
		}
	}

	// Phase 3.3 seed: built-in family_fact_categories. Idempotent.
	now := time.Now().Unix()
	if _, err := d.sql.ExecContext(context.Background(), `
		INSERT INTO family_fact_categories (name, description, always_inject, is_builtin, created_at, updated_at)
		VALUES
		  ('allergies', 'Per-person allergies and severity. Always visible to the assistant for safety.', 1, 1, ?, ?),
		  ('dietary_restrictions', 'Per-person or family dietary patterns (vegetarian, kosher, halal, gluten-free, etc.). Always visible to the assistant.', 1, 1, ?, ?),
		  ('important_dates', 'Birthdays, anniversaries, recurring family events. Read on demand. Phase 3.1 reminders read this table.', 0, 1, ?, ?),
		  ('pets', 'Family pets — names, species, notes. Read on demand.', 0, 1, ?, ?),
		  ('shared_memories', 'Personal memories explicitly promoted to shared family scope. Read on demand.', 0, 1, ?, ?)
		ON CONFLICT(name) DO NOTHING`,
		now, now, now, now, now, now, now, now, now, now); err != nil {
		return fmt.Errorf("migrate seed family_fact_categories: %w", err)
	}

	// Guard for existing deployments that predate the gateway column on
	// messages. SQLite does not support ADD COLUMN IF NOT EXISTS, so we
	// attempt the ALTER TABLE and ignore the error when the column already
	// exists. Existing rows backfill to 'unknown' via the column default.
	if _, err := d.sql.ExecContext(context.Background(), `ALTER TABLE messages ADD COLUMN gateway TEXT NOT NULL DEFAULT 'unknown'`); err != nil {
		if !strings.Contains(err.Error(), "duplicate column name") {
			return fmt.Errorf("migrate add messages gateway: %w", err)
		}
	}

	// Index for the shared-group-context lookup (LastMessageInChannel):
	// gateway + channel_key + role + created_at. Created after the
	// gateway/channel_key column guards so legacy databases upgrade
	// cleanly; passive group capture runs this query on every
	// non-triggering group message.
	if _, err := d.sql.ExecContext(context.Background(), `CREATE INDEX IF NOT EXISTS idx_messages_channel_lookup ON messages(gateway, channel_key, role, created_at)`); err != nil {
		return fmt.Errorf("migrate create messages channel lookup index: %w", err)
	}

	// Terra F7: bind web sessions to the user's stable config NAME instead of a
	// mutable config-array position. New deployments get the column from the
	// CREATE TABLE above; existing deployments are upgraded here. The legacy
	// user_id position column remains (written as 0) for schema compatibility
	// but is no longer an authority for identity or authorization. Sessions
	// created before this column existed have user_name = '' and are revoked by
	// the web middleware (they cannot be safely re-mapped after a reorder).
	if _, err := d.sql.ExecContext(context.Background(), `ALTER TABLE web_sessions ADD COLUMN user_name TEXT NOT NULL DEFAULT ''`); err != nil {
		if !strings.Contains(err.Error(), "duplicate column name") {
			return fmt.Errorf("migrate add web_sessions user_name: %w", err)
		}
	}

	// Terra F12: normalize legacy role overrides that were written with a
	// cohort string in the role column. The shared schema (used by the policy
	// engine and the gateway) is role ∈ {parent, child} plus a separate
	// age_group cohort. Older rows from the pre-fix set_user_role tool stored
	// the cohort in `role`; backfill age_group and coerce role to "child".
	// Idempotent: after the first run no cohort-valued roles remain.
	if _, err := d.sql.ExecContext(context.Background(),
		`UPDATE user_role_overrides SET age_group = role
		 WHERE role IN ('under_8','age_8_12','age_13_17') AND age_group = ''`); err != nil {
		return fmt.Errorf("migrate normalize role override age_group: %w", err)
	}
	if _, err := d.sql.ExecContext(context.Background(),
		`UPDATE user_role_overrides SET role = 'child'
		 WHERE role IN ('under_8','age_8_12','age_13_17')`); err != nil {
		return fmt.Errorf("migrate normalize role override role: %w", err)
	}

	// Tier 1 conversation recall (search_conversations): FTS5 external-content
	// index over messages. External content means the index never duplicates
	// message text; the three triggers below keep it in sync with every
	// INSERT/UPDATE/DELETE on messages. The DB handle is a single writer
	// (SetMaxOpenConns(1)) under WAL, so this trigger set sees every message
	// write across all paths (agent, web-UI, gateway) without touching
	// SaveMessage.
	//
	// One-shot backfill: CREATE VIRTUAL TABLE IF NOT EXISTS gives no
	// created-or-not signal, so we pre-check sqlite_master. The 'rebuild'
	// command only runs when messages_fts did not exist before this Open,
	// indexing rows written before the triggers existed; repeated Opens
	// never re-scan the corpus.
	var ftsExists int
	if err := d.sql.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='messages_fts'`).Scan(&ftsExists); err != nil {
		return fmt.Errorf("migrate fts pre-check: %w", err)
	}
	ftsCreated := ftsExists == 0
	if ftsCreated {
		if _, err := d.sql.Exec(`
			CREATE VIRTUAL TABLE messages_fts USING fts5(
				content,
				content='messages',
				content_rowid='id',
				tokenize='porter unicode61')`); err != nil {
			return fmt.Errorf("migrate create messages_fts: %w", err)
		}
	}
	// Sync triggers — idempotent, and also cover a partially-migrated DB
	// where the table exists but a trigger was dropped.
	if _, err := d.sql.Exec(`
		CREATE TRIGGER IF NOT EXISTS messages_ai AFTER INSERT ON messages BEGIN
			INSERT INTO messages_fts(rowid, content) VALUES (new.id, new.content);
		END;
		CREATE TRIGGER IF NOT EXISTS messages_ad AFTER DELETE ON messages BEGIN
			INSERT INTO messages_fts(messages_fts, rowid, content) VALUES('delete', old.id, old.content);
		END;
		CREATE TRIGGER IF NOT EXISTS messages_au AFTER UPDATE ON messages BEGIN
			INSERT INTO messages_fts(messages_fts, rowid, content) VALUES('delete', old.id, old.content);
			INSERT INTO messages_fts(rowid, content) VALUES (new.id, new.content);
		END;`); err != nil {
		return fmt.Errorf("migrate fts triggers: %w", err)
	}
	if ftsCreated {
		// Index the rows that predate the triggers (few MB at current size;
		// measured ~44 ms over 2.4k rows).
		if _, err := d.sql.Exec(`INSERT INTO messages_fts(messages_fts) VALUES('rebuild')`); err != nil {
			return fmt.Errorf("migrate fts backfill: %w", err)
		}
	}
	return nil
}

// ── Quarantine ───────────────────────────────────────────────────────────────

// QuarantineEntry represents a blocked tool.
type QuarantineEntry struct {
	ScanTarget string
	ToolName   string
	Verdict    string
	Reasoning  string
	KeyFinding string
	BlockedAt  time.Time
}

// ListQuarantine returns all quarantined entries.
func (d *DB) ListQuarantine() ([]QuarantineEntry, error) {
	rows, err := d.sql.Query(`SELECT scan_target, tool_name, verdict, reasoning, key_finding, blocked_at FROM quarantine`)
	if err != nil {
		return nil, fmt.Errorf("listing quarantine: %w", err)
	}
	defer rows.Close()

	var entries []QuarantineEntry
	for rows.Next() {
		var e QuarantineEntry
		if err := rows.Scan(&e.ScanTarget, &e.ToolName, &e.Verdict, &e.Reasoning, &e.KeyFinding, &e.BlockedAt); err != nil {
			return nil, fmt.Errorf("scanning quarantine row: %w", err)
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

// UpsertQuarantine adds or updates a quarantine entry.
func (d *DB) UpsertQuarantine(e QuarantineEntry) error {
	_, err := d.sql.Exec(`
		INSERT INTO quarantine (scan_target, tool_name, verdict, reasoning, key_finding, blocked_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(scan_target) DO UPDATE SET
			tool_name = excluded.tool_name,
			verdict = excluded.verdict,
			reasoning = excluded.reasoning,
			key_finding = excluded.key_finding,
			blocked_at = excluded.blocked_at`,
		e.ScanTarget, e.ToolName, e.Verdict, e.Reasoning, e.KeyFinding, e.BlockedAt)
	if err != nil {
		return fmt.Errorf("upserting quarantine: %w", err)
	}
	return nil
}

// DeleteQuarantine removes a quarantine entry.
func (d *DB) DeleteQuarantine(scanTarget string) error {
	_, err := d.sql.Exec(`DELETE FROM quarantine WHERE scan_target = ?`, scanTarget)
	if err != nil {
		return fmt.Errorf("deleting quarantine: %w", err)
	}
	return nil
}

// ── Approvals ─────────────────────────────────────────────────────────────────

type Approval struct {
	ID           string    `json:"id"`
	UserName     string    `json:"user_name"`
	UserDisplay  string    `json:"user_display"`
	AgeGroup     string    `json:"age_group"`
	Category     string    `json:"category"`
	QueryText    string    `json:"query_text"`
	Status       string    `json:"status"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
	ExpiresAt    time.Time `json:"expires_at"`
	DecidedBy    string    `json:"decided_by"`
	DecisionNote string    `json:"decision_note"`
}

// UpsertApproval inserts a new approval request or returns the existing one.
// Returns (isNew, error).
func (d *DB) UpsertApproval(ctx context.Context, a *Approval) (bool, error) {
	var count int
	err := d.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM approvals WHERE id = ?`, a.ID).Scan(&count)
	if err != nil {
		return false, err
	}
	if count > 0 {
		return false, nil // already exists
	}

	_, err = d.sql.ExecContext(ctx, `
		INSERT INTO approvals (id, user_name, user_display, age_group, category, query_text, status, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, 'pending', ?)`,
		a.ID, a.UserName, a.UserDisplay, a.AgeGroup, a.Category, a.QueryText,
		time.Now().UTC().Add(time.Duration(24)*time.Hour))
	return err == nil, err
}

// RequeueApproval resets a previously-approved row to a fresh pending state
// with a new 24h window, clearing the prior decision. It is used when a
// granted suspicious-site approval has expired and the host is requested
// again, so the row re-appears in PendingApprovals() and the parent is
// prompted to re-decide instead of the host staying silently blocked.
// The expiry guard is self-contained in the WHERE clause: only 'approved'
// rows whose expires_at is already in the past are requeued, so a still-valid
// grant can never be silently reset to pending — a non-expired approved row
// is left untouched and reports (false, nil). An explicit denial is likewise
// left as-is so the parent is not re-nagged.
func (d *DB) RequeueApproval(ctx context.Context, id string) (bool, error) {
	now := time.Now().UTC()
	// The guarded old expiry is before now, while the new expiry is after it;
	// the new pending decision therefore has a distinct generation.
	res, err := d.sql.ExecContext(ctx, `
		UPDATE approvals SET status = 'pending', decided_by = '', decision_note = '',
			expires_at = ?, notification_sent = 0, updated_at = CURRENT_TIMESTAMP
		WHERE id = ? AND status = 'approved' AND expires_at < ?`,
		now.Add(24*time.Hour), id, now)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// ApprovalNotificationPhase identifies the stage that failed without exposing
// notification payloads or transport errors in logs.
type ApprovalNotificationPhase uint8

const (
	ApprovalNotificationRead ApprovalNotificationPhase = iota + 1
	ApprovalNotificationSend
	ApprovalNotificationRecord
)

// ApprovalNotificationError records a safe failure phase and retains the cause
// for errors.Is and errors.As without formatting it into the error message.
type ApprovalNotificationError struct {
	Phase ApprovalNotificationPhase
	cause error
}

func (e *ApprovalNotificationError) Error() string { return "approval notification failed" }
func (e *ApprovalNotificationError) Unwrap() error { return e.cause }

// approvalNotificationState reads the pending generation without holding the
// in-flight claim mutex across a potentially blocked database query.
func (d *DB) approvalNotificationState(ctx context.Context, id string) (string, bool, error) {
	var expiry string
	var sent int
	err := d.sql.QueryRowContext(ctx, `SELECT CAST(expires_at AS TEXT), notification_sent FROM approvals WHERE id = ? AND status = 'pending'`, id).Scan(&expiry, &sent)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, &ApprovalNotificationError{Phase: ApprovalNotificationRead, cause: err}
	}
	return expiry, sent == 0, nil
}

// NotifyApprovalOnce claims one pending approval generation, delivers without
// holding a lock, and persists successful delivery. Failed sends can be retried.
// A crash between delivery and recording it, or a partially successful send,
// can still cause a later retry. Marker writes are bounded by the server lifetime;
// when no lifetime is supplied, the caller context is used instead.
func (d *DB) NotifyApprovalOnce(ctx, lifetime context.Context, id string, notify func() error) error {
	expiry, pending, err := d.approvalNotificationState(ctx, id)
	if err != nil || !pending {
		return err
	}
	key := approvalNotificationKey{id: id, expiry: expiry}
	d.approvalNotifyMu.Lock()
	if _, ok := d.approvalNotifying[key]; ok {
		d.approvalNotifyMu.Unlock()
		return nil
	}
	if d.approvalNotifying == nil {
		d.approvalNotifying = make(map[approvalNotificationKey]struct{})
	}
	d.approvalNotifying[key] = struct{}{}
	d.approvalNotifyMu.Unlock()
	defer func() {
		d.approvalNotifyMu.Lock()
		delete(d.approvalNotifying, key)
		d.approvalNotifyMu.Unlock()
	}()

	// An earlier claimant may have completed after our first read but before
	// we acquired the claim. Recheck the same generation before sending.
	current, pending, err := d.approvalNotificationState(ctx, id)
	if err != nil || !pending || current != expiry {
		return err
	}
	if err := notify(); err != nil {
		return &ApprovalNotificationError{Phase: ApprovalNotificationSend, cause: err}
	}
	if lifetime == nil {
		lifetime = ctx
	}
	commitCtx, cancel := context.WithTimeout(lifetime, 5*time.Second)
	defer cancel()
	// Zero rows is expected if a parent decided or the approval was renewed
	// during delivery; the old send must never mark a newer decision notified.
	_, err = d.sql.ExecContext(commitCtx, `UPDATE approvals SET notification_sent = 1 WHERE id = ? AND status = 'pending' AND CAST(expires_at AS TEXT) = ?`, id, expiry)
	if err != nil {
		return &ApprovalNotificationError{Phase: ApprovalNotificationRecord, cause: err}
	}
	return nil
}

func (d *DB) GetApproval(ctx context.Context, id string) (*Approval, error) {
	a := &Approval{}
	err := d.sql.QueryRowContext(ctx, `
		SELECT id, user_name, user_display, age_group, category, query_text,
		       status, created_at, updated_at, expires_at,
		       COALESCE(decided_by,''), COALESCE(decision_note,'')
		FROM approvals WHERE id = ?`, id).Scan(
		&a.ID, &a.UserName, &a.UserDisplay, &a.AgeGroup, &a.Category, &a.QueryText,
		&a.Status, &a.CreatedAt, &a.UpdatedAt, &a.ExpiresAt,
		&a.DecidedBy, &a.DecisionNote)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return a, err
}

func (d *DB) DecideApproval(id, status, decidedBy string) error {
	return d.decideApproval(context.Background(), id, status, decidedBy, nil)
}

func (d *DB) decideApproval(ctx context.Context, id, status, decidedBy string, note *string) error {
	// SQLite serializes this UPDATE with other writers. The table-wide sequence
	// orders surviving decisions across approvals even when timestamps tie.
	res, err := d.sql.ExecContext(ctx, `
		UPDATE approvals SET status=?, decided_by=?, updated_at=CURRENT_TIMESTAMP,
		decision_sequence=(SELECT COALESCE(MAX(decision_sequence), 0) + 1 FROM approvals),
		decision_note=COALESCE(?, decision_note)
		WHERE id=? AND status='pending'
		AND (SELECT COALESCE(MAX(decision_sequence), 0) FROM approvals) < 9223372036854775807`, status, decidedBy, note, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("approval %s: %w", id, ErrApprovalAlreadyDecided)
	}
	return nil
}

// DecideApprovalWithNote updates an approval's status and sets an optional
// decision note. The `AND status='pending'` guard prevents two parents from
// racing to overwrite a prior decision (or the same parent from accidentally
// flipping approve→deny). Returns ErrApprovalAlreadyDecided if no pending
// row matches.
func (d *DB) DecideApprovalWithNote(ctx context.Context, id, status, decidedBy, note string) error {
	return d.decideApproval(ctx, id, status, decidedBy, &note)
}

func (d *DB) PendingApprovals(ctx context.Context) ([]*Approval, error) {
	rows, err := d.sql.QueryContext(ctx, `
		SELECT id, user_name, user_display, age_group, category, query_text,
		       status, created_at, updated_at, expires_at,
		       COALESCE(decided_by,''), COALESCE(decision_note,'')
		FROM approvals WHERE status='pending' ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanApprovals(rows)
}

func (d *DB) RecentApprovals(limit int) ([]*Approval, error) {
	rows, err := d.sql.Query(`
		SELECT id, user_name, user_display, age_group, category, query_text,
		       status, created_at, updated_at, expires_at,
		       COALESCE(decided_by,''), COALESCE(decision_note,'')
		FROM approvals ORDER BY created_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanApprovals(rows)
}

// AllApprovalsForOPA returns approvals as map[id]→{status,...} for OPA input.
// The supported schema requires a non-null expiry; malformed values fail closed
// rather than returning an incomplete approval map.
func (d *DB) AllApprovalsForOPA() (map[string]any, error) {
	rows, err := d.sql.Query(`SELECT id, status, COALESCE(decided_by,''), decision_sequence, expires_at FROM approvals`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]any)
	for rows.Next() {
		var id, status, decidedBy string
		var seq int64
		var expires time.Time
		if err := rows.Scan(&id, &status, &decidedBy, &seq, &expires); err != nil {
			return nil, err
		}
		out[id] = map[string]any{"status": status, "decided_by": decidedBy, "decision_sequence": seq, "expires_at": expires}
	}
	return out, rows.Err()
}

func scanApprovals(rows *sql.Rows) ([]*Approval, error) {
	var out []*Approval
	for rows.Next() {
		a := &Approval{}
		err := rows.Scan(&a.ID, &a.UserName, &a.UserDisplay, &a.AgeGroup,
			&a.Category, &a.QueryText, &a.Status,
			&a.CreatedAt, &a.UpdatedAt, &a.ExpiresAt,
			&a.DecidedBy, &a.DecisionNote)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// AllApprovals returns all approval records in the database.
func (d *DB) AllApprovals() ([]*Approval, error) {
	rows, err := d.sql.Query(`SELECT id, user_name, user_display, age_group, category, query_text, status, created_at, updated_at, expires_at, COALESCE(decided_by,''), COALESCE(decision_note,'') FROM approvals`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanApprovals(rows)
}

// ── Conversations ─────────────────────────────────────────────────────────────

type Message struct {
	ID             int64
	ConversationID string
	Role           string
	Content        string
	Category       string
	PolicyAction   string
	Gateway        string
	Sender         string
	CreatedAt      time.Time
	// ToolSummary is the compact tool-execution receipt persisted with an
	// assistant row ("" when none). It is LLM-context evidence only: never
	// serialized to user-facing APIs (json:"-") and never sent to a gateway.
	ToolSummary string `json:"-"`
}

// channelKey is optional: the channel identity of the message (platform
// group/channel ID; empty for direct messages). Every message row records
// its own channel_key, so carry-over isolation is enforced per message by
// the query — not by conversation anchoring or by callers passing the right
// value: a conversation_id is per-user and can span DM and group messages
// within one idle window, and each message still matches only its own
// channel's lookups. The conversations row also anchors the channel of its
// first message for reference.
func (d *DB) SaveMessage(convID, userName, sender, role, content, category, policyAction, gateway string, channelKey ...string) error {
	return d.saveMessage(convID, userName, sender, role, content, category, policyAction, gateway, "", channelKey...)
}

// SaveMessageWithToolSummary persists a message like SaveMessage and records
// toolSummary — the compact tool-execution receipt for an assistant row
// ("[Tools executed this turn: name (status), ...]"; "" when no tools ran).
// The receipt is replayed into LLM context only: it is never serialized to
// user-facing APIs and never sent to a gateway.
func (d *DB) SaveMessageWithToolSummary(convID, userName, sender, role, content, category, policyAction, gateway, toolSummary string, channelKey ...string) error {
	return d.saveMessage(convID, userName, sender, role, content, category, policyAction, gateway, toolSummary, channelKey...)
}

func (d *DB) saveMessage(convID, userName, sender, role, content, category, policyAction, gateway, toolSummary string, channelKey ...string) error {
	chKey := ""
	if len(channelKey) > 0 {
		chKey = channelKey[0]
	}
	// Ensure conversation exists
	d.sql.Exec(`INSERT OR IGNORE INTO conversations (id, user_name, channel_key) VALUES (?, ?, ?)`, convID, userName, chKey) //nolint:errcheck

	_, err := d.sql.Exec(`
		INSERT INTO messages (conversation_id, role, content, category, policy_action, gateway, channel_key, sender, user_name, tool_summary)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		convID, role, content, category, policyAction, gateway, chKey, sender, userName, toolSummary)
	return err
}

// conversationAccessPredicate scopes user-facing queries to the conversations
// a user may see: ones they own (conversations.user_name — the row is created
// by whoever posts first, which also keeps legacy rows reachable) plus shared
// group threads they have participated in (they posted at least one message
// there, recorded in messages.user_name). Queries using it must bind userName
// twice, in that order.
const conversationAccessPredicate = `(c.user_name = ? OR EXISTS (
		SELECT 1 FROM messages pm WHERE pm.conversation_id = c.id AND pm.user_name = ?))`

func (d *DB) GetConversationHistory(convID string, limit int) ([]*Message, error) {
	return d.getConversationMessages(convID, nil, limit)
}

// ConversationSummary returns the stored compact summary for convID and the
// number of leading messages it already covers (summary_upto). Returns
// ("", 0, nil) when no summary exists yet — the caller's no-op path.
func (d *DB) ConversationSummary(convID string) (string, int, error) {
	var summary string
	var upto int
	err := d.sql.QueryRow(`SELECT summary, summary_upto FROM conversations WHERE id = ?`, convID).
		Scan(&summary, &upto)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", 0, nil
		}
		return "", 0, fmt.Errorf("querying conversation summary for %q: %w", convID, err)
	}
	return summary, upto, nil
}

// SetConversationSummary persists the compact running summary for convID and
// records how many leading messages it covers, so the next refresh only
// summarizes the messages that fell out of the window since then. A
// successful save also clears the failure backoff: the next failed refresh
// starts the exponential sequence over from the first step.
func (d *DB) SetConversationSummary(convID, summary string, upto int) error {
	_, err := d.sql.Exec(`UPDATE conversations SET summary = ?, summary_upto = ?, summary_failures = 0, summary_next_attempt = 0 WHERE id = ?`,
		summary, upto, convID)
	if err != nil {
		return fmt.Errorf("saving conversation summary for %q: %w", convID, err)
	}
	return nil
}

// summaryBackoffBase and summaryBackoffCap bound the exponential backoff
// applied after consecutive summarizer refresh failures: the Nth consecutive
// failure schedules the next attempt N*base later, capped at cap, so a
// persistently broken summarizer degrades to one bounded attempt per 30
// minutes instead of one per chat turn.
const (
	summaryBackoffBase = 2 * time.Minute
	summaryBackoffCap  = 30 * time.Minute
)

// SummaryRefreshSuppressed reports whether convID's summarizer is inside a
// failure backoff window (the last refresh failed and the next attempt is
// not yet due). An unknown conversation is never suppressed.
func (d *DB) SummaryRefreshSuppressed(convID string, now time.Time) (bool, error) {
	var next int64
	err := d.sql.QueryRow(`SELECT summary_next_attempt FROM conversations WHERE id = ?`, convID).
		Scan(&next)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("querying summary backoff for %q: %w", convID, err)
	}
	return now.Unix() < next, nil
}

// RecordSummaryFailure counts one consecutive failed summarizer refresh for
// convID and schedules the next attempt with exponential backoff. Coverage
// (summary_upto) is NOT advanced, so the bounded batch is retried once the
// window elapses.
func (d *DB) RecordSummaryFailure(convID string, now time.Time) error {
	var failures int
	err := d.sql.QueryRow(`SELECT summary_failures FROM conversations WHERE id = ?`, convID).Scan(&failures)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("reading summary failure count for %q: %w", convID, err)
	}
	failures++
	delay := time.Duration(failures) * summaryBackoffBase
	if delay > summaryBackoffCap {
		delay = summaryBackoffCap
	}
	if _, err := d.sql.Exec(`UPDATE conversations SET summary_failures = ?, summary_next_attempt = ? WHERE id = ?`,
		failures, now.Add(delay).Unix(), convID); err != nil {
		return fmt.Errorf("recording summary failure for %q: %w", convID, err)
	}
	return nil
}

// ConversationMessageCount returns the total number of messages recorded for
// convID (all roles, all policy actions).
func (d *DB) ConversationMessageCount(convID string) (int, error) {
	var n int
	err := d.sql.QueryRow(`SELECT COUNT(*) FROM messages WHERE conversation_id = ?`, convID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("counting messages for %q: %w", convID, err)
	}
	return n, nil
}

// ConversationMessagesRange returns up to limit messages of convID in
// chronological order, starting at the 0-based RAW message offset — the
// slice of history that has fallen out of the recent verbatim window and is
// due for summary ingestion. The offset indexes the raw chronological
// sequence (so summary_upto stays stable regardless of policy actions);
// messages under a non-allow policy_action (block / pending /
// request_approval / error) are filtered out of the result: a policy
// decision stays in force and must not re-enter the prompt as background
// context (same rule as the carry-over tail).
func (d *DB) ConversationMessagesRange(convID string, offset, limit int) ([]*Message, error) {
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 {
		return nil, nil
	}
	rows, err := d.sql.Query(`
		SELECT id, conversation_id, role, content, gateway, COALESCE(category,''), COALESCE(policy_action,''), created_at
		FROM messages
		WHERE conversation_id = ?
		ORDER BY created_at ASC, id ASC
		LIMIT ? OFFSET ?`, convID, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("querying message range for %q: %w", convID, err)
	}
	defer rows.Close()

	var msgs []*Message
	for rows.Next() {
		m := &Message{}
		if err := rows.Scan(&m.ID, &m.ConversationID, &m.Role, &m.Content,
			&m.Gateway, &m.Category, &m.PolicyAction, &m.CreatedAt); err != nil {
			return nil, fmt.Errorf("scanning message row for %q: %w", convID, err)
		}
		if m.PolicyAction != "" && m.PolicyAction != "allow" {
			continue
		}
		msgs = append(msgs, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating message range for %q: %w", convID, err)
	}
	return msgs, nil
}

// getConversationMessages returns up to limit messages of convID in
// chronological order. When since is non-nil, only messages created at or
// after that time are considered (the tail is still the MOST RECENT ones
// within the window).
func (d *DB) getConversationMessages(convID string, since *time.Time, limit int) ([]*Message, error) {
	return d.getFilteredConversationMessages(convID, since, limit, nil, false)
}

// getFilteredConversationMessages is getConversationMessages plus optional
// carry-over filters: when channelKey is non-nil, only messages whose
// channel_key equals it are returned (an empty channel_key matches DMs); when allowOnly is
// true, only messages with an allow-or-empty policy_action are returned, so
// blocked / pending / request_approval / error turns never re-enter a later
// conversation as background context.
func (d *DB) getFilteredConversationMessages(convID string, since *time.Time, limit int, channelKey *string, allowOnly bool) ([]*Message, error) {
	q := `
		SELECT id, conversation_id, role, content, gateway, COALESCE(category,''), COALESCE(policy_action,''), COALESCE(sender,''), COALESCE(tool_summary,''), created_at
		FROM messages WHERE conversation_id=?`
	args := []any{convID}
	if since != nil {
		q += ` AND created_at >= ?`
		// messages.created_at is populated by SQLite's CURRENT_TIMESTAMP
		// (UTC). Normalize to UTC before formatting so the comparison is
		// not shifted by the host or the caller's time zone.
		args = append(args, since.UTC().Format("2006-01-02 15:04:05"))
	}
	if channelKey != nil {
		q += ` AND channel_key = ?`
		args = append(args, *channelKey)
	}
	if allowOnly {
		q += ` AND COALESCE(policy_action,'') IN ('', 'allow')`
	}
	q += ` ORDER BY created_at DESC, id DESC LIMIT ?`
	args = append(args, limit)

	rows, err := d.sql.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var msgs []*Message
	for rows.Next() {
		m := &Message{}
		if err := rows.Scan(&m.ID, &m.ConversationID, &m.Role, &m.Content,
			&m.Gateway, &m.Category, &m.PolicyAction, &m.Sender, &m.ToolSummary, &m.CreatedAt); err != nil {
			return nil, err
		}
		msgs = append(msgs, m)
	}
	// Reverse to chronological order
	for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
		msgs[i], msgs[j] = msgs[j], msgs[i]
	}
	return msgs, rows.Err()
}

// PreviousConversationTail returns a bounded, chronological tail of the most
// recent ALLOWED messages from the user's immediately preceding conversation
// on the same gateway AND channel (same user_name + gateway + channel_key,
// different conversation_id), considering only messages created at or after
// since. channel_key is the platform group/channel ID (empty for DMs); it
// keeps carry-over within one channel so a private DM tail never seeds a
// group prompt. Isolation is enforced per MESSAGE by this query: every
// message row carries its own channel_key (SaveMessage), so neither the
// conversation anchor nor callers can defeat it. Messages recorded under a
// non-allow policy_action (block / pending / request_approval / error) are
// never carried over either — a policy decision stays in force across the
// rollover instead of being re-seeded as background context. It powers the
// conversation-rollover carry-over (issue #534): when the idle-gap rule
// starts a fresh conversation, a short follow-up like "you didn't open any
// of the links" still has the previous night's turns as read-only context.
//
// Conversation selection applies the SAME filters as the tail fetch (since
// bound + allow-only), so a most-recent conversation made entirely of
// gated or out-of-window turns can never mask an earlier conversation in
// the same channel that still holds usable context.
//
// Returns (nil, nil) when the user has no prior message in that channel or
// nothing within the window. Messages from other users, other gateways, or
// other channels are never returned — isolation is enforced by the query,
// not by callers.
func (d *DB) PreviousConversationTail(ctx context.Context, userName, gateway, channelKey, currentConvID string, since time.Time, limit int) ([]*Message, error) {
	var prevConvID string
	err := d.sql.QueryRowContext(ctx, `
		SELECT m.conversation_id FROM messages m
		JOIN conversations c ON c.id = m.conversation_id
		WHERE `+conversationAccessPredicate+` AND m.gateway = ? AND m.channel_key = ? AND m.conversation_id != ?
		  AND m.created_at >= ?
		  AND COALESCE(m.policy_action,'') IN ('', 'allow')
		ORDER BY m.created_at DESC, m.id DESC LIMIT 1`,
		userName, userName, gateway, channelKey, currentConvID, since.UTC().Format("2006-01-02 15:04:05")).Scan(&prevConvID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("querying previous conversation for %q: %w", userName, err)
	}
	return d.getFilteredConversationMessages(prevConvID, &since, limit, &channelKey, true)
}

// RecentMessagesByUser returns the most recent messages for a specific user across all conversations.
// Scope follows conversationAccessPredicate: the user's own conversations plus
// shared group threads they participated in. Rows recorded under a
// non-allow policy_action (block / pending / request_approval / error) are
// excluded, so a participant never retrieves another member's blocked turn
// through the dashboard view.
func (d *DB) RecentMessagesByUser(ctx context.Context, userName string, limit int) ([]*Message, error) {
	rows, err := d.sql.QueryContext(ctx, `
		SELECT m.id, m.conversation_id, m.role, m.content, m.gateway,
		       COALESCE(m.category,''), COALESCE(m.policy_action,''), m.created_at
		FROM messages m
		JOIN conversations c ON c.id = m.conversation_id
		WHERE `+conversationAccessPredicate+`
		  AND (m.user_name = ? OR COALESCE(m.policy_action,'') IN ('', 'allow'))
		ORDER BY m.created_at DESC LIMIT ?`, userName, userName, userName, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var msgs []*Message
	for rows.Next() {
		m := &Message{}
		if err := rows.Scan(&m.ID, &m.ConversationID, &m.Role, &m.Content,
			&m.Gateway, &m.Category, &m.PolicyAction, &m.CreatedAt); err != nil {
			return nil, err
		}
		msgs = append(msgs, m)
	}
	return msgs, rows.Err()
}

// OwnRecentMessages returns the most recent messages the user authored
// themselves (role = 'user'). Unlike RecentMessagesByUser it excludes other
// members' turns in shared group threads, so consolidation extraction cannot
// attribute a sibling's statement to the target user. Rows recorded under a
// non-allow policy_action are excluded, matching RecentMessagesByUser.
func (d *DB) OwnRecentMessages(ctx context.Context, userName string, limit int) ([]*Message, error) {
	rows, err := d.sql.QueryContext(ctx, `
		SELECT m.id, m.conversation_id, m.role, m.content, m.gateway,
		       COALESCE(m.category,''), COALESCE(m.policy_action,''), m.created_at
		FROM messages m
		WHERE m.user_name = ? AND m.role = 'user'
		  AND COALESCE(m.policy_action,'') IN ('', 'allow')
		ORDER BY m.created_at DESC LIMIT ?`, userName, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var msgs []*Message
	for rows.Next() {
		m := &Message{}
		if err := rows.Scan(&m.ID, &m.ConversationID, &m.Role, &m.Content,
			&m.Gateway, &m.Category, &m.PolicyAction, &m.CreatedAt); err != nil {
			return nil, err
		}
		msgs = append(msgs, m)
	}
	return msgs, rows.Err()
}

// ConversationIdleTimeout is the maximum gap between a user's last message
// and their current message that still counts as the same conversation.
// If the gap exceeds this threshold, a fresh conversation ID is generated.
// This replaces the old day-bucket approach that silently reset every
// conversation at midnight.
const ConversationIdleTimeout = 6 * time.Hour

// ConversationID computes a stable, deterministic conversation ID for a user.
//
// If the user has a previous message (hasLast is true), the gap between now
// and that message is under ConversationIdleTimeout, and lastConvID is the
// stored ID of that previous conversation, the stored lastConvID is reused
// verbatim. This keeps the ID stable for the life of a conversation: every
// message within the idle window lands in the same conversation.
//
// Otherwise (cold start, idle gap exceeded, or no stored ID yet) a fresh ID
// is derived from the current time.
//
// lastConvID MUST be the conversation ID of the most recent user message
// (obtainable via LastMessage). Deriving the seed from the last message's
// timestamp instead — as a previous version did — moves the seed forward on
// every message and produces a fresh ID per message, losing history.
//
// Callers should compute the ID once per message and reuse it for all
// SaveMessage calls within that processing turn.
func ConversationID(userName string, lastMsg time.Time, hasLast bool, lastConvID string, now time.Time) string {
	if hasLast && !lastMsg.IsZero() && now.Sub(lastMsg) < ConversationIdleTimeout && lastConvID != "" {
		return lastConvID
	}
	h := sha256.Sum256([]byte(userName + ":" + now.UTC().Format(time.RFC3339)))
	return hex.EncodeToString(h[:8])
}

// LastMessage returns the stored conversation ID and created_at of the
// user's most recent user-role message in their DM channel on the given
// gateway. hasLast is false on cold start (no prior messages).
//
// Scoping by gateway AND empty channel_key keeps each gateway's DM thread
// separate and never merges group messages into a DM conversation (the
// cross-gateway mixing fix from issue #560): before this, the unscoped
// query could anchor a Telegram DM turn to a conversation that had last
// been touched by a Discord group message.
//
// Only user-initiated messages (role='user') are considered — assistant
// responses must not reset the idle timer, otherwise the gap would be
// measured from the bot's last reply rather than the user's last input.
// The returned convID is what ConversationID reuses verbatim when the gap
// is within ConversationIdleTimeout — this is what makes the ID stable for
// the life of a conversation.
func (d *DB) LastMessage(ctx context.Context, userName, gateway string) (convID string, ts time.Time, hasLast bool, err error) {
	err = d.sql.QueryRowContext(ctx, `
		SELECT m.conversation_id, m.created_at FROM messages m
		JOIN conversations c ON m.conversation_id = c.id
		WHERE c.user_name = ? AND (m.gateway = ? OR m.gateway = 'unknown') AND m.channel_key = '' AND m.role = 'user'
		ORDER BY m.created_at DESC LIMIT 1`, userName, gateway).Scan(&convID, &ts)
	if err == nil {
		return convID, ts, true, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", time.Time{}, false, nil
	}
	return "", time.Time{}, false, fmt.Errorf("querying last message for user %q: %w", userName, err)
}

// LastMessageInChannel returns the conversation ID and timestamp of the
// most recent user-role message in a shared channel (platform group ID),
// regardless of which family member sent it. Group conversations are
// shared across users, so the anchor lookup must NOT filter by user —
// otherwise every member would fork their own conversation for the same
// group and lose the shared context (issue #560).
func (d *DB) LastMessageInChannel(ctx context.Context, gateway, channelKey string) (convID string, ts time.Time, hasLast bool, err error) {
	err = d.sql.QueryRowContext(ctx, `
		SELECT m.conversation_id, m.created_at FROM messages m
		WHERE (m.gateway = ? OR m.gateway = 'unknown') AND m.channel_key = ? AND m.role = 'user'
		ORDER BY m.created_at DESC LIMIT 1`, gateway, channelKey).Scan(&convID, &ts)
	if err == nil {
		return convID, ts, true, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", time.Time{}, false, nil
	}
	return "", time.Time{}, false, fmt.Errorf("querying last message for channel %s/%s: %w", gateway, channelKey, err)
}

// MostRecentGatewayForUser returns the gateway name of the most recent message
// for the given user across all of their conversations, or an empty string when
// the user has no messages. Used to route replies back to the right platform.
func (d *DB) MostRecentGatewayForUser(userName string) (string, error) {
	var gateway sql.NullString
	err := d.sql.QueryRow(`
		SELECT m.gateway
		FROM messages m
		JOIN conversations c ON c.id = m.conversation_id
		WHERE c.user_name = ?
		ORDER BY m.created_at DESC
		LIMIT 1`, userName).Scan(&gateway)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("query most recent gateway for %q: %w", userName, err)
	}
	return gateway.String, nil
}

// MostRecentGatewayAndExternalIDForUser resolves a reachable destination for
// outbound delivery to the given user. gateway_accounts is the authoritative
// record of how to reach a family member, so the result is resolved from that
// table; inbound message activity is used only to PREFER one gateway when the
// user is linked on several (ordered by most-recent message, NULLs last, with
// gateway name as a stable tiebreaker). A linked-but-silent user (linked but
// never messaged) therefore always resolves to a usable destination. Returns
// empty strings when the user has no linked gateway account. Used to route
// outbound notifications (reminders, cross-chat messages) to the right platform.
func (d *DB) MostRecentGatewayAndExternalIDForUser(ctx context.Context, userName string) (string, string, error) {
	var gw, extID sql.NullString
	err := d.sql.QueryRowContext(ctx, `
		SELECT ga.gateway, ga.external_id
		FROM gateway_accounts ga
		LEFT JOIN (
			SELECT m.gateway AS gateway, MAX(m.created_at) AS last_msg
			FROM messages m
			JOIN conversations c ON c.id = m.conversation_id
			WHERE c.user_name = ?
			GROUP BY m.gateway
		) recent ON recent.gateway = ga.gateway
		WHERE ga.user_name = ?
		ORDER BY (recent.last_msg IS NULL), recent.last_msg DESC, ga.gateway ASC
		LIMIT 1`, userName, userName).Scan(&gw, &extID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", nil
		}
		return "", "", fmt.Errorf("query most recent gateway and external_id for %q: %w", userName, err)
	}
	return gw.String, extID.String, nil
}

// ── Skills ────────────────────────────────────────────────────────────────────

type Skill struct {
	ID              string
	Name            string
	Description     string
	SourceURL       string
	Version         string
	Enabled         bool
	SecCheckScore   int
	SecCheckVerdict string
	InstalledAt     time.Time
}

func (d *DB) UpsertSkill(s *Skill) error {
	_, err := d.sql.Exec(`
		INSERT INTO skills (id, name, description, source_url, version, enabled, seccheck_score, seccheck_verdict)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name=excluded.name, description=excluded.description,
			version=excluded.version, seccheck_score=excluded.seccheck_score,
			seccheck_verdict=excluded.seccheck_verdict, updated_at=CURRENT_TIMESTAMP`,
		s.ID, s.Name, s.Description, s.SourceURL, s.Version,
		s.Enabled, s.SecCheckScore, s.SecCheckVerdict)
	return err
}

func (d *DB) ListSkills() ([]*Skill, error) {
	rows, err := d.sql.Query(`
		SELECT id, name, COALESCE(description,''), COALESCE(source_url,''),
		       COALESCE(version,''), enabled, COALESCE(seccheck_score,0),
		       COALESCE(seccheck_verdict,''), installed_at
		FROM skills ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Skill
	for rows.Next() {
		s := &Skill{}
		var enabled int
		if err := rows.Scan(&s.ID, &s.Name, &s.Description, &s.SourceURL,
			&s.Version, &enabled, &s.SecCheckScore, &s.SecCheckVerdict, &s.InstalledAt); err != nil {
			return nil, err
		}
		s.Enabled = enabled == 1
		out = append(out, s)
	}
	return out, rows.Err()
}

// ── Gateway Accounts ──────────────────────────────────────────────────────────

func (d *DB) LinkGatewayAccount(userName, gateway, externalID string) error {
	_, err := d.sql.Exec(`
		INSERT INTO gateway_accounts (user_name, gateway, external_id)
		VALUES (?, ?, ?)
		ON CONFLICT(gateway, external_id) DO UPDATE SET user_name=excluded.user_name`,
		userName, gateway, externalID)
	if err != nil {
		return fmt.Errorf("linking gateway account: %w", err)
	}
	return nil
}

func (d *DB) ResolveGatewayAccount(ctx context.Context, gateway, externalID string) (string, error) {
	var userName string
	err := d.sql.QueryRowContext(ctx,
		`SELECT user_name FROM gateway_accounts WHERE gateway=? AND external_id=?`,
		gateway, externalID).Scan(&userName)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("resolving gateway account: %w", err)
	}
	return userName, nil
}

func (d *DB) IsGatewayAccountRegistered(gateway, externalID string) bool {
	var count int
	d.sql.QueryRow(`SELECT COUNT(*) FROM gateway_accounts WHERE gateway=? AND external_id=?`,
		gateway, externalID).Scan(&count) //nolint:errcheck
	return count > 0
}

// GatewayAccount represents a linked gateway account row.
type GatewayAccount struct {
	ID         int64     `json:"id"`
	UserName   string    `json:"user_name"`
	Gateway    string    `json:"gateway"`
	ExternalID string    `json:"external_id"`
	CreatedAt  time.Time `json:"created_at"`
	// LastMsgAt is the most recent time the user sent a message on this
	// gateway, or nil if they have never messaged there. Populated only by
	// GatewayAccountsByUserWithLastMsg; nil everywhere else. This is the
	// messages-table signal that decides whether a linked Telegram account can
	// actually be *initiated* for proactive delivery.
	LastMsgAt *time.Time `json:"last_msg_at,omitempty"`
}

// ListGatewayAccountsByUser returns all gateway accounts linked to a given user name.
func (d *DB) ListGatewayAccountsByUser(ctx context.Context, userName string) ([]GatewayAccount, error) {
	rows, err := d.sql.QueryContext(ctx,
		`SELECT id, user_name, gateway, external_id, created_at FROM gateway_accounts WHERE user_name = ?`,
		userName)
	if err != nil {
		return nil, fmt.Errorf("list gateway accounts by user: %w", err)
	}
	defer rows.Close()
	var out []GatewayAccount
	for rows.Next() {
		var g GatewayAccount
		if err := rows.Scan(&g.ID, &g.UserName, &g.Gateway, &g.ExternalID, &g.CreatedAt); err != nil {
			return nil, fmt.Errorf("list gateway accounts by user: %w", err)
		}
		out = append(out, g)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list gateway accounts by user: %w", err)
	}
	return out, nil
}

// GatewayAccountsByUserWithLastMsg returns every gateway account linked to
// userName, annotated with the user's most recent message timestamp on that
// gateway (nil if the user has never messaged there). Each account is one row.
//
// This is the messages-table lookup that PR 332 moved away from for
// *destination* resolution (which is now driven solely by gateway_accounts):
// it is repurposed here, narrowly, to decide whether a linked gateway can be
// *initiated* for proactive delivery. A bot cannot start a Telegram
// conversation until the user has sent the bot at least one message; that
// "has messaged" signal is exactly what LastMsgAt != nil encodes. Discord, by
// contrast, is initiable regardless of prior messages.
func (d *DB) GatewayAccountsByUserWithLastMsg(ctx context.Context, userName string) ([]GatewayAccount, error) {
	rows, err := d.sql.QueryContext(ctx, `
		SELECT ga.id, ga.user_name, ga.gateway, ga.external_id, ga.created_at,
		       (SELECT m.created_at
		        FROM messages m
		        JOIN conversations c ON c.id = m.conversation_id
		        WHERE c.user_name = ? AND m.gateway = ga.gateway
		        ORDER BY m.created_at DESC
		        LIMIT 1)
		FROM gateway_accounts ga
		WHERE ga.user_name = ?`,
		userName, userName)
	if err != nil {
		return nil, fmt.Errorf("gateway accounts with last message for %q: %w", userName, err)
	}
	defer rows.Close()
	var out []GatewayAccount
	for rows.Next() {
		var g GatewayAccount
		var lastMsg sql.NullTime
		if err := rows.Scan(&g.ID, &g.UserName, &g.Gateway, &g.ExternalID, &g.CreatedAt, &lastMsg); err != nil {
			return nil, fmt.Errorf("scan gateway account with last message: %w", err)
		}
		if lastMsg.Valid {
			g.LastMsgAt = &lastMsg.Time
		}
		out = append(out, g)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("gateway accounts with last message for %q: %w", userName, err)
	}
	return out, nil
}

// HasGatewayAccount reports whether userName has any account linked
// for the given gateway. Used during gateway self-registration to
// filter the family-config user list to those still needing a link.
func (d *DB) HasGatewayAccount(userName, gateway string) bool {
	var count int
	err := d.sql.QueryRow(
		`SELECT COUNT(*) FROM gateway_accounts WHERE user_name=? AND gateway=?`,
		userName, gateway).Scan(&count)
	if err != nil {
		return false
	}
	return count > 0
}

// ── Unknown Accounts ──────────────────────────────────────────────────────────

type UnknownAccount struct {
	ID          int64     `json:"id"`
	Gateway     string    `json:"gateway"`
	ExternalID  string    `json:"external_id"`
	DisplayName string    `json:"display_name"`
	FirstSeen   time.Time `json:"first_seen"`
	LastSeen    time.Time `json:"last_seen"`
	Attempts    int       `json:"attempts"`
}

func (d *DB) RecordUnknownAccount(ctx context.Context, gateway, externalID, displayName string) error {
	gw := strings.ToLower(gateway)
	_, err := d.sql.ExecContext(ctx, `
		INSERT INTO unknown_accounts (gateway, external_id, display_name)
		VALUES (?, ?, ?)
		ON CONFLICT(gateway, external_id) DO UPDATE SET
			last_seen = CURRENT_TIMESTAMP,
			attempts  = attempts + 1,
			display_name = CASE WHEN unknown_accounts.display_name = ''
			                    THEN excluded.display_name
			                    ELSE unknown_accounts.display_name END`,
		gw, externalID, displayName)
	if err != nil {
		return fmt.Errorf("recording unknown account: %w", err)
	}
	return nil
}

func (d *DB) ListUnknownAccounts(ctx context.Context) ([]UnknownAccount, error) {
	rows, err := d.sql.QueryContext(ctx, `
		SELECT id, gateway, external_id, display_name, first_seen, last_seen, attempts
		FROM unknown_accounts ORDER BY last_seen DESC`)
	if err != nil {
		return nil, fmt.Errorf("listing unknown accounts: %w", err)
	}
	defer rows.Close()
	var out []UnknownAccount
	for rows.Next() {
		var u UnknownAccount
		if err := rows.Scan(&u.ID, &u.Gateway, &u.ExternalID, &u.DisplayName,
			&u.FirstSeen, &u.LastSeen, &u.Attempts); err != nil {
			return nil, fmt.Errorf("scanning unknown account: %w", err)
		}
		out = append(out, u)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating unknown accounts: %w", err)
	}
	return out, nil
}

func (d *DB) DeleteUnknownAccount(ctx context.Context, gateway, externalID string) error {
	_, err := d.sql.ExecContext(ctx,
		`DELETE FROM unknown_accounts WHERE gateway=? AND external_id=?`,
		strings.ToLower(gateway), externalID)
	if err != nil {
		return fmt.Errorf("deleting unknown account: %w", err)
	}
	return nil
}

// LinkAndClearUnknownAccount links a gateway account to a user AND deletes
// the matching unknown_accounts row in a single transaction. Either both
// changes commit or neither does — preventing the operator UI from showing
// a stale "unknown" entry for an already-linked account.
func (d *DB) LinkAndClearUnknownAccount(ctx context.Context, userName, gateway, externalID string) error {
	gw := strings.ToLower(gateway)
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin link+clear tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO gateway_accounts (user_name, gateway, external_id)
		VALUES (?, ?, ?)
		ON CONFLICT(gateway, external_id) DO UPDATE SET user_name=excluded.user_name`,
		userName, gw, externalID); err != nil {
		return fmt.Errorf("linking gateway account: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`DELETE FROM unknown_accounts WHERE gateway=? AND external_id=?`,
		gw, externalID); err != nil {
		return fmt.Errorf("clearing unknown account: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit link+clear tx: %w", err)
	}
	return nil
}

func (d *DB) UnlinkGatewayAccount(gateway, externalID string) error {
	_, err := d.sql.Exec(`DELETE FROM gateway_accounts WHERE gateway=? AND external_id=?`,
		gateway, externalID)
	if err != nil {
		return fmt.Errorf("unlinking gateway account: %w", err)
	}
	return nil
}

// ── Token Replay Protection ───────────────────────────────────────────────────

// MarkTokenUsed records a token hash as used. Returns false if already used.
func (d *DB) MarkTokenUsed(tokenHash string) (bool, error) {
	_, err := d.sql.Exec(`INSERT OR IGNORE INTO used_tokens (token_hash) VALUES (?)`, tokenHash)
	if err != nil {
		return false, fmt.Errorf("marking token used: %w", err)
	}
	// Check if it was actually inserted (not already there)
	var count int
	d.sql.QueryRow(`SELECT COUNT(*) FROM used_tokens WHERE token_hash = ?`, tokenHash).Scan(&count)
	return count == 1, nil
}

// IsTokenUsed checks if a token hash has been used before.
func (d *DB) IsTokenUsed(tokenHash string) bool {
	var count int
	d.sql.QueryRow(`SELECT COUNT(*) FROM used_tokens WHERE token_hash = ?`, tokenHash).Scan(&count)
	return count > 0
}

// CleanupOldTokens removes used token records older than the given duration.
func (d *DB) CleanupOldTokens(olderThan time.Duration) error {
	cutoff := time.Now().Add(-olderThan)
	_, err := d.sql.Exec(`DELETE FROM used_tokens WHERE used_at < ?`, cutoff)
	return err
}

// ── Installed Skills ──────────────────────────────────────────────────────────

type InstalledSkill struct {
	ID              int64
	Name            string
	RepoURL         string
	InstalledAt     time.Time
	InstalledBy     string
	Version         string
	VersionSHA      string
	ToolDefHash     string
	HBVerdict       string
	UpdatePolicy    string // ask | auto | pin | disabled
	LastChecked     time.Time
	UpdateAvailable string
	PreviousVersion string
	PreviousSHA     string
	Disabled        bool
	ForcedInstall   bool
}

func (d *DB) UpsertInstalledSkill(s *InstalledSkill) error {
	_, err := d.sql.Exec(`
		INSERT INTO installed_skills (name, repo_url, installed_by, version, version_sha, tool_def_hash, hb_verdict, update_policy, forced_install)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET
			repo_url=excluded.repo_url, version=excluded.version, version_sha=excluded.version_sha,
			tool_def_hash=excluded.tool_def_hash, hb_verdict=excluded.hb_verdict,
			previous_version=installed_skills.version, previous_sha=installed_skills.version_sha`,
		s.Name, s.RepoURL, s.InstalledBy, s.Version, s.VersionSHA, s.ToolDefHash, s.HBVerdict, s.UpdatePolicy, s.ForcedInstall)
	return err
}

func (d *DB) GetInstalledSkill(name string) (*InstalledSkill, error) {
	s := &InstalledSkill{}
	err := d.sql.QueryRow(`
		SELECT id, name, repo_url, installed_at, COALESCE(installed_by,''), version, version_sha,
		       COALESCE(tool_def_hash,''), COALESCE(hb_verdict,''), update_policy,
		       COALESCE(previous_version,''), COALESCE(previous_sha,''), disabled, forced_install
		FROM installed_skills WHERE name = ?`, name).Scan(
		&s.ID, &s.Name, &s.RepoURL, &s.InstalledAt, &s.InstalledBy, &s.Version, &s.VersionSHA,
		&s.ToolDefHash, &s.HBVerdict, &s.UpdatePolicy,
		&s.PreviousVersion, &s.PreviousSHA, &s.Disabled, &s.ForcedInstall)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return s, err
}

func (d *DB) ListInstalledSkills() ([]*InstalledSkill, error) {
	rows, err := d.sql.Query(`
		SELECT id, name, repo_url, installed_at, COALESCE(installed_by,''), version, version_sha,
		       COALESCE(tool_def_hash,''), COALESCE(hb_verdict,''), update_policy,
		       COALESCE(previous_version,''), COALESCE(previous_sha,''), disabled, forced_install
		FROM installed_skills ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*InstalledSkill
	for rows.Next() {
		s := &InstalledSkill{}
		if err := rows.Scan(&s.ID, &s.Name, &s.RepoURL, &s.InstalledAt, &s.InstalledBy,
			&s.Version, &s.VersionSHA, &s.ToolDefHash, &s.HBVerdict, &s.UpdatePolicy,
			&s.PreviousVersion, &s.PreviousSHA, &s.Disabled, &s.ForcedInstall); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (d *DB) SetSkillUpdatePolicy(name, policy string) error {
	_, err := d.sql.Exec(`UPDATE installed_skills SET update_policy = ? WHERE name = ?`, policy, name)
	return err
}

func (d *DB) DisableInstalledSkill(name string) error {
	_, err := d.sql.Exec(`UPDATE installed_skills SET disabled = TRUE WHERE name = ?`, name)
	return err
}

func (d *DB) LogUpdateCheck(skillName, currentVersion, foundVersion, verdict, notes string, toolDefChanged bool) error {
	_, err := d.sql.Exec(`
		INSERT INTO skill_update_checks (skill_name, current_version, found_version, verdict, tool_def_changed, notes)
		VALUES (?, ?, ?, ?, ?, ?)`,
		skillName, currentVersion, foundVersion, verdict, toolDefChanged, notes)
	return err
}

// ── SecCheck Reports ──────────────────────────────────────────────────────────

func (d *DB) SaveSecCheckReport(skillID, repoURL, commitSHA string, score int, verdict, summary, reportJSON string) error {
	_, err := d.sql.Exec(`
		INSERT INTO seccheck_reports (skill_id, repo_url, commit_sha, score, verdict, summary, report_json)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		skillID, repoURL, commitSHA, score, verdict, summary, reportJSON)
	return err
}

// HasFreshSecCheckReport reports whether a seccheck report exists for the skill
// (matched on repo_url, which is the scan target) that is newer than stale.
// A non-positive stale means "always rescan". Used by the boot-load path to
// avoid re-scanning skills every startup.
func (d *DB) HasFreshSecCheckReport(repoURL string, stale time.Duration) (bool, error) {
	if stale <= 0 {
		return false, nil
	}
	cutoff := time.Now().Add(-stale).UTC().Format("2006-01-02 15:04:05")
	var exists bool
	err := d.sql.QueryRow(`
		SELECT EXISTS(SELECT 1 FROM seccheck_reports
			WHERE repo_url = ? AND created_at > ? LIMIT 1)`,
		repoURL, cutoff).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("checking fresh seccheck report: %w", err)
	}
	return exists, nil
}

// LastSecCheckReport returns the created_at time of the most recent seccheck
// report for the given scan target (repo_url), plus whether any row exists.
// Used by the runtime async-scan stage to implement the stale-scan gate.
func (d *DB) LastSecCheckReport(repoURL string) (time.Time, bool, error) {
	var ts time.Time
	err := d.sql.QueryRow(`
		SELECT created_at FROM seccheck_reports
		WHERE repo_url = ? ORDER BY created_at DESC LIMIT 1`,
		repoURL).Scan(&ts)
	if err == sql.ErrNoRows {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("querying last seccheck report: %w", err)
	}
	return ts, true, nil
}

// ── Audit Log ─────────────────────────────────────────────────────────────────

// AuditLog is one row from the audit_log table.
type AuditLog struct {
	ID        int64
	ActorName string
	Gateway   string
	ToolName  string
	Args      string // JSON-encoded payload, as stored
	Ts        time.Time
}

// LogAudit records an admin tool invocation to the audit_log table.
func (d *DB) LogAudit(ctx context.Context, actorName, gateway, toolName string, args []byte) error {
	_, err := d.sql.ExecContext(ctx,
		`INSERT INTO audit_log (actor_name, gateway, tool_name, args) VALUES (?, ?, ?, ?)`,
		actorName, gateway, toolName, string(args))
	if err != nil {
		return fmt.Errorf("log audit: %w", err)
	}
	return nil
}

// ListAuditLogs returns the most recent audit_log rows, newest first. A
// non-positive limit is clamped to 100.
func (d *DB) ListAuditLogs(ctx context.Context, limit int) ([]*AuditLog, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := d.sql.QueryContext(ctx,
		`SELECT id, actor_name, gateway, tool_name, args, ts
		 FROM audit_log ORDER BY ts DESC, id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("list audit logs: %w", err)
	}
	defer rows.Close()
	var out []*AuditLog
	for rows.Next() {
		a := &AuditLog{}
		if err := rows.Scan(&a.ID, &a.ActorName, &a.Gateway, &a.ToolName, &a.Args, &a.Ts); err != nil {
			return nil, fmt.Errorf("scan audit log: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ── Role Overrides ────────────────────────────────────────────────────────────

// GetRoleOverride returns the role override for a user, or ("", "", nil) if none exists.
func (d *DB) GetRoleOverride(ctx context.Context, userName string) (role, ageGroup string, err error) {
	err = d.sql.QueryRowContext(ctx,
		`SELECT role, age_group FROM user_role_overrides WHERE user_name = ?`, userName).
		Scan(&role, &ageGroup)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", fmt.Errorf("get role override: %w", err)
	}
	return role, ageGroup, nil
}

// GetEffectiveRoleAge returns the effective (overridden) role and age group for
// a user, applying the shared role/age schema that the policy engine expects:
// role ∈ {"parent","child"} plus a separate age_group cohort
// {"under_8","age_8_12","age_13_17",""}.
//
//   - Terra F12: a legacy cohort value persisted in the role column by the
//     pre-fix set_user_role tool is normalized to "child" (the DB migration
//     backfills such rows at startup; this keeps the read path safe even if a
//     legacy row is inserted after the migration ran).
//   - Terra F13: an override may DEMOTE a base parent to "child" but may never
//     PROMOTE a base non-parent into "parent". The cap is enforced here so
//     every consumer of the effective role (gateway input/tool/output policy,
//     web management gate, web chat) sees the same value.
//
// Empty override fields fall back to the config values; a parent carries no
// age cohort.
// Returns ("", "", nil) when no row exists for the user.
func (d *DB) GetEffectiveRoleAge(ctx context.Context, userName string, cfgRole, cfgAgeGroup string) (role, ageGroup string, err error) {
	role, ageGroup, err = d.GetRoleOverride(ctx, userName)
	if err != nil {
		return "", "", err
	}
	switch role {
	case "under_8", "age_8_12", "age_13_17":
		role = "child" // legacy cohort-valued role; normalize before applying
	}
	if role == "parent" && cfgRole != "parent" {
		role = "child" // no-promotion cap: overrides cannot grant parent
	}
	if role == "" {
		role = cfgRole
	}
	if ageGroup == "" {
		ageGroup = cfgAgeGroup
	}
	if role == "parent" {
		ageGroup = "" // parents carry no age cohort
	}
	return role, ageGroup, nil
}

// SetRoleOverride upserts a role override for a user.
func (d *DB) SetRoleOverride(ctx context.Context, userName, role, ageGroup, setBy string) error {
	_, err := d.sql.ExecContext(ctx,
		`INSERT OR REPLACE INTO user_role_overrides (user_name, role, age_group, set_by, set_at) VALUES (?, ?, ?, ?, CURRENT_TIMESTAMP)`,
		userName, role, ageGroup, setBy)
	if err != nil {
		return fmt.Errorf("set role override: %w", err)
	}
	return nil
}

// DeleteRoleOverride removes the role override for a user.
func (d *DB) DeleteRoleOverride(ctx context.Context, userName string) error {
	_, err := d.sql.ExecContext(ctx, `DELETE FROM user_role_overrides WHERE user_name = ?`, userName)
	if err != nil {
		return fmt.Errorf("delete role override: %w", err)
	}
	return nil
}

// ── Todos ────────────────────────────────────────────────────────────────────

// Todo represents a todo item for a user.
type Todo struct {
	ID        int64
	UserName  string
	Text      string
	Completed bool
	CreatedAt time.Time
	UpdatedAt time.Time
}

// AddTodo inserts a new todo item for the given user.
func (d *DB) AddTodo(ctx context.Context, userName, text string) (*Todo, error) {
	now := time.Now().Unix()
	res, err := d.sql.ExecContext(ctx,
		`INSERT INTO todos (user_name, text, completed, created_at, updated_at) VALUES (?, ?, 0, ?, ?)`,
		userName, text, now, now)
	if err != nil {
		return nil, fmt.Errorf("add todo: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, fmt.Errorf("add todo last insert id: %w", err)
	}
	return &Todo{
		ID:        id,
		UserName:  userName,
		Text:      text,
		Completed: false,
		CreatedAt: time.Unix(now, 0),
		UpdatedAt: time.Unix(now, 0),
	}, nil
}

// ListTodos returns all todos for the given user, optionally filtered by completion status.
func (d *DB) ListTodos(ctx context.Context, userName string, completed *bool) ([]*Todo, error) {
	q := `SELECT id, user_name, text, completed, created_at, updated_at FROM todos WHERE user_name = ?`
	args := []any{userName}
	if completed != nil {
		q += ` AND completed = ?`
		if *completed {
			args = append(args, 1)
		} else {
			args = append(args, 0)
		}
	}
	q += ` ORDER BY completed ASC, created_at DESC`

	rows, err := d.sql.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list todos: %w", err)
	}
	defer rows.Close()

	var out []*Todo
	for rows.Next() {
		t, err := scanTodo(rows)
		if err != nil {
			return nil, fmt.Errorf("scan todo: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// CompleteTodo marks a todo as completed.
func (d *DB) CompleteTodo(ctx context.Context, userName string, id int64) error {
	now := time.Now().Unix()
	res, err := d.sql.ExecContext(ctx,
		`UPDATE todos SET completed = 1, updated_at = ? WHERE id = ? AND user_name = ?`,
		now, id, userName)
	if err != nil {
		return fmt.Errorf("complete todo: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("todo not found or not owned by user")
	}
	return nil
}

// UncompleteTodo marks a todo as not completed (reopen).
func (d *DB) UncompleteTodo(ctx context.Context, userName string, id int64) error {
	now := time.Now().Unix()
	res, err := d.sql.ExecContext(ctx,
		`UPDATE todos SET completed = 0, updated_at = ? WHERE id = ? AND user_name = ?`,
		now, id, userName)
	if err != nil {
		return fmt.Errorf("uncomplete todo: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("todo not found or not owned by user")
	}
	return nil
}

// RemoveTodo deletes a todo item.
func (d *DB) RemoveTodo(ctx context.Context, userName string, id int64) error {
	res, err := d.sql.ExecContext(ctx,
		`DELETE FROM todos WHERE id = ? AND user_name = ?`, id, userName)
	if err != nil {
		return fmt.Errorf("remove todo: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("todo not found or not owned by user")
	}
	return nil
}

func scanTodo(rows *sql.Rows) (*Todo, error) {
	var t Todo
	var createdAt, updatedAt int64
	var completed int
	if err := rows.Scan(&t.ID, &t.UserName, &t.Text, &completed, &createdAt, &updatedAt); err != nil {
		return nil, err
	}
	t.Completed = completed == 1
	t.CreatedAt = time.Unix(createdAt, 0)
	t.UpdatedAt = time.Unix(updatedAt, 0)
	return &t, nil
}

// ── Reminders ──────────────────────────────────────────────────────────────────

// Truthful delivery lifecycle states for reminders.delivery_state.
// 'pending' is the only state the delivery queue reads; the terminal states
// distinguish "delivered to target" from "could not be delivered" (the
// latter must never be conflated with the former — that was the silent-loss
// / false-delivery bug), and 'undelivered_retry' is the bounded intermediate
// state while terminalization (recording the undelivered content) is retried.
const (
	// ReminderStatePending: not yet handled by the scheduler.
	ReminderStatePending = "pending"
	// ReminderStateDelivered: successfully sent to its target.
	ReminderStateDelivered = "delivered"
	// ReminderStateUndelivered: terminal — not delivered to its target;
	// the delivery-failure reason is in undelivered_reason. The content MAY
	// have a queryable row in undelivered_reminders; absence of such a row
	// together with this state is the operational signal that recording
	// failed (record_lost) — no dashboard record is claimed.
	ReminderStateUndelivered = "undelivered"
	// ReminderStateUndeliveredRetry: bounded retry state — terminalization
	// failed and is retried on later ticks / restarts up to the scheduler's
	// terminal budget (terminal_attempts).
	ReminderStateUndeliveredRetry = "undelivered_retry"
)

// Reminder represents a pending or delivered reminder.
type Reminder struct {
	ID               int64
	UserName         string
	Gateway          string
	ExternalID       string
	GroupID          string
	IsGroup          bool
	Message          string
	DueAt            time.Time
	Dispatched       bool
	DispatchedAt     *time.Time
	CreatedAt        time.Time
	SetterGateway    string
	SetterExternalID string
	// DeliveryAttempts counts failed proactive delivery attempts. The scheduler
	// gives up (marks the reminder dispatched) once it reaches
	// reminder.MaxDeliveryAttempts, preventing infinite retries against a
	// permanently-failing destination.
	DeliveryAttempts int
	// DeliveryState is the truthful lifecycle state (see ReminderState*).
	// Legacy rows predate it; migrations map old dispatched=1 rows to
	// 'delivered' and leave the rest 'pending'.
	DeliveryState string
	// TerminalAttempts bounds the retry of terminalization (recording the
	// undelivered content) after undelivered persistence failed.
	TerminalAttempts int
	// UndeliveredReason carries the delivery-failure reason (reminder.Reason*)
	// on the row itself once the reminder leaves the delivery queue.
	UndeliveredReason string
}

// CreateReminder inserts a new reminder.
func (d *DB) CreateReminder(ctx context.Context, r *Reminder) error {
	_, err := d.sql.ExecContext(ctx, `
		INSERT INTO reminders (user_name, gateway, external_id, group_id, is_group, message, due_at, dispatched, created_at, setter_gateway, setter_external_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, 0, CURRENT_TIMESTAMP, ?, ?)`,
		r.UserName, r.Gateway, r.ExternalID, r.GroupID, boolToInt(r.IsGroup), r.Message, r.DueAt.UTC().Format(time.RFC3339),
		r.SetterGateway, r.SetterExternalID)
	if err != nil {
		return fmt.Errorf("creating reminder: %w", err)
	}
	return nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// GetDueReminders returns all reminders that are due and still pending
// (delivery_state = 'pending' — the only state the delivery queue reads).
func (d *DB) GetDueReminders(ctx context.Context, now time.Time) ([]*Reminder, error) {
	rows, err := d.sql.QueryContext(ctx, `
		SELECT `+remindersSelectColumns+`
		FROM reminders
		WHERE delivery_state = ? AND due_at <= ?
		ORDER BY due_at ASC`, ReminderStatePending, now.UTC().Format(time.RFC3339))
	if err != nil {
		return nil, fmt.Errorf("querying due reminders: %w", err)
	}
	return scanReminders(rows)
}

// remindersSelectColumns is shared by every reminders query so the column
// list and the scanner can never drift apart.
const remindersSelectColumns = `id, user_name, gateway, external_id, group_id, is_group, message, due_at, dispatched, dispatched_at, created_at, setter_gateway, setter_external_id, delivery_attempts, delivery_state, terminal_attempts, undelivered_reason`

// scanReminders drains a reminders query result into []*Reminder.
func scanReminders(rows *sql.Rows) ([]*Reminder, error) {
	defer rows.Close()
	var out []*Reminder
	for rows.Next() {
		r := &Reminder{}
		var dueAtStr, dispatchedAtStr, createdAtStr string
		var dispatched, isGroup int
		if err := rows.Scan(&r.ID, &r.UserName, &r.Gateway, &r.ExternalID, &r.GroupID, &isGroup,
			&r.Message, &dueAtStr, &dispatched, &dispatchedAtStr, &createdAtStr,
			&r.SetterGateway, &r.SetterExternalID, &r.DeliveryAttempts,
			&r.DeliveryState, &r.TerminalAttempts, &r.UndeliveredReason); err != nil {
			return nil, fmt.Errorf("scanning reminder: %w", err)
		}
		r.DueAt, _ = time.Parse(time.RFC3339, dueAtStr)
		r.Dispatched = dispatched == 1
		r.IsGroup = isGroup == 1
		if dispatchedAtStr != "" {
			if t, err := time.Parse(time.RFC3339, dispatchedAtStr); err == nil {
				r.DispatchedAt = &t
			}
		}
		r.CreatedAt, _ = time.Parse(time.RFC3339, createdAtStr)
		out = append(out, r)
	}
	return out, rows.Err()
}

// MarkReminderDispatched marks a reminder as delivered to its target.
// It only transitions rows still in 'pending' — a reminder in a terminal or
// retry state can never be re-labelled delivered (the false-delivery guard).
func (d *DB) MarkReminderDispatched(ctx context.Context, id int64, now time.Time) error {
	_, err := d.sql.ExecContext(ctx, `
		UPDATE reminders SET delivery_state = ?, dispatched = 1, dispatched_at = ?
		WHERE id = ? AND delivery_state = ?`,
		ReminderStateDelivered, now.UTC().Format(time.RFC3339), id, ReminderStatePending)
	if err != nil {
		return fmt.Errorf("marking reminder delivered: %w", err)
	}
	return nil
}

// MarkUndelivered transitions a reminder to the truthful terminal
// 'undelivered' state: it was NOT delivered to its target. The legacy
// dispatched flag is set (the row leaves the delivery queue), but
// delivery_state carries the truth, and undelivered_reason records why.
// When no undelivered_reminders row exists for this reminder, the combination
// delivery_state='undelivered' + absent record row is the record_lost
// signal — no dashboard record is claimed for it.
func (d *DB) MarkUndelivered(ctx context.Context, id int64, now time.Time, reason string) error {
	_, err := d.sql.ExecContext(ctx, `
		UPDATE reminders SET delivery_state = ?, dispatched = 1, dispatched_at = ?, undelivered_reason = ?
		WHERE id = ? AND delivery_state IN (?, ?)`,
		ReminderStateUndelivered, now.UTC().Format(time.RFC3339), reason,
		id, ReminderStatePending, ReminderStateUndeliveredRetry)
	if err != nil {
		return fmt.Errorf("marking reminder undelivered: %w", err)
	}
	return nil
}

// BeginUndeliveredRetry moves a reminder into the bounded undelivered_retry
// state after terminalization (recording its content in the undelivered
// store) failed: it bumps terminal_attempts (the persisted retry budget) and
// stores the delivery-failure reason on the row so later ticks — including
// after a restart — can retry the record without re-attempting delivery.
func (d *DB) BeginUndeliveredRetry(ctx context.Context, id int64, reason string) error {
	_, err := d.sql.ExecContext(ctx, `
		UPDATE reminders SET delivery_state = ?, undelivered_reason = ?, terminal_attempts = terminal_attempts + 1
		WHERE id = ? AND delivery_state = ?`,
		ReminderStateUndeliveredRetry, reason, id, ReminderStatePending)
	if err != nil {
		return fmt.Errorf("moving reminder to undelivered_retry: %w", err)
	}
	return nil
}

// GetUndeliveredRetryReminders returns reminders sitting in the bounded
// undelivered_retry state (terminalization failed and is being retried).
// Used by the scheduler's terminalization pass and by ReschedulePending on
// startup recovery.
func (d *DB) GetUndeliveredRetryReminders(ctx context.Context) ([]*Reminder, error) {
	rows, err := d.sql.QueryContext(ctx, `
		SELECT `+remindersSelectColumns+`
		FROM reminders
		WHERE delivery_state = ?
		ORDER BY due_at ASC`, ReminderStateUndeliveredRetry)
	if err != nil {
		return nil, fmt.Errorf("querying undelivered-retry reminders: %w", err)
	}
	return scanReminders(rows)
}

// IncrementTerminalAttempt consumes one bounded terminalization-retry step for
// a reminder in the undelivered_retry state (the scheduler calls it after a
// record-save retry fails, so the persisted budget — not in-memory state —
// bounds how many retries survive restarts).
func (d *DB) IncrementTerminalAttempt(ctx context.Context, id int64) error {
	_, err := d.sql.ExecContext(ctx, `
		UPDATE reminders SET terminal_attempts = terminal_attempts + 1
		WHERE id = ? AND delivery_state = ?`,
		id, ReminderStateUndeliveredRetry)
	if err != nil {
		return fmt.Errorf("incrementing terminal attempts for reminder %d: %w", id, err)
	}
	return nil
}

// IncrementDeliveryAttempt bumps the delivery-failed counter for the given
// reminder and returns the new count. It uses a read-after-write (safe under
// the single-writer connection limit) instead of RETURNING for SQLite
// version independence. Callers (the reminder scheduler) use the returned
// count to decide whether to give up after MaxDeliveryAttempts consecutive
// failures, preventing an indefinite retry loop against a permanently-failing
// destination (e.g. a Discord channel that 404s as "Unknown Channel").
func (d *DB) IncrementDeliveryAttempt(ctx context.Context, id int64) (int, error) {
	if _, err := d.sql.ExecContext(ctx,
		`UPDATE reminders SET delivery_attempts = delivery_attempts + 1 WHERE id = ?`,
		id); err != nil {
		return 0, fmt.Errorf("incrementing delivery attempts for reminder %d: %w", id, err)
	}
	var attempts int
	if err := d.sql.QueryRowContext(ctx,
		`SELECT delivery_attempts FROM reminders WHERE id = ?`, id).Scan(&attempts); err != nil {
		return 0, fmt.Errorf("reading delivery attempts for reminder %d: %w", id, err)
	}
	return attempts, nil
}

// GetPendingReminders returns all reminders still in the 'pending' state
// (not yet delivered, not yet terminalized, not in undelivered_retry).
func (d *DB) GetPendingReminders(ctx context.Context) ([]*Reminder, error) {
	rows, err := d.sql.QueryContext(ctx, `
		SELECT `+remindersSelectColumns+`
		FROM reminders
		WHERE delivery_state = ?
		ORDER BY due_at ASC`, ReminderStatePending)
	if err != nil {
		return nil, fmt.Errorf("querying pending reminders: %w", err)
	}
	return scanReminders(rows)
}

// DeleteReminder deletes a reminder by ID.
func (d *DB) DeleteReminder(ctx context.Context, id int64) error {
	_, err := d.sql.ExecContext(ctx, `DELETE FROM reminders WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("deleting reminder: %w", err)
	}
	return nil
}

// ── Undelivered reminders ─────────────────────────────────────────────────────
//
// A reminder that cannot be delivered (its chat 404'd, transient retries were
// exhausted, or the delivery-attempt counter could not be persisted) is
// recorded here with its original content. This guarantees a delivery failure
// is never silently lost and the user can query what they missed.

// UndeliveredReminder is a reminder that could not be delivered to its
// target. Gateway/ChatID is the failed destination (the chat id the
// dispatcher tried: external_id for DMs, group_id for groups); Reason is a
// machine-readable cause (invalid_chat, retries_exhausted,
// attempt_counter_fault).
type UndeliveredReminder struct {
	ID         int64
	ReminderID int64
	UserName   string
	Gateway    string
	ChatID     string
	Message    string
	Reason     string
	CreatedAt  time.Time
}

// SaveUndeliveredReminder records an undeliverable reminder.
func (d *DB) SaveUndeliveredReminder(ctx context.Context, u *UndeliveredReminder) error {
	res, err := d.sql.ExecContext(ctx, `
		INSERT INTO undelivered_reminders (reminder_id, user_name, gateway, chat_id, message, reason)
		VALUES (?, ?, ?, ?, ?, ?)`,
		u.ReminderID, u.UserName, u.Gateway, u.ChatID, u.Message, u.Reason)
	if err != nil {
		return fmt.Errorf("saving undelivered reminder: %w", err)
	}
	if id, err := res.LastInsertId(); err == nil {
		u.ID = id
	}
	return nil
}

// GetUndeliveredReminders returns recorded undeliverable reminders, newest
// first. limit <= 0 defaults to 100; the hard cap is 500.
func (d *DB) GetUndeliveredReminders(ctx context.Context, limit int) ([]UndeliveredReminder, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	rows, err := d.sql.QueryContext(ctx, `
		SELECT id, reminder_id, user_name, gateway, chat_id, message, reason, created_at
		FROM undelivered_reminders
		ORDER BY id DESC
		LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("querying undelivered reminders: %w", err)
	}
	defer rows.Close()

	var out []UndeliveredReminder
	for rows.Next() {
		u := UndeliveredReminder{}
		var createdAtStr string
		if err := rows.Scan(&u.ID, &u.ReminderID, &u.UserName, &u.Gateway, &u.ChatID,
			&u.Message, &u.Reason, &createdAtStr); err != nil {
			return nil, fmt.Errorf("scanning undelivered reminder: %w", err)
		}
		if t, perr := time.Parse(time.RFC3339, createdAtStr); perr == nil {
			u.CreatedAt = t
		} else if t, perr := time.Parse("2006-01-02 15:04:05", createdAtStr); perr == nil {
			// Values stored as plain UTC text (SQL "YYYY-MM-DD HH:MM:SS").
			u.CreatedAt = t
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// ── Research Task Status ──────────────────────────────────────────────────────
//
// Async research (spawn_agent) writes a persistent status record per task so
// that a delivery failure (e.g. a gateway returning 404) is never silently
// lost — the user can always look up the terminal result via the
// research_status builtin tool or see it resurface in their conversation
// history. The primary key is (user_name, agent_id) so each user's "agent-N"
// IDs are unique even though the in-memory scheduler counter resets on restart.

// ResearchStatusState is the lifecycle state of a research task.
type ResearchStatusState string

const (
	ResearchStatusRunning     ResearchStatusState = "running"
	ResearchStatusCompleted   ResearchStatusState = "completed"
	ResearchStatusFailed      ResearchStatusState = "failed"
	ResearchStatusTimedOut    ResearchStatusState = "timed_out"
	ResearchStatusInterrupted ResearchStatusState = "interrupted"
)

// ResearchStatus is a persistent record of a spawned research task.
type ResearchStatus struct {
	AgentID        string
	UserName       string
	Prompt         string
	Status         ResearchStatusState
	Result         string // subagent output (completed) or error text (failed/timed_out/interrupted)
	Deliverable    string // formatted message for the originating conversation
	Delivered      bool
	DeliveryErr    string
	Gateway        string
	ChatID         string
	Attempts       int    // how many times this (user, agent_id) task has been started
	Preset         string // subagent preset name, if any
	Tools          string // JSON array of allowed tool names
	HandoffPayload string // JSON structured handoff for the parent agent
	ArtifactRefs   string // JSON array of delivered artifact file paths
	CreatedAt      time.Time
	StartedAt      time.Time
	EndedAt        *time.Time
}

// UpsertResearchStatus inserts or updates a research task row. The
// (user_name, agent_id) tuple is the conflict key; on conflict the mutable
// terminal fields (status/result/deliverable/delivered/delivery_err/ended_at)
// are updated while created_at/started_at are preserved so the original start
// time survives the running→terminal transition.
func (d *DB) UpsertResearchStatus(r *ResearchStatus) error {
	delivered := 0
	if r.Delivered {
		delivered = 1
	}
	var ended sql.NullInt64
	if r.EndedAt != nil {
		ended = sql.NullInt64{Int64: r.EndedAt.Unix(), Valid: true}
	}
	_, err := d.sql.ExecContext(context.Background(), `
		INSERT INTO research_tasks
			(user_name, agent_id, prompt, status, result, deliverable,
			 delivered, delivery_err, gateway, chat_id,
			 attempts, preset, tools, handoff_payload, artifact_refs,
			 created_at, started_at, ended_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(user_name, agent_id) DO UPDATE SET
			prompt          = excluded.prompt,
			status          = excluded.status,
			result          = excluded.result,
			deliverable     = excluded.deliverable,
			delivered       = excluded.delivered,
			delivery_err    = excluded.delivery_err,
			ended_at        = excluded.ended_at,
			-- Checkpoint columns are only preserved on the running→terminal
			-- transition (the finalize upsert carries no preset/tools/handoff/
			-- artifacts and must not wipe what persistResearchStart recorded).
			-- A row transitioning back to "running" (id reuse after restart)
			-- is a brand-new generation: inherit the previous task's checkpoint
			-- data would report stale artifacts/completed handoff against the
			-- new task, so those columns are cleared instead.
			preset          = CASE WHEN excluded.status = 'running' THEN excluded.preset
			                      ELSE COALESCE(NULLIF(excluded.preset, ''), research_tasks.preset) END,
			tools           = CASE WHEN excluded.status = 'running' THEN excluded.tools
			                      ELSE COALESCE(NULLIF(excluded.tools, ''), research_tasks.tools) END,
			handoff_payload = CASE WHEN excluded.status = 'running' THEN excluded.handoff_payload
			                      ELSE COALESCE(NULLIF(excluded.handoff_payload, ''), research_tasks.handoff_payload) END,
			artifact_refs   = CASE WHEN excluded.status = 'running' THEN excluded.artifact_refs
			                      ELSE COALESCE(NULLIF(excluded.artifact_refs, ''), research_tasks.artifact_refs) END,
			-- A row transitioning back to "running" (id reuse after restart)
			-- must refresh its timestamps, or the startup reconciliation
			-- processStart guard would see the previous generation's
			-- started_at and misreport the live task as interrupted, and
			-- created_at ordering would rank the fresh task oldest.
			created_at      = CASE WHEN excluded.status = 'running'
			                      THEN excluded.created_at ELSE research_tasks.created_at END,
			started_at      = CASE WHEN excluded.status = 'running'
			                      THEN excluded.started_at ELSE research_tasks.started_at END,
			attempts        = CASE WHEN excluded.status = 'running' AND research_tasks.status <> 'running'
			                      THEN research_tasks.attempts + 1
			                      ELSE research_tasks.attempts END`,
		r.UserName, r.AgentID, r.Prompt, string(r.Status), r.Result, r.Deliverable,
		delivered, r.DeliveryErr, r.Gateway, r.ChatID,
		r.Preset, r.Tools, r.HandoffPayload, r.ArtifactRefs,
		r.CreatedAt.Unix(), r.StartedAt.Unix(), ended)
	if err != nil {
		return fmt.Errorf("upsert research status: %w", err)
	}
	return nil
}

// RecordResearchDelivery writes back only the delivery outcome columns of an
// interrupted research task. It is deliberately narrower than
// UpsertResearchStatus: the startup reconciliation notification runs in a
// background goroutine whose sends can block for 30s each, and a new spawn
// may reuse the same (user_name, agent_id) while it works. A full-row
// write-back would clobber that fresh "running" row back to "interrupted";
// the status guard here makes the write a no-op unless the row is still the
// interrupted one it was read as.
func (d *DB) RecordResearchDelivery(ctx context.Context, userName, agentID string, delivered bool, deliveryErr string) error {
	flag := 0
	if delivered {
		flag = 1
	}
	_, err := d.sql.ExecContext(ctx, `
		UPDATE research_tasks
		SET delivered = ?, delivery_err = ?
		WHERE user_name = ? AND agent_id = ? AND status = 'interrupted'`,
		flag, deliveryErr, userName, agentID)
	if err != nil {
		return fmt.Errorf("record research delivery: %w", err)
	}
	return nil
}

// researchStatusSelect is the shared column list for reading research_tasks
// rows, so GetResearchStatus and ListResearchStatusByUser can never drift
// apart when checkpoint columns are added.
const researchStatusSelect = `
	SELECT user_name, agent_id, prompt, status,
	       COALESCE(result,''), COALESCE(deliverable,''),
	       delivered, COALESCE(delivery_err,''),
	       COALESCE(gateway,''), COALESCE(chat_id,''),
	       attempts, COALESCE(preset,''), COALESCE(tools,''),
	       COALESCE(handoff_payload,''), COALESCE(artifact_refs,''),
	       created_at, started_at, ended_at
	FROM research_tasks`

// GetResearchStatus returns the status record for a specific task owned by
// the given user, or nil if none exists.
func (d *DB) GetResearchStatus(ctx context.Context, userName, agentID string) (*ResearchStatus, error) {
	var r ResearchStatus
	var delivered int
	var ended sql.NullInt64
	var createdAt, startedAt int64
	err := d.sql.QueryRowContext(ctx, researchStatusSelect+`
		WHERE user_name = ? AND agent_id = ?`,
		userName, agentID).Scan(
		&r.UserName, &r.AgentID, &r.Prompt, &r.Status,
		&r.Result, &r.Deliverable, &delivered, &r.DeliveryErr,
		&r.Gateway, &r.ChatID,
		&r.Attempts, &r.Preset, &r.Tools, &r.HandoffPayload, &r.ArtifactRefs,
		&createdAt, &startedAt, &ended)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get research status: %w", err)
	}
	r.Delivered = delivered == 1
	r.CreatedAt = time.Unix(createdAt, 0).UTC()
	r.StartedAt = time.Unix(startedAt, 0).UTC()
	if ended.Valid {
		t := time.Unix(ended.Int64, 0).UTC()
		r.EndedAt = &t
	}
	return &r, nil
}

// ListResearchStatusByUser returns the most recent research tasks for a user,
// newest first. A non-positive limit is clamped to 20.
func (d *DB) ListResearchStatusByUser(ctx context.Context, userName string, limit int) ([]*ResearchStatus, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := d.sql.QueryContext(ctx, researchStatusSelect+`
		WHERE user_name = ?
		ORDER BY created_at DESC, agent_id DESC
		LIMIT ?`, userName, limit)
	if err != nil {
		return nil, fmt.Errorf("list research status: %w", err)
	}
	defer rows.Close()
	var out []*ResearchStatus
	for rows.Next() {
		r := &ResearchStatus{}
		var delivered int
		var ended sql.NullInt64
		var createdAt, startedAt int64
		if err := rows.Scan(
			&r.UserName, &r.AgentID, &r.Prompt, &r.Status,
			&r.Result, &r.Deliverable, &delivered, &r.DeliveryErr,
			&r.Gateway, &r.ChatID,
			&r.Attempts, &r.Preset, &r.Tools, &r.HandoffPayload, &r.ArtifactRefs,
			&createdAt, &startedAt, &ended); err != nil {
			return nil, fmt.Errorf("scan research status: %w", err)
		}
		r.Delivered = delivered == 1
		r.CreatedAt = time.Unix(createdAt, 0).UTC()
		r.StartedAt = time.Unix(startedAt, 0).UTC()
		if ended.Valid {
			t := time.Unix(ended.Int64, 0).UTC()
			r.EndedAt = &t
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// interruptedResearchResult is the honest terminal text recorded for tasks
// that were still "running" when the process died: the subagent goroutine is
// gone, so the task can never complete — it is marked interrupted rather
// than silently vanishing or being mislabelled as a timeout.
const interruptedResearchResult = "the server restarted while this research task was still running; its result was not saved"

// ReconcileInterruptedResearch marks every research task still recorded as
// "running" with started_at at or before processStart as "interrupted" at
// startup. The comparison is inclusive on purpose: started_at has second
// granularity, so a strict "<" would never flip an orphan whose start second
// equals the process start second (crash-loop restarts), stranding it as
// "running" forever. Callers must therefore run this before the gateways
// begin processing inbound messages, so no current-generation "running" row
// can exist yet. The in-memory scheduler does not survive restarts, so a
// running row older than process start can only belong to the previous
// generation. The interrupted rows are returned so the caller can
// best-effort notify the originating conversation. Per-row failures are
// joined into the returned error but never strand rows already flipped: they
// are returned alongside it so the caller still notifies them.
func (d *DB) ReconcileInterruptedResearch(ctx context.Context, now, processStart time.Time) ([]*ResearchStatus, error) {
	rows, err := d.sql.QueryContext(ctx, `
		SELECT user_name, agent_id FROM research_tasks
		WHERE status = 'running' AND started_at <= ?`, processStart.Unix())
	if err != nil {
		return nil, fmt.Errorf("list running research tasks: %w", err)
	}
	type pk struct{ userName, agentID string }
	var pks []pk
	for rows.Next() {
		var p pk
		if err := rows.Scan(&p.userName, &p.agentID); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan running research task: %w", err)
		}
		pks = append(pks, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("list running research tasks: %w", err)
	}
	rows.Close()

	out := make([]*ResearchStatus, 0, len(pks))
	var joinErr error
	for _, p := range pks {
		_, err := d.sql.ExecContext(ctx, `
			UPDATE research_tasks
			SET status = 'interrupted',
			    result = ?,
			    deliverable = ?,
			    ended_at = ?
			WHERE user_name = ? AND agent_id = ? AND status = 'running'`,
			// The deliverable carries the same user-facing formatting the
			// agent path renders for interrupted tasks, so the startup
			// reconciliation notice matches every other research notification.
			interruptedResearchResult, "⚠️ "+interruptedResearchResult, now.Unix(), p.userName, p.agentID)
		if err != nil {
			// Keep going: rows already flipped must still be returned so the
			// caller notifies them. Aborting here would strand the flipped
			// rows un-notified forever (they are no longer "running").
			joinErr = errors.Join(joinErr, fmt.Errorf("interrupt research task %s/%s: %w", p.userName, p.agentID, err))
			continue
		}
		r, err := d.GetResearchStatus(ctx, p.userName, p.agentID)
		if err != nil {
			joinErr = errors.Join(joinErr, fmt.Errorf("read back interrupted task %s/%s: %w", p.userName, p.agentID, err))
			continue
		}
		if r != nil {
			out = append(out, r)
		}
	}
	return out, joinErr
}
