# PR #219 Resolution Plan — google-calendar-mcp → nspady

Status: upstream PR `depohmel:feat/configurable-default-calendar-id` is OPEN with
`mergeable_state: dirty` and **changes requested** by nspady + 11 review comments
from chatgpt-codex-connector. This is a plan only — the captain owns the merge.

PR:  https://github.com/nspady/google-calendar-mcp/pull/219
Fork: https://github.com/depohmel/google-calendar-mcp

## 1. Upstream changes (for the captain's reference)

The branch adds an opt-in `GOOGLE_CALENDAR_MCP_DEFAULT_CALENDAR_ID` env var so
that tool calls omitting `calendarId` resolve to a configured shared calendar
instead of the hard-coded `primary` alias, and makes `calendarId` optional on
`list-events` / `search-events` tool schemas. When unset, behavior is unchanged.

## 2. Conflicts (dirty merge base)

- `mergeable_state: dirty` → the base branch (`nspady:main`) moved forward of
  PR #219's fork base. Re-base onto current `main` before reviewing.
- Commit `390ba73` (nspady's "Fix P1 findings" reply) is on the PR head, so the
  listed fixes are already in the branch — re-verify them against the re-based
  source after re-base.

## 3. Changes requested — what must be addressed before merge

### P1 (must fix)
1. **primary alias fan-out** (`ListEventsHandler.ts:33`) — when `account` and
   `calendarId` are both omitted, `['primary']` must fan out to every selected
   account; `CalendarRegistry.resolveCalendarNameToId('primary')` returns only
   one account, silently dropping others. *nspady claims fixed in 390ba73 —
   verify after re-base; add a multi-account unit test.*
2. **shared-calendar timezone** (`SearchEventsHandler.ts:31`) — a calendar ID
   shared directly with a service account is absent from the account's calendar
   list; `getCalendarTimezone()` only calls `calendarList.get` and falls back to
   UTC, shifting naive-bound searches. *Fixed in 390ba73 (calendars.get fallback)
   — verify and pin with a test.*
3. **create-events default description** (`CreateEventsHandler.ts:23`) — schema
   advertises `primary` but the code now uses the configured default, so a
   caller relying on the documented primary default can hit the wrong calendar.
   *Fixed in 390ba73 (description updated) — verify.*
4. **free/busy multi-account window divergence** (`FreeBusyEventHandler.ts:153`,
   BLOCKING) — one request resolves the default calendar per-account, so an
   unreadable account silently falls back to UTC and checks a different window
   (7h off for LA/NY). Re-base check: confirm whether 390ba73 changes the
   free/busy path. If not, the fix is to resolve the default calendar ID once
   (server-wide, not per-account) before distributing.

### Non-blocking / follow-ups
- `AppConfig.ts:217` — resolve `defaultCalendarId` in `loadAppConfig()`, `.trim()`
  it, and print it in `formatResolvedConfig` (stray space breaks resolution).
- `CreateEventsHandler.ts:25` — skip the write-access check on the default
  calendar unless some event omits `calendarId`.
- `registry.ts:270` — lead schema descriptions with "Omit to use the server's
  default calendar."; punctuation fix.
- `OmitCalendarId.test.ts:16` — existing suites fail with the var set; `vi.stubEnv`
  it and add coverage for create-events / prompts / timezone-with-var-set.
- Zero head check runs (CI green) required before merge.

## 4. Famclaw-side implications (this repo)

- Calendar is an **external MCP integration**; per `AGENTS.md` (Architecture
  boundary) core must NOT encode calendar-specific intents (no
  `if tool contains "calendar"` routing). All famclaw work below is
  **provider-neutral** plumbing for an opaque stdio MCP server.
- The service account is configured via `config.yaml` `skills.mcp_servers[].env`
  (`GOOGLE_SERVICE_ACCOUNT_KEY`) — already allowlist-filtered by
  `BuildAllowlist` (secrets never reach the child). No famclaw change needed.
- The Dec-2026 calendar incident (PATH drift under launchd) is guarded by
  `validateStdioCommand` (absolute path or declared PATH) — already in place.

## 5. Famclaw-side delivery (this task, branch factory/famclaw-1796885584)

All changes are provider-neutral plumbing; no calendar intents in core (see
`AGENTS.md` architecture boundary). Local tests green (`go test ./...`);
no push, no merge — captain owns both.

1. **PR #219 resolution plan** — this document (task 1). No merge performed.
2. **Connector integration test** — `internal/mcp/calendar_integration_test.go`:
   `TestCalendarMCPConnector_ListCalendarsAndEvents` mounts a fake calendar MCP
   and verifies `list_calendars` / `list_events` through the real in-process
   transport (initialize handshake → tools/list → CallTool), including the
   configured service-account shared calendar ID;
   `TestCalendarMCPConnector_OmittedCalendarIdUsesDefault` pins that an omitted
   `calendarId` reaches the server unchanged so PR #219's server-side default
   applies.
3. **Stdout-transport / initialize-failure fix** — `internal/mcp/client.go`:
   stdio children's stderr is now captured (bounded ring, concurrency-safe)
   and surfaced via `Pool.Health()`. The Dec-2026 "transport closed during
   initialize" failure left operators with only "MCP initialize"; the child's
   own diagnostic now rides the health payload. Framing unchanged — stdout
   remains the only protocol stream.
4. **Health check** — `internal/mcp/pool.go` (`Pool.Health()` + `ServerState.Stderr`)
   and `internal/web/server.go` (`/api/health` → `mcp` field): a server reports
   `started` only after the initialize handshake and tools/list succeed; failed
   stdio servers carry the stderr tail. Pinned by
   `internal/mcp/health_check_test.go`.
5. **Per-user permissions test** — `internal/policy/calendar_permissions_test.go`:
   parent read/write allowed, child read allowed / write (`create_events`,
   `delete_events`) blocked. The test was initially RED against the embedded
   policy (confirming the wiki's Nov-2026 finding that the default policy lacked
   the read/write distinction); the intended contract was supplied by this
   task, so `tool_policy.rego` gained a generic per-role write-block
   (`child_write_tools`, same mechanism as `admin_tools`) and the test is green.
   NOTE: this changes the embedded policy hash — deployments pinning the old
   hash must refresh their expected value (Butler plist/config review).

## 6. Ownership / next steps
- Captain re-bases onto `nspady:main`, verifies `390ba73` fixes, resolves the
  free/busy P1 if still open, addresses the nits, and re-requests review.
- Famclaw side: PR #219 has no direct diff here; the work in this task is the
  famclaw connector health/permissions plumbing for the calendar MCP as
  documented in `calendar-integration.md` / `butler-observed-empty-answers.md`
  / `mcp-integration-boundaries.md`.
