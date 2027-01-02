CREATE INDEX idx_answer_feedback_conv ON answer_feedback(conversation_id);

CREATE INDEX idx_answer_feedback_user ON answer_feedback(user_name);

CREATE INDEX idx_approvals_status ON approvals(status);

CREATE INDEX idx_approvals_user ON approvals(user_name);

CREATE INDEX idx_audit_log_actor ON audit_log(actor_name);

CREATE INDEX idx_audit_log_ts ON audit_log(ts);

CREATE INDEX idx_family_facts_category ON family_facts(category);

CREATE INDEX idx_family_facts_subject  ON family_facts(subject);

CREATE INDEX idx_gateway_accounts_lookup ON gateway_accounts(gateway, external_id);

CREATE INDEX idx_messages_channel_lookup ON messages(gateway, channel_key, role, created_at);

CREATE INDEX idx_messages_conv ON messages(conversation_id);

CREATE INDEX idx_occurrences_schedule ON occurrences(schedule_id, occurrence_at);

CREATE INDEX idx_receipts_user_conv ON receipts(user_name, conversation_id);

CREATE INDEX idx_reminders_due_at ON reminders(due_at);

CREATE INDEX idx_reminders_user_dispatched ON reminders(user_name, dispatched);

CREATE UNIQUE INDEX idx_research_tasks_pk ON research_tasks(user_name, agent_id);

CREATE INDEX idx_research_tasks_status ON research_tasks(status);

CREATE INDEX idx_research_tasks_user ON research_tasks(user_name);

CREATE INDEX idx_schedules_due ON schedules(status, next_fire_at);

CREATE INDEX idx_schedules_owner ON schedules(owner_user);

CREATE INDEX idx_shared_tasks_accepted ON shared_tasks(accepted);

CREATE INDEX idx_shared_tasks_completed ON shared_tasks(completed);

CREATE INDEX idx_shared_tasks_due_at ON shared_tasks(due_at);

CREATE INDEX idx_shared_tasks_outstanding ON shared_tasks(owner, completed, declined, handed_back);

CREATE INDEX idx_shared_tasks_owner ON shared_tasks(owner);

CREATE INDEX idx_shared_tasks_updated_at ON shared_tasks(updated_at);

CREATE INDEX idx_todos_user ON todos(user_name);

CREATE INDEX idx_todos_user_completed ON todos(user_name, completed);

CREATE INDEX idx_tool_audit_created   ON tool_result_audit (created_at);

CREATE INDEX idx_tool_audit_user_conv ON tool_result_audit (user_name, conv_id);

CREATE INDEX idx_tool_cache_dedup     ON tool_result_cache (user_name, tool_name, args_hash);

CREATE INDEX idx_tool_cache_expires   ON tool_result_cache (expires_at);

CREATE INDEX idx_tool_cache_user_conv ON tool_result_cache (user_name, conv_id);

CREATE INDEX idx_undelivered_reminders_created_at ON undelivered_reminders(created_at);

CREATE INDEX idx_undelivered_reminders_user ON undelivered_reminders(user_name);

CREATE INDEX idx_unknown_accounts_lookup ON unknown_accounts(gateway, external_id);

CREATE INDEX idx_used_tokens_used_at ON used_tokens(used_at);

CREATE INDEX idx_user_memories_category ON user_memories(category);

CREATE INDEX idx_user_memories_user ON user_memories(user_name);

CREATE INDEX idx_web_sessions_expires_at ON web_sessions(expires_at);

