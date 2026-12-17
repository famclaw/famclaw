# Proactive Agent Loop — Architecture Design

**Status:** approved design (2026-12-17). This document is the design of record for the
proactive agent loop. Implementation is phased (§13); each phase lands as its own PR.

## 1. Goal & non-goals

**Goal:** a background cycle that (1) scans upcoming calendar events via the configured
calendar MCP, (2) pre-checks weather for event locations, (3) delivers Discord reminders at
configurable lead times, (4) detects conflicts (overlaps, travel-time risk, weather severity),
(5) learns from user feedback within bounded, human-approved limits.

**Non-goals:**

- No provider-specific semantics in core (no `if tool == "list-events"` logic anywhere in
  `internal/` core packages).
- No new long-lived processes (one-binary rule) — no systemd timer, no cron.
- No unattended self-modification of core behavior.
- No per-family-member Google OAuth (the shared service-account MCP scope stays as deployed).

## 2. Current state (verified evidence, v0.17.0)

- **Tick loop already exists:** `internal/reminder/scheduler.go` `NewScheduler(db, dispatcher,
  30*time.Second)` wired in `cmd/famclaw/main.go`, injectable clock (`SetClock`), boot
  catch-up (`ReschedulePending`).
- **Recurring machinery landed (PR #474):** `schedules`/`occurrences` tables with
  `UNIQUE(schedule_id, occurrence_at)` no-double-fire claim, RRULE engine, honest
  scheduled-vs-fired-vs-missed ledger. **This is the pattern to copy, not reinvent.**
- **Hardened delivery path:** `reminders` table `delivery_state` machine
  (pending→delivered/undelivered/undelivered_retry), bounded retry (`MaxDeliveryAttempts=3`),
  dead-target fast-path (`gateway.ErrInvalidChat`), `undelivered_reminders` content store,
  alternate-gateway `Fallback`.
- **Proactive send:** `internal/sendmsg` — `ResolveDestination`/`ResolveDestinations` pick the
  most-recently-used *initable* gateway (Discord always initable; Telegram only after the user
  messaged the bot first).
- **MCP pool:** `internal/mcp` `Pool`/`Client.CallTool`; tools namespaced
  `mcp__<server>__<tool>`; servers declared in config `skills.mcp_servers`.
- **Calendar MCP is external & opaque:** google-calendar-mcp (upstream
  `nspady/google-calendar-mcp`; the maintained homelab fork adds timezone-resolution fixes,
  default-calendar configuration, and structured responses). A rejected PR (#438) attempted a
  calendar-specific guard in core and was closed — **calendar semantics stay outside core**.
- **No scheduler for "watch" jobs exists**; no weather code exists in the repo. No quiet-hours
  config exists today.
- Server-lifetime context root exists (`gwCtx` → `Agent.lifetimeCtx`); background work must
  root there, never at chat-turn context.

## 3. Reuse vs. Build survey

| Concern | Reuse candidate | Verdict |
|---|---|---|
| Tick + durable claim | Existing `reminder.Scheduler` tick pattern + `occurrences` UNIQUE-claim pattern (PR #474) | **Reuse pattern** — new small package beside it; do not overload reminder tables |
| Delivery | `reminder.Dispatcher` + `sendmsg.ResolveDestination` + undelivered/Fallback path | **Reuse directly** — materialize `reminders` rows per firing |
| Calendar access | google-calendar-mcp (already configured) | **Reuse as opaque MCP**; no core semantics |
| Weather | (a) native builtin tool via Open-Meteo (no API key, deterministic JSON, local-first friendly); (b) OpenWeatherMap (needs key + quota); (c) wttr.in scrape (fragile, ToS risk); (d) weather MCP server in the skills repo (adds a process for one GET) | **Build minimal native `weather` builtin (Open-Meteo) in Phase 2**, mirroring `webfetch` conventions (host allowlist/SSRF guards, config flag). OpenWeatherMap remains config-selectable if keyed data is preferred. wttr.in rejected |
| Conflict detection | No OSS worth embedding (overlaps are trivial interval math; travel-time needs no service in v1) | **Build** tiny pure functions (table-driven tested) |
| Trigger | systemd timer / cron | **Reject** — breaks the one-binary rule and injects external process lifecycle; internal tick is the minimum viable wake-up |

## 4. Destination decision (architecture boundary)

- **Core = generic orchestration only:** tick → configured watch definitions → opaque tool
  call → declarative field extraction (config-driven dotted-path mapping, no provider names,
  no tool-name allowlists in code) → lead-time math → conflict math → reminder materialization.
- **Calendar:** entirely in the MCP server (external). Core never knows what a calendar tool
  means; a *configured watch* names an MCP server + tool + arg template + result field map.
  Renaming the MCP tool or changing its schema breaks the *config*, not core behavior — pinned
  by a rename-regression test (rename the tool without changing schema/results ⇒ behavior
  preserved; no replay after an attempted tool).
- **Weather:** native builtin tool (provider-neutral `WeatherProvider` interface), same
  destination class as `webfetch`/`websearch`.
- **Delivery:** Discord via the existing sender registry + `sendmsg` destination resolution.
  No new gateway code.
- **Self-improvement:** observations are auto-recorded; any *behavioral* change (lead-time
  defaults, phrasing, judge rubric) follows the approved self-improvement loop: observe →
  propose (diff + evidence) → human approval → apply + verify-live + rollback. Numeric
  preferences may auto-apply only within config-declared bounds, opt-in (§11).

## 5. Component overview

New package `internal/proactive` (beside `internal/reminder`, reusing its conventions):

```mermaid
flowchart LR
  subgraph famclaw["famclaw binary (single process)"]
    CFG[config.proactive] --> ENG
    TICK[WatchEngine tick 5m<br/>lifetime-ctx rooted] --> ENG
    ENG --> SCAN[EventScanner<br/>opaque MCP call + config field map]
    SCAN -->|mcp__server__tool| MCPP[internal/mcp Pool]
    MCPP --> GCAL[(calendar MCP<br/>external stdio server)]
    ENG --> WX[WeatherProvider<br/>native builtin iface]
    ENG --> CONFLICT[ConflictDetector<br/>pure interval+buffer math]
    ENG --> JUDGE[WorthSharingGate<br/>optional LLM judge, single/quorum]
    ENG --> LEDGER[(watch_occurrences<br/>UNIQUE claim)]
    ENG -->|materialize| REM[(reminders<br/>existing hardened path)]
    REM --> DISP[reminder.Dispatcher +<br/>sendmsg.ResolveDestination]
    DISP --> DISC[Discord sender]
    QUIET[QuietHours gate] --> REM
    PREFS[(proactive_prefs<br/>per-user overrides)] --> ENG
    FB[(reminder_feedback)] -.signals.-> LEARN[Phase 4: propose→approve]
  end
```

**Components:**

1. **WatchEngine** — goroutine started in `main.go` from the server-lifetime context; tick
   interval config (default 5m); per tick: evaluate each enabled watch → scan window → for
   each event compute lead-time instants (`start − lead`) → apply per-user prefs → claim →
   judge (if enabled) → enrich (weather) → conflict-check → materialize due reminders.
   Injectable clock (`SetClock`) for tests.
2. **EventScanner** — calls the configured MCP tool with a config arg-template (time-window
   params); parses the tool result via a declarative `extract` field map (dotted paths:
   events array, id, start, end, title, location). Relevance filter: only events with a start
   time in `(now, now+scan_window]`.
3. **WeatherProvider** — interface `Forecast(ctx, location, at) (Weather, error)`; native
   Open-Meteo implementation (geocode → hourly forecast → severity classification
   none/watch/risk from config thresholds + provider alert flags). Missing location or API
   failure ⇒ the reminder still sends **without** the weather line (honest degradation, never
   fabricate).
4. **ConflictDetector** — pure functions: (a) overlap: two events with intersecting
   `[start,end)`; (b) travel buffer: consecutive events with different locations closer than
   `travel_buffer`; (c) weather risk: event start within a severity≥threshold window.
   Emits annotations attached to the reminder message, not separate messages (avoid spam).
5. **WorthSharingGate** (§9) — optional LLM judgment stage before materialization.
6. **QuietHours gate** — if a lead instant falls in quiet hours (household window, or the
   user's override), the materialized reminder's `due_at` is deferred to quiet-hours end (or
   dropped with a ledger row if configured); deferral is recorded, never silent.
7. **Ledger + feedback** — `watch_occurrences` (claim/idempotency, mirrors `occurrences`) and
   `reminder_feedback` (§11). Truthful states only:
   `pending|fired|delivered|undelivered|missed|deferred|skipped(reason)` — `occurrence.state`
   never conflates "fired" with "delivered" (delivery truth lives in
   `reminders.delivery_state`).

## 6. Data flow

```mermaid
sequenceDiagram
  participant T as WatchEngine (tick)
  participant P as proactive_prefs
  participant S as Store (watch_occurrences)
  participant M as MCP Pool (calendar)
  participant J as WorthSharingGate
  participant W as WeatherProvider
  participant R as reminder pipeline
  participant D as Discord
  T->>M: CallTool(configured events tool, window args)
  M-->>T: events (structured)
  T->>T: extract via config field map → [Event{start,end,title,loc}]
  loop each event × each configured lead
    T->>P: resolve effective prefs for audience user
    alt user enabled
      T->>S: claim UNIQUE(watch, event_key, lead)
      alt claimed
        T->>J: worth-sharing judgment (if enabled)
        alt share
          opt lead instant ≤ now (or deferred-out-of-quiet-hours)
            T->>W: forecast(location, start) (Phase 2)
            T->>T: conflict annotations (Phase 3)
            T->>R: materialize reminders row (due_at=lead instant)
            R->>D: Dispatcher → sendmsg.ResolveDestination → send
            R-->>S: link reminder_id; delivery truth via reminders.delivery_state
          end
        else skip
          T->>S: state=skipped(reason=judge_skip|judge_unavailable|user_disabled)
        end
      else duplicate claim
        T->>T: skip (no double-fire)
      end
    end
  end
```

`event_key = sha256(scope || 0x00 || provider_event_id || 0x00 || normalized_start)` —
components are NUL-delimited so no `(scope, id, start)` triple can collide with another via
delimiter-free concatenation (a collision would silently suppress a legitimate reminder
through the `UNIQUE(watch, event_key, lead)` claim). Stable across scans, restart-safe.

## 7. Configuration schema (household YAML)

```yaml
proactive:
  enabled: false            # opt-in; default off
  scan_interval: 5m
  quiet_hours:
    start: "22:00"          # household-local
    end: "07:00"
    defer_to_end: true      # else drop with ledger row
  watches:
    - name: family-calendar
      enabled: true
      kind: calendar                     # kind selects the extraction contract, not a provider
      mcp_server: gcal                   # key in skills.mcp_servers (opaque)
      events_tool: list-events           # config-declared name; core stays routing-neutral
      events_args:                       # arg template; {start}/{end} substituted (RFC3339)
        timeMin: "{start}"
        timeMax: "{end}"
      scan_window: 48h
      calendars: []                      # empty = whatever the server returns
      extract:
        events_path: events
        id_path: id
        start_path: start.dateTime
        end_path: end.dateTime
        title_path: summary
        location_path: location
      leads: [30m, 60m, 24h]             # per-watch lead times
      audience:
        mode: channel                    # channel | users
        target: "discord:#family"        # resolved via sendmsg conventions
      conflict:
        overlap: true
        travel_buffer: 15m
      weather:
        enabled: false                   # Phase 2
        min_severity: watch              # none|watch|risk thresholds
      worth_sharing:                     # §9
        enabled: false
        mode: single                     # single | quorum
        quorum: 2                        # required votes when mode=quorum
        timeout: 30s
        models: []                       # empty = default llm client; names select configured models
  # Optional per-user defaults (parent convenience for onboarding family; Phase 2).
  # Usernames are placeholders. Chat/NL edits thereafter win.
  defaults:
    sam: {leads: [30m, 1h], weather: true}
    alex: {leads: [1h], weather: false, quiet_hours: {start: "21:00", end: "08:00"}}
```

Validation follows `config.Validate` conventions (new `ProactiveConfig` section,
`ValidateProactive`: leads parseable, quiet-hours well-formed, extract paths non-empty,
`mcp_server` exists in `skills.mcp_servers`, `quorum ≤ len(models)` when `models` is
non-empty, and `quorum == 1` when `models` is empty (default single llm client)).

## 8. Interfaces & contracts (Go sketches)

```go
// internal/proactive
type Event struct{ ID, Title, Location string; Start, End time.Time }

type EventSource interface {
    Scan(ctx context.Context, window timeRange) ([]Event, error)
}
type WeatherProvider interface {
    Forecast(ctx context.Context, location string, at time.Time) (Weather, error)
}
type ClaimStore interface { // implemented by *store.DB
    ClaimOccurrence(ctx context.Context, o WatchOccurrence) (bool, error) // UNIQUE guard
}
type ReminderSink interface { // implemented by the existing reminder pipeline
    Materialize(ctx context.Context, r *store.Reminder) error
}
type Judge interface {
    Decide(ctx context.Context, in JudgmentInput) (Decision, error) // {share, reason, confidence}
}
```

The MCP call path reuses the `internal/mcp` Pool with a **read-only, background** call budget
(per-scan timeout, e.g. 20s; failures recorded as `scan_error` in logs + diag, the watch is
skipped this tick — never crash the tick). Diagnostics integration reuses the existing MCP-call
recording so proactive scans are visible in the diag report.

## 9. Worth-sharing judgment gate (multi-model aware)

Optional stage between claim and materialize: an LLM judgment decides *is this worth
proactively sharing with this audience?*

- **Gate:** enabled per-watch (`worth_sharing.enabled`, default off = send everything). Uses
  the existing `internal/llm` client — no new dependency, no provider semantics (the judge
  sees only extracted event fields + the audience's preference note, never MCP internals).
- **Multi-model:**
  - `mode: single` — the configured model decides (default);
  - `mode: quorum` — N configured models each vote share/skip; a configurable majority
    (e.g. 2-of-3) is required to send. A model timeout/error counts as "abstain"; abstentions
    never force a send (fail-closed toward not-spamming), and the ledger records
    `skipped(reason=judge_unavailable)` so it stays visible, never silent.
- **Inputs:** event summary + time + location + conflict annotations + per-audience
  preference note (from `proactive_prefs.worth_sharing_pref`, optionally seeded from
  `usermemory`/familystate — existing stores, read-only). **Output contract:** strict JSON
  `{share: bool, reason: string, confidence: float}` parsed deterministically; unparseable
  output = abstain (logged).
- **Cost control:** judgment runs only for events that actually crossed a lead instant (a few
  per day, not per scan); bounded timeout per judgment; results cached per `event_key` so
  repeat scans never re-judge the same event.
- **Boundary:** this is generic core orchestration (a policy-style gate on *outbound
  proactive* messages), not external-integration semantics. It never gates *inbound* user
  messages — those keep the existing policy pipeline unchanged.
- **Ledger honesty:** every judgment outcome is recorded on the occurrence
  (`judged_share` / `judged_skip(reason, model_set, confidence)`); the feedback loop (§11)
  can tune this later.

## 10. Per-user configurability

Household YAML provides defaults; each family member can configure their own knobs.

### Preference store

```sql
CREATE TABLE IF NOT EXISTS proactive_prefs (
  user_name   TEXT NOT NULL,
  watch_name  TEXT NOT NULL DEFAULT '*',  -- '*' = all watches; specific watch overrides
  enabled              INTEGER NOT NULL DEFAULT 1,
  leads                TEXT NOT NULL DEFAULT '',   -- CSV override, e.g. "30m,24h"; '' = inherit
  quiet_hours_start    TEXT NOT NULL DEFAULT '',   -- '' = inherit household
  quiet_hours_end      TEXT NOT NULL DEFAULT '',
  weather_enabled      INTEGER NOT NULL DEFAULT -1, -- -1 inherit, 0 off, 1 on
  worth_sharing_pref   TEXT NOT NULL DEFAULT '',   -- free-text audience note fed to the judge
  feedback_reactions   INTEGER NOT NULL DEFAULT -1,
  updated_at           TEXT NOT NULL,
  PRIMARY KEY (user_name, watch_name)
);
```

**Precedence:** household YAML defaults → per-user row → per-watch row. Household *hard*
knobs (enabled, watch list, MCP wiring, quorum mode, scan cadence) stay YAML/parent-only;
personal knobs (enabled, leads, quiet hours, weather, feedback surface, worth-sharing note)
are user-settable.

### Configuration surfaces

1. **Natural language — just ask FamClaw** (primary): no command syntax. "Turn off weather
   reminders", "remind me an hour before instead", "don't ping me before 7am", "only remind me
   about school and health stuff" — the agent handles these in an ordinary chat turn and calls
   new builtin tools `builtin__set_prefs` / `builtin__list_prefs` (described like
   `builtin__add_reminder`), writing `proactive_prefs` **only for the session-resolved user**.
   The tool takes no user argument, so a message can never spoof another user's row. The
   policy gate applies like any tool call; Rego pins both tools to all roles for self-scoped
   writes (a child tunes their own prefs, cannot touch anyone else's). The agent echoes the
   change in its reply ("Done — weather reminders are off for you") as the visible confirm
   loop; misinterpretation risk is handled by clear tool descriptions + the echo, not a
   deterministic command parser.
2. **Web UI** (parent/household view, Phase 2): extend the settings surface with a per-user
   prefs table (read-all, edit-any — parent-gated session, mirroring existing `/api/settings`
   auth). Household YAML knobs shown read-only.
3. **Delivery targets** are already per-user via `audience.mode: users` +
   `sendmsg.ResolveDestination`. A user who opts out gets no materialized reminder; the claim
   is recorded `skipped(reason=user_disabled)` — visible in the ledger, not silently dropped.

### YAML defaults seeding

The optional `proactive.defaults` block seeds `proactive_prefs` on first boot
(migration-marker-guarded, exactly-once); chat/NL edits thereafter win.

## 11. Feedback & self-improvement

### Capture

- **Reaction ratings** on the reminder message (Discord): 👍 = helpful, 👎 = not helpful,
  ❌ = inaccurate/wrong. The bot listens for reactions on its own proactive message IDs.
- **Natural-language feedback**: "that reminder was not helpful", "snooze this 30 minutes"
  flow through the existing chat pipeline; the agent calls `builtin__report_feedback`
  (signal + optional note) or the snooze tool. Identity comes from the session, not message
  content.
- Optional web surface later (`/api/proactive/feedback`) for household review.

### Storage

`reminder_feedback`: `reminder_id`, `event_key`, `user_name`, `signal`
(`good|bad|inaccurate|snoozed|dismissed`), `note`, `created_at`, with
`UNIQUE(reminder_id, user_name, signal)` enforced in the migration so repeated reactions or
repeated NL feedback upsert the latest note rather than duplicating rows (duplicates would
skew the weekly digest and Phase-4 auto-tuning evidence). One row per
(user, reminder, signal-type); truthful — never infers sentiment where none was given.

### Improvement loop (bounded)

- **Auto (in-bounds, opt-in):** per-audience numeric preference tuning within declared bounds
  — e.g. sustained ❌ on weather lines → disable weather enrichment *for that user*; sustained
  👍 on the 24h lead only → prefer the 24h lead *for that user*. Bounds are config-declared
  (`auto_tune.max_shift_per_week`, whitelist of tunables); every auto-change is logged with
  evidence and revertable in one step. Auto-tuning never touches another user's prefs or
  household defaults.
- **Propose→approve (everything else):** lead-time retuning beyond bounds, phrasing changes,
  judge prompt/rubric changes → surfaced to the parent via the existing approval surface,
  applied only on approval + verified live, with rollback.
- **Nothing self-modifies core code** — feedback tunes config-level knobs and gate inputs only.

### Metrics (truthful ledger)

Weekly "proactive digest": sent / acknowledged / rated-good / rated-bad / snoozed /
skipped-by-judge counts per watch. A 👎-heavy watch is visible, not buried.

## 12. File structure (planned)

| File | Change |
|---|---|
| `internal/proactive/engine.go`, `scan.go`, `judge.go`, `weather.go`, `conflict.go`, `quiet.go`, `prefs.go` | New package |
| `internal/proactive/*_test.go` | Table-driven tests, injectable clock, fake MCP + fake weather + fake judge |
| `internal/store/db.go` (+`proactive.go`) | `watch_occurrences`, `reminder_feedback`, `proactive_prefs` tables + claim queries (`IF NOT EXISTS` convention) |
| `internal/config/config.go` | `ProactiveConfig` section + validation |
| `cmd/famclaw/main.go` | Wire engine on the server-lifetime context (mirror reminder-scheduler wiring) |
| `internal/weather/` (Phase 2) | Native Open-Meteo builtin tool + provider iface |
| Builtin tools (Phase 1/2) | `builtin__set_prefs`, `builtin__list_prefs`, `builtin__report_feedback` + Rego role pins |
| README | Status/structure update per README rule (after each phase lands) |

## 13. Phased implementation plan

- **Phase 1 — basic reminders + user prefs:** config section, `watch_occurrences` +
  `proactive_prefs` store, WatchEngine tick + MCP scan + field-map extraction, lead-time
  claim, quiet-hours defer, materialize→Discord delivery, diag visibility,
  `builtin__set_prefs`/`list_prefs`, rename-regression + no-double-fire + quiet-hours +
  self-scope tests. (~1.5–2 wks)
- **Phase 2 — weather-aware + feedback capture:** `internal/weather` native Open-Meteo tool +
  `WeatherProvider` iface, location resolution from the extracted location path, honest
  degradation when location/API is missing, severity thresholds in reminder text; reaction
  ratings + `builtin__report_feedback` + `reminder_feedback` storage; natural-language
  snooze; web per-user prefs view; YAML `defaults` block. (~1 wk)
- **Phase 3 — conflict detection:** overlap + travel-buffer + weather-risk annotation logic
  (pure, table-driven), annotation format in the reminder message, per-watch toggles;
  `WorthSharingGate` (single mode first, quorum after). (~1 wk)
- **Phase 4 — self-improvement:** feedback signals → bounded per-user auto-tuning (opt-in,
  logged, revertable) → propose→approve loop for everything beyond bounds → weekly proactive
  digest. Gated on the standing self-improvement decision (currently held for the household);
  core never self-modifies. (~1.5 wks)

Each phase: separate PR; `CGO_ENABLED=0 go build/vet/test ./...` + `opa test` + `make cross`
green; README updated.

## 14. Trade-offs considered

1. **Trigger:** systemd timer/cron rejected (one-binary rule, external lifecycle, config
   drift). A dedicated internal tick was chosen over piggybacking the 30s reminder poll (an
   MCP call every 30s is wasteful; 5m is the minimum viable cadence and configurable).
2. **Extraction:** declarative config field-map (chosen) vs. LLM-mediated parsing per scan
   (rejected for v1: every-5-min model calls are costly/non-deterministic, and they make
   rename-regression testing harder) vs. hardcoding calendar result shapes in core
   (**forbidden** by the architecture boundary). The config map keeps core provider-neutral:
   a rename or schema change is a config edit with a loud failure (`scan_error`), pinned by
   the rename-regression test.
3. **Delivery:** materialize existing `reminders` rows (chosen — bounded retry, undelivered
   store, Fallback, truthful state for free) vs. a bespoke proactive sender (rejected:
   duplicates hardened machinery).
4. **Settings UX:** natural language via agent tools (chosen — consistent with the product,
   no command parser to maintain, identity from session) vs. `!command` syntax (rejected:
   duplicate surface, spoofable parsing). Reaction ratings remain as the low-effort feedback
   alternative.
5. **Snooze/dismiss v1:** natural language ("snooze this 30 minutes") via the chat pipeline →
   agent tool, Phase 2; Discord button interactions deferred (gateway interaction plumbing is
   a larger surface).
6. **Per-user calendars:** v1 supports the deployed shared service-account scope (one
   calendar set). Per-principal calendars need provider access work — explicitly out of
   scope; config `calendars: []` leaves room.

## 15. Risks & open questions

1. **MCP result shape drift** — structured responses are stable but not contractually
   versioned; field-map failure must be loud (`scan_error` + diag), and a startup schema probe
   (one probe call validating the extract paths resolve) should warn at boot.
2. **Timezones** — events carry `dateTime` with offsets; all instants stored UTC; quiet hours
   use household-local time. DST semantics inherited from the recurring-reminder work
   (gap→transition instant, overlap→earlier instant).
3. **Recurring events** — no RRULE expansion needed in core: the MCP window query already
   returns materialized occurrences. Good boundary fit.
4. **Spam control** — multiple leads per event × multiple watches could stack messages; v1
   rule: one message per (event, lead); conflict annotations merge into the same message.
   Digest mode may follow.
5. **Open questions for Captain:**
   (a) weather provider confirmation: native Open-Meteo vs keyed OpenWeatherMap vs weather
   MCP in the skills repo;
   (b) audience default — household channel vs per-user DMs (Telegram-initiability applies to
   DMs);
   (c) Phase-4 auto-apply bounds for lead-time learning (held decision);
   (d) scan cadence default 5m acceptable?
   (e) quorum voting cost: is 2-of-3 acceptable latency/cost on the locally configured
   models for a handful of daily judgments, or should `quorum` be parent-only?
   (f) confirm reaction-based rating (👍/👎/❌) as the v1 feedback surface;
   (g) should children's pref changes be silent, or ack'd to parents? Proposal: silent
   self-scoped changes, visible in the parent web view and the weekly digest.