CREATE TABLE answer_feedback (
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

CREATE TABLE approvals (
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
	, decision_sequence INTEGER NOT NULL DEFAULT 0, notification_sent INTEGER NOT NULL DEFAULT 0);

CREATE TABLE audit_log (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		actor_name  TEXT NOT NULL,
		gateway     TEXT NOT NULL,
		tool_name   TEXT NOT NULL,
		args        TEXT NOT NULL,
		ts          DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);

CREATE TABLE conversations (
		id          TEXT PRIMARY KEY,
		user_name   TEXT NOT NULL,
		created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		updated_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	, channel_key TEXT NOT NULL DEFAULT '', summary TEXT NOT NULL DEFAULT '', summary_upto INTEGER NOT NULL DEFAULT 0, summary_failures INTEGER NOT NULL DEFAULT 0, summary_next_attempt INTEGER NOT NULL DEFAULT 0);

CREATE TABLE family_fact_categories (
		name          TEXT PRIMARY KEY,
		description   TEXT NOT NULL,
		always_inject INTEGER NOT NULL DEFAULT 0,
		is_builtin    INTEGER NOT NULL DEFAULT 0,
		created_at    INTEGER NOT NULL,
		updated_at    INTEGER NOT NULL
	);

CREATE TABLE family_facts (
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

CREATE TABLE gateway_accounts (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		user_name   TEXT NOT NULL,
		gateway     TEXT NOT NULL,
		external_id TEXT NOT NULL,
		created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		UNIQUE(gateway, external_id)
	);

CREATE TABLE installed_skills (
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

CREATE TABLE messages (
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

CREATE VIRTUAL TABLE messages_fts USING fts5(
				content,
				content='messages',
				content_rowid='id',
				tokenize='porter unicode61');

CREATE TABLE 'messages_fts_config'(k PRIMARY KEY, v) WITHOUT ROWID;

CREATE TABLE 'messages_fts_data'(id INTEGER PRIMARY KEY, block BLOB);

CREATE TABLE 'messages_fts_docsize'(id INTEGER PRIMARY KEY, sz BLOB);

CREATE TABLE 'messages_fts_idx'(segid, term, pgno, PRIMARY KEY(segid, term)) WITHOUT ROWID;

CREATE TABLE migration_markers (
			name       TEXT PRIMARY KEY,
			applied_at TEXT NOT NULL
		);

CREATE TABLE occurrences (
			id            INTEGER PRIMARY KEY AUTOINCREMENT,
			schedule_id   INTEGER NOT NULL,
			occurrence_at TEXT NOT NULL,
			state         TEXT NOT NULL DEFAULT 'pending',
			fired_at      TEXT,
			reminder_id   INTEGER NOT NULL DEFAULT 0,
			skip_reason   TEXT NOT NULL DEFAULT '',
			UNIQUE(schedule_id, occurrence_at)
		);

CREATE TABLE quarantine (
		scan_target  TEXT PRIMARY KEY,
		tool_name    TEXT NOT NULL,
		verdict      TEXT NOT NULL,
		reasoning    TEXT,
		key_finding  TEXT,
		blocked_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);

CREATE TABLE receipts (
			id              TEXT PRIMARY KEY,
			user_name       TEXT NOT NULL,
			conversation_id TEXT NOT NULL,
			tool_name       TEXT NOT NULL,
			args_json       TEXT NOT NULL,
			outcome         INTEGER NOT NULL,
			created_at      TEXT NOT NULL
		);

CREATE TABLE reminders (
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

CREATE TABLE research_tasks (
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

CREATE TABLE schedules (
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

CREATE TABLE seccheck_reports (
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

CREATE TABLE shared_tasks (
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

CREATE TABLE skill_update_checks (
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

CREATE TABLE skills (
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

CREATE TABLE todos (
		id         INTEGER PRIMARY KEY AUTOINCREMENT,
		user_name  TEXT NOT NULL,
		text       TEXT NOT NULL,
		completed  INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	);

CREATE TABLE tool_result_audit (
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

CREATE TABLE tool_result_cache (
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

CREATE TABLE undelivered_reminders (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		reminder_id INTEGER NOT NULL,
		user_name   TEXT NOT NULL,
		gateway     TEXT NOT NULL,
		chat_id     TEXT NOT NULL,
		message     TEXT NOT NULL,
		reason      TEXT NOT NULL,
		created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);

CREATE TABLE unknown_accounts (
		id           INTEGER PRIMARY KEY AUTOINCREMENT,
		gateway      TEXT NOT NULL,
		external_id  TEXT NOT NULL,
		display_name TEXT NOT NULL DEFAULT '',
		first_seen   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		last_seen    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		attempts     INTEGER NOT NULL DEFAULT 1,
		UNIQUE(gateway, external_id)
	);

CREATE TABLE used_tokens (
		token_hash TEXT PRIMARY KEY,
		used_at    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);

CREATE TABLE user_memories (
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

CREATE TABLE user_role_overrides (
		user_name   TEXT PRIMARY KEY,
		role        TEXT NOT NULL,
		age_group   TEXT NOT NULL,
		set_by      TEXT NOT NULL,
		set_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);

CREATE TABLE vault_secrets (
		name        TEXT PRIMARY KEY NOT NULL,
		ciphertext  BLOB NOT NULL,
		updated_at  INTEGER NOT NULL DEFAULT 0
	);

CREATE TABLE web_sessions (
		id          TEXT PRIMARY KEY NOT NULL,
		user_id     INTEGER NOT NULL DEFAULT 0,
		user_name   TEXT NOT NULL DEFAULT '',
		created_at  INTEGER NOT NULL,
		expires_at  INTEGER NOT NULL,
		last_seen   INTEGER NOT NULL,
		ip          TEXT NOT NULL DEFAULT '',
		user_agent  TEXT NOT NULL DEFAULT ''
	);

