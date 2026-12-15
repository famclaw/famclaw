# Changelog

All notable changes to FamClaw are documented in this file.
Format follows [Keep a Changelog](https://keepachangelog.com/).
## Unreleased

### Added
- **Self-diagnostics: MCP call tracing, tool health, and redacted log capture.** Every MCP tool-call outcome is recorded in a bounded in-memory ring buffer and surfaced as per-server tool health (status, call/failure counts, last error), and log lines are captured into a ring with pattern-based secret redaction (URLs, emails, vendor token shapes incl. AWS access keys, bearer/basic values, and secret `key=value` pairs). Parents see the picture on the session-gated dashboard at `/diagnostics.html` and JSON at `/api/diagnostics`, and via the parent-only chat tool `builtin__diag_report`, which ships only internally generated text (health counts, error classes, plain-language explanations for timeout, connection refused, TLS, auth, rate-limit, sandbox-blocked failures) — raw MCP error details and captured log lines never take the chat path (a chat result is sent to the configured LLM provider, and pattern-based redaction cannot guarantee safety for unrecognized shapes) and stay on the session-gated web surface only. (#478)
- **MCP stdio health diagnostics (DEP-145).** The session-protected `/api/mcp` endpoint reports per-server lifecycle (`started` / `failed` / `pending`), the failure error text, and — for stdio servers — a bounded child-stderr tail, so a "transport closed during initialize" crash is diagnosable from the UI instead of only the boot log. Stdio children's stderr is now captured (ring buffer, concurrency-safe; stdout remains the only protocol stream). Provider-neutral: no provider or domain semantics live in core — provider-specific integration tests and policies belong in the connector deploy repos (see the MCP integration boundary gate).
- **Outbound provenance gate: claims must map to real tool receipts.** A final answer that asserts a result now has to be backed by a real `tool_ok` recorded in the turn: when the model stops and every requested tool interaction was denied, skipped, pending, failed, or uncertain, a language-neutral disclosure ("No tool call completed successfully this turn…") is prepended ahead of the per-tool outcome warning. Subagent final narration obeys the same single rule through one shared `receipt.ClaimLedger` (success flags only — no tool names, semantics, or provider logic), so a subagent that failed or invented a tool cannot narrate an unverified result to the parent. Purely conversational turns and any turn with at least one real tool_ok pass unflagged. (#463)
- **Per-turn capability manifest lists available and explicitly unavailable tools.** Every system prompt that offers tools now states the available set (MCP names as reported by the pool + offered builtin tools) and names builtin registry tools that are not offered this session as "Explicitly unavailable this session", so the model cannot invent tools or claim access it does not have. MCP identities stay opaque (not-configured MCP tools are covered by the closed-set statement, not a name list) and a renamed MCP tool flows through verbatim by its current pool-reported name. (#462)

### Fixed
- **Discord file attachments: markdown uploads accepted, files land in the conversation sandbox.** Sending a `.md` document on Discord was rejected outright ("unsupported MIME type: text/markdown" — the type was missing from the MIME map), and every accepted file attachment was written to the sandbox *base* directory, outside the `conversations/<gateway>/<identity>` partition the agent's `file_*` tools are confined to — so the "Saved attachment: X" note pointed at a path the model could not read. File attachments now resolve through `internal/sandboxpath` (the new single source of truth for the partition layout, shared with the agent's `file_*` confinement) and land where the model can open them. `text/markdown`/`text/x-markdown` (`.md`, `.markdown`), `text/html`, `text/csv`, and `application/json` join the accepted MIME set; unknown types still fail closed.
- **Unverified-result disclosure points at the answer it guards.** The outbound provenance note is prepended ahead of the final answer in both the parent tool loop and the subagent narration, but read "described above"; it now reads "described below" so the disclosure references the unverified result that follows it.
- **Public `/api/health` no longer leaks MCP server details.** The unauthenticated health endpoint previously exposed per-server MCP state (names, transports, error strings, child stderr tails) and the boot skip list. It now returns aggregate counts only (`total` / `started` / `failed` / `pending` / `healthy`); per-server detail — including the skip list — lives on the session-protected `/api/mcp`. `Pool.Health()` redacts both child stderr tails and per-server error strings as defense in depth.

### Tests
- **Butler gate slice 3 acceptance tests (architecture-gate proof).** Two new real `Agent.Chat` tests pin the gate end to end: `TestButlerGate_RenamedMCPPreservesBehavior_RealChat` proves a renamed external MCP tool with unchanged schema/results preserves behavior and that the per-turn manifest advertises the current pool-reported name (never the pre-rename name), with identical behavior for a calendar-domain fixture and an opaque fixture; `TestButlerGate_RecoverySemantics_RealChat` proves the one-time reconsideration does not force a different data source, does not replay an attempted action (success, error, or uncertain mutation), and does not discard execution outcomes. Both fail under the rejected PR438 approach (calendar-domain keying / automatic second pipeline) and pass on the generic fix; no English intents or provider semantics are encoded in core. (#462)
- **Failed-tool answer-reliability regression (Dec 8 incident shape).** Table-driven real `Agent.Chat` and tool-loop tests pin the attempted-but-failed shape: a read-only opaque MCP tool that failed (or left an uncertain outcome) must deliver a definitive result-bearing answer only with the per-tool outcome warning and the unverified disclosure — never bare — with no replay and no automatic second pipeline run; a successful tool still delivers its answer unchanged; and renaming the opaque tool (unchanged schema/results) preserves identical gate behavior. No calendar, provider, or domain semantics live in core.

## [0.17.0] - 2026-12-15

### Added
- **MCP boot-time responsiveness probing (#465, #467):** Probes configured MCP servers at startup within the integration boundary so dead or slow servers surface early.
- **Recurring RRULE reminders (#474):** Full RRULE recurrence engine, tick integration, tool + web API, and honest ledger tracking.
- **Self-diagnostics (#478, #480, #481):** In-chat self-diagnostics covering MCP call tracing, tool health, redacted log capture, and sanitized server/tool reporting.
- **Cross-turn repeat guard (#487):** Detects and blocks stale duplicate assistant re-emissions across turns.

### Fixed
- **0-tool-call fabricated confirmation guard (#488):** Blocks ungrounded mutation confirmations when zero tool calls ran, with bounded re-prompting, honest disclosure, and lazy prompt-snapshot building.
- **Per-skill MCP credential forwarding (#486):** Passes explicitly configured `skills.credentials.<server>` tokens to stdio MCP children while keeping inherited host secrets blocked.
- **Provenance & receipt hardening (#482, #483):** Binds outbound provenance gates to returned tool evidence, fails closed on unreadable replay state, and stops persisting raw mutation arguments.
- **MCP, provider & web fixes (#468, #469, #470, #471, #472, #473, #475, #479, #484):** Preserved MCP tool routes across config reload, reflected runtime skill mutations in prompt inventory, fixed Discord markdown attachment sandboxing, stabilized web conversation IDs across WS reconnects, hardened `update.sh` BSD `sha256sum` + system LaunchDaemon support, and surfaced typed provider/MCP discovery failures.

### Dependencies
- Bumped Go minor/patch dependencies (#485).

## v0.16.0 — 2026-12-05

### Added
- **Cross-turn mutation receipts for calendar tools.** FamClaw now records a provider-neutral, deterministic receipt (SHA-256 fingerprint of `user:conversation:tool:canonical_args`) each time a state-mutating tool call (for example, adding a calendar event) is attempted, with an actual outcome of `confirmed` / `failed` / `unknown`. A scoped, conversation-bound receipt store suppresses re-execution of an already-recorded mutation on a later turn (disposition `skipped`), so a re-sent request does not create a duplicate calendar change. Read-only tools are excluded, a nil store is a no-op, and receipts are never shared across users or replayed. (#457)
- **Role-scoped installed-skill visibility.** The installed-skill inventory is now filtered to the skills permitted for the household role before any per-role agent is constructed, so a restricted skill is never surfaced to a role that should not see it while authorized/unrestricted roles keep the full permitted inventory. The runtime role gate and `IsEnabledFor` share one pure check so they cannot diverge. (#450)
- **Configured MCP tools advertised in the prompt.** The system-prompt capabilities section now names the role-offered MCP tools and steers the model to call them directly rather than claim it lacks them or delegate to a research subagent; `spawn_agent`'s hint and description state a subagent is not for a tool you are already offered. Behavioral guardrails are retained even in MCP-only deployments. (#452)

### Changed
- **Child web approval now reports saved vs delivered vs failed.** `requestApproval` distinguishes the outcome of the parent notification: `delivered` (parent reached), `notification_failed` (stored but gateway error), `store_error` (DB upsert failed). The chat no longer blocks on the gateway: the assistant message streams immediately and a follow-up `approval_delivery` WebSocket event carries the true outcome, which the UI appends to the matching approval bubble (keyed by a unique server-generated approval id). Delivery is idempotent — a repeat request recovers a missed notification without duplicating a delivered one. (#451)
- **Tool-loop and subagent failure reporting is now specific and actionable.** The end-of-turn warning names each failed/uncertain tool instead of a generic "another reported a failure"; the iteration-cap note lists the exact tools that never ran; a subagent turn cap returns a truthful partial summary naming the tools it called; and an uncertain subagent MCP outcome names the specific tool. (#454)
- **Architecture boundary documented.** `AGENTS.md` now states that external integrations belong in MCP/skill servers: no tool-name allowlists, intent classifiers, or provider/date semantics in core; passing tests do not approve moving integration semantics into core.

### Fixed
- **Tool reconsideration no longer forces public search.** When a model answer claims inability and no tool was attempted this turn, the bounded re-prompt now points at the tools actually offered instead of forcing a public web search. The model may still choose `web_search` when it is offered; the core does not guarantee or forbid a specific source. After ANY recorded execution outcome (success, error, uncertain, skipped, pending, or denied) the outcome is preserved and no automatic second pipeline run occurs.
- **MCP tools stay routing-neutral in core.** Real `Agent.Chat` regression tests cover renamed external MCP tools (domain request text is fixture data only), the source-neutral reconsideration, and no automatic replay after an attempted tool.
- **Uncertain MCP receipts preserve tool identity.** `toolCallError` now carries the tool and server name so error attribution survives transport loss (the private cause text is never formatted into the user-facing error). Concurrency and lost-response tests confirm N parallel calls to distinct in-process servers each return their own correctly-attributed result, and that a dropped reply yields a tool error (never a fake success) with the handler not replayed. (#453)
- **Installed-skill inventory loads from `~` home paths.** A leading `~` / `~/...` in `skills.dir` is now resolved to the real home directory at config load (absolute, relative, mid-string tilde, and `~user` aliases are left untouched, and the input is returned unchanged when the home cannot be determined), so installed skills are no longer silently missing from the inventory. (#455)

### Dependencies
- Updated Go dependencies: `github.com/mark3labs/mcp-go` 1.5.0 → 1.6.0 and `golang.org/x/net` 0.62.0 → 0.63.0 (#444); `github.com/open-policy-agent/opa` 1.22.4 → 1.23.0 and `modernc.org/sqlite` 1.62.0 → 1.63.0 (#446).
- Updated release CI tooling: `sigstore/cosign-installer` 4.1.3 → 4.1.4 and `anchore/sbom-action/download-syft` 0.24.3 → 0.24.4 (#447).

### Testing
- Added regression coverage: file-tool empty-string role cases for `FileWriteTool` and `FileStatTool` (#448), table-driven tests for `internal/todo` (#449), and offline browser destination-policy tests proving the host gate rejects before any network request (#456).

## v0.15.0 — 2026-11-17

### Added
- **Android control:** an MCP server supports policy-gated phone control and a vision pipeline. (#417)
- **Shared family information:** tools can share and list family facts, and a shared task store records named owners. (#421, #420)
- **Web fetch policy:** configurable URL allowlist and denylist modes include a kid-safe default. (#423)
- **Operator guides:** Linux installation, capability views, and household backup procedures are documented. (#422)

### Changed
- **Tool outcomes:** MCP errors and uncertain outcomes are reported distinctly, with conservative handling of retries and potentially changed effects. (#431)
- **Identity and access:** session principals, role and cohort handling, promotion limits, and parent-only family-state mutation checks are strengthened. (#429, #432)

### Fixed
- **MCP reload:** report a busy retirement or startup accurately, preserving lifecycle fencing and allowing a later retry. (#431)
- **Search and reminders:** recover stale-search refusals, report missing delivery senders, and preserve truthful terminal reminder status. (#424, #419, #428)
- **Web shutdown:** prevent a background-work synchronization race. (#427)

### Dependencies
- Updated Go dependencies and the release workflow's cosign installer. (#418, #425, #434, #435, #433)

## v0.14.2 — 2026-10-21

### Fixed
- **First-boot wizard 403.** On a fresh install with no users in config, the PIN bootstrap session could not save settings: the new parent-role gate (`protectParent`) on `/api/settings` had no parent entry to resolve yet, so the wizard's own settings save got 403 and first boot was stuck. The PIN/unlock bootstrap now seeds a placeholder parent entry (under the config lock, read and write in one acquisition) so the gate passes, and the wizard's settings save overwrites it with the real user list. Hotfix for v0.14.1. (#413, #414)

## v0.14.1 — 2026-10-21

### Added
- **Conversation keyword search (`search_conversations`).** A new built-in tool gives the agent Tier-1 FTS5 keyword recall over stored conversation messages: an idempotent external-content FTS5 index (`messages_fts`) over the `messages` table with porter unicode61 tokenization, BM25 ranking and snippet highlights, kept in lockstep by insert/update/delete sync triggers, and a one-shot rebuild backfill guarded by a `sqlite_master` pre-check so repeated opens never re-scan the corpus. Queries are scoped to the requesting user server-side, accept optional date-range bounds, clamp `max_results` to [1,25], support quoted phrases, and degrade malformed FTS5 queries to an empty result instead of surfacing FTS5 syntax errors. Results carry message id, snippet and metadata only — message content is never returned. Tier 2 (embeddings / semantic recall) is intentionally out of scope. (#411)

### Changed
- **macOS builds are developers-only; install them from the terminal (#214).** The project holds no Apple Developer ID and does not plan to buy one, so darwin release binaries stay ad-hoc-signed and un-notarized: a browser-downloaded macOS binary is blocked by Gatekeeper and is **not** a supported end-user install path — end users get the Raspberry Pi SD image. The documented macOS path is now a terminal install: the new `docs/MACOS.md` explains why each step is needed (`curl` instead of a browser to dodge the quarantine attribute, `xattr -c` + `codesign -f -s -` after any manual copy to restore a valid local signature — the cause of the in-place-copy `Killed: 9`), and `scripts/install-macos-dev.sh` (published as a release asset) automates it: architecture detection, download, `checksums.txt` verification, quarantine clear, ad-hoc re-sign, install. Every GitHub release body now opens with a header saying macOS builds are developers-only and giving the terminal remedy before the changelog (`release.header` in `.goreleaser.yaml`), and the old right-click → Open guidance in `README.md`, `docs/RELEASE.md`, `docs/TROUBLESHOOTING.md` and the signing script has been replaced by the terminal path. Raspberry Pi SD images and Linux binaries are unaffected; `scripts/update.sh` never used the browser path.
- **Family-state page refreshed to match the dashboard design (#410).** The parent family-state page now uses the dashboard's design tokens: gradient header, card layout, indigo palette and rounded inputs/buttons. No behavior change — same fetch paths and methods, same grid-based forms, same DOM helpers and error surfaces.

### Fixed
- **Web-search SearXNG endpoint now actually reaches the configured backend (#409).** The SearXNG provider built its HTTP request options without the configured endpoint, so `web_search` never reached the configured SearXNG instance even when one was healthy. The endpoint is now wired into the provider's `Options`.

### Dependencies
- Bumped `goreleaser/goreleaser-action` from 7.2.3 to 7.3.0. (#408)

## v0.14.0 — 2026-10-17

### Added
- **The assistant can send files back to users on Discord.** A new built-in tool, `send_file`, delivers a file from the current conversation's workspace into the user's own chat (group channel or DM). This closes the outbound half of the file story: inbound attachments have always landed in the per-conversation sandbox, but `gateway.Reply` carried text only, so a file the assistant produced (via `file_write` or an MCP tool) could never reach the user. The tool confines the path to the conversation sandbox (sharing the exact containment rule of `file_read`), caps delivery at 25 MiB (Discord's default bot upload limit), rejects non-regular files and separator-bearing filenames, times out a stuck gateway after 30 s, and audit-logs every delivery (path, name, size, caption — never content). OPA `tool_policy` pins the allow for both roles (the file goes to the requester's own channel; there is no cross-user targeting), and on gateways without a file sender the tool fails honestly with "file delivery is not available on this gateway yet".
- **MCP servers accept per-server environment variables.** `MCPServerConfig` gains an optional `env` field (list of `KEY=VALUE` strings) passed to the child process environment when spawning a stdio MCP server. Blocked keys (e.g. `PATH`, `HOME`, `FAMCLAW_CONFIG`) are rejected at validation time so a config file cannot override the host's runtime environment. (#405)
- **First-party WASM skill runtime.** A new `wasmskill` package loads and executes first-party skills compiled to WebAssembly, giving the agent a sandboxed native extension point without a Go plugin ABI. (#402)
- **Pluggable web-search providers.** `web_search` now resolves its backend through a provider registry: SearXNG (default) and Tavily. The active provider is selected from config; an unreachable or misconfigured provider is reported honestly at startup instead of silently falling back.

### Changed
- **CI runs live browser-fallback integration tests.** The integration job now spins up a pinned Playwright service container and runs the browser-fallback test suite (empty-render, host-gate) on merge-queue runs with a 300-second timeout. Fail-fast if the service cannot initialize. (#403)

### Fixed
- **An undelivered reminder is never silently lost (follow-up to #332).** A reminder whose delivery keeps failing is no longer dropped when its bounded retries exhaust: the original content is recorded in the `undelivered_reminders` table (parents can query what their family missed at `/api/reminders/undelivered`) and the user is notified on another reachable gateway when one exists (e.g. a dead Discord channel goes out over Telegram, reusing `send_message`'s initiable-gateway rules with the just-failed target skipped). A 404 — deleted channel, removed bot, unknown user — no longer burns the full retry budget: the senders now surface a typed `gateway.InvalidChatError` (Telegram's 404 / 400 "chat not found"; Discord's 404 REST error) so the scheduler fast-paths it, marks the target invalid for the rest of the process (a shared dead channel stops hammering the API — the multi-thousand-line 404 storm), and the user gets a first-class "your reminder is pointed at a dead channel; update or re-point" notice with the reminder's content intact. Transient failures (5xx, transport errors) keep #332's bounded retry (3 attempts), and the reminder content is redacted from user-facing notices and log lines so a platform error body can never leak a bot token.
- **Hot-added MCP servers now actually start.** `mcp_add` was persisting the config but never calling the pool's load path, so a newly added server sat inert until process restart. The add path now triggers an immediate load and reports the result. (#404)
- **Web chat sessions are authenticated.** Every web chat identity now requires a valid session token; admin routes are gated to the parent role. The WebSocket upgrade enforces same-origin.
- **True wire bytes reported from browser fetch fallback.** The web_fetch browser-fallback path now reports the actual content-length received from the network, not the post-decode byte count.

### Security
- **Private LAN IP literals scrubbed from defaults, docs, tests, and build artifacts.** No `192.168.*` or `10.*` addresses ship in the binary or documentation.
- **CI private-details guard extended to PR title and body.** The scrub now checks PR metadata, not just diffs. (#398)

### Dependencies
- Bumped `github.com/mark3labs/mcp-go` from 0.58.0 to 1.3.0, `golang.org/x/crypto` to 0.55.0, `golang.org/x/net` to 0.58.0, `golang.org/x/image` to 0.45.0, `golang.org/x/text` to 0.41.0 (go-minor-patch group).

## v0.13.0 — 2026-08-21

### Changed
- **macOS release binaries are now Developer ID-signed and notarized when credentials are present (#311, #214).** Release darwin binaries are signed with a "Developer ID Application" certificate, submitted to Apple's notary service, and stapled during the release build (`scripts/darwin-sign-notarize.sh`, driven by `FAMCLAW_APPLE_*` / `FAMCLAW_NOTARY_*` credentials — see `docs/RELEASE.md`). When those credentials are missing or partial the release warns and falls back to ad-hoc signing (the pre-v0.13.0 path): the binaries still run on Apple Silicon, but a browser-downloaded copy needs Gatekeeper's right-click → Open. Upgrades keep the atomic-rename install path.
- **Reminders and cross-user messages resolve targets to canonical names (#365).** The model addresses family members by display name or any case variant ("Julia", "Dep"), while the store keys on the lowercase config `Name`. `add_reminder` and `send_message` now normalize the target at the tool boundary (`Config.CanonicalName`: exact `Name`, then case-insensitive `Name`, then case-insensitive `DisplayName`), so a linked account is found instead of failing with "X has no linked gateway account" even though `list_users` showed it linked.

### Fixed
- **`add_reminder` honors explicit times for multi-day offsets (#366).** "in 2 days at 17:00" (or "in 2 days at 5 pm") now lands exactly at that time of day on the calendar day two days out — previously the explicit time was silently dropped and the reminder fired at the *current* time N days later. A bare "in N days" still reminds at the current time N days from now, and inputs that could not mean the requested time ("in 2 days at 13:00 pm") are rejected rather than scheduled at the wrong hour. The `add_reminder` tool description and `docs/FAMILY.md` document the accepted forms.
- **Reasoning vs. chain-of-thought handling is now model-aware and language-agnostic (#364).** FamClaw no longer decides "is this text the answer or internal reasoning?" by matching English deliberation phrases. Models are classified by their reasoning-field semantics: known thinking models (qwen3 family, nemotron, gpt-oss) never have reasoning hoisted into an empty `content`; answer-in-reasoning models (gemma-4-26b) and unknown models hoist with control-token stripping. During streaming, answer tokens stream live while reasoning fields are buffered in separate builders and reconciled at end of stream — no live CoT leak, no language bias (French/German/Chinese/Russian/Greek CoT is suppressed; legitimate non-English answers pass).
- **The macOS service install now matches the updater's plist name.** `make install-launchd` installed the launchd plist as `com.famclaw.plist` while `scripts/update.sh` looked for `com.famclaw.famclaw.plist` (the plist's own Label), so the documented Mac upgrade path failed with "launchd plist not found" on every `make`-installed machine. The Makefile now installs the label-named file (launchd convention: filename == Label), and the updater still finds legacy `com.famclaw.plist` installs and its error message tells you exactly how to fix either case.

### Dependencies
- Bumped `github.com/mark3labs/mcp-go` from 0.57.0 to 0.58.0, `golang.org/x/crypto` from 0.54.0 to 0.55.0, `golang.org/x/net` from 0.57.0 to 0.58.0, `golang.org/x/image` from 0.44.0 to 0.45.0, and `golang.org/x/text` from 0.40.0 to 0.41.0 (go-minor-patch group).

## v0.12.0 — 2026-08-14

### Added
- **Parents can manage MCP servers from within a chat.** The parent LLM now has two new built-in tools: `mcp_list` lists every configured MCP server with its transport (stdio, HTTP, or SSE) and live load status (loaded, error, or not-yet-loaded); `mcp_add` registers a new server by validating the configuration, saving it to `config.yaml` under `skills.mcp_servers`, and reloading the running MCP pool. Both tools are parent-only — a child cannot add or inspect MCP servers. If a newly added server cannot be loaded by the running pool (for example, because the command does not exist), `mcp_add` reports the error and reassures you that the server is saved and will load on restart, rather than silently claiming success. This complements the parent dashboard's "MCP Servers" panel for the same management from the web UI.

### Changed
- **Voice messages now go through the same approval gate as typed text.** v0.11.0 added voice transcription, but it ran inside the agent's pipeline — after the router had already classified and policy-checked the message on its *empty* text. That meant a child's spoken request could slip past the approval flow: the router saw an empty string (allowed) and only the agent ever heard the transcript, so a parent would never be notified for an age-blocked or sensitive spoken request. FamClaw now transcribes audio attachments in the router, *before* the classifier and policy evaluation, so a spoken request receives exactly the same age/approval gating as if it were typed. Transcription failure or a disabled transcriber returns a visible "voice isn't available" reply — never silence.
- **Config hot-reload now reports the truth per component.** When `config.yaml` is reloaded, FamClaw walks every component through a reload registry and logs each one's actual outcome. Reloadable components (including the voice transcriber, which is now hot-reloadable) report success or failure; components that cannot be hot-reloaded report "requires restart" instead of being silently skipped. Previously, the reload handler sometimes reported a blanket success even when individual components had silently failed. See *Configuration hot-reload* in `docs/AGENT_SETUP.md`.
- **`web_search` startup probe now tells a slow endpoint from a dead one.** The startup reachability probe now uses a 30-second timeout (matching the web search request timeout) and reports "timed out" for a slow-but-listening SearXNG instance versus "unreachable" for a genuine connection failure. Previously, the 5-second probe falsely flagged slow self-hosted search backends as unreachable in the startup log.
- **The tool-result spillover cache now actually engages.** The head-budget threshold was lowered from 50% of the context window (~213 KB at the default 128K-token context, which no real tool result ever exceeded) to 2% (~8.5 KB at 128K tokens), with an absolute floor of 512 B and ceiling of 64 KB. Realistic web fetches (10–30 KB), file reads, and search results now spill to the per-user cache as intended; small inline results stay inline.
- **Proactive messages now respect which gateways can actually be started.** When FamClaw or a reminder proactively messages a family member, it now distinguishes whether each linked gateway can be initiated: Discord is always initiable (a bot can open a DM to a shared-guild member), but Telegram is initiable only after the user has sent the bot at least one message (Telegram forbids bots from starting conversations). If no linked gateway can be initiated, the error message names the person, lists the linked gateways, explains why each cannot be started, and states what unblocks delivery — instead of failing opaquely inside the platform's send call.
- **Reminders understand natural-language durations.** `add_reminder` now accepts phrases people actually type: "in 1 min", "in 20 seconds", "in 2 hrs", "in half an hour", "in 3 days", "tomorrow morning". Bare units without an amount (e.g. "in minute", "in day") are rejected with examples of valid formats.

### Fixed
- **Skill security scanning now actually runs.** `seccheck.enabled: true` was previously the master switch in documentation only: when `auto_seccheck` was unset (it defaults to false), the install-time and CLI scan gates were skipped, so skills were installed unscanned whenever the combination `Enabled && AutoSecCheck` was false — even when the HoneyBadger scanner was available. FamClaw now gates scanning on `seccheck.enabled` alone, so every skill install is scanned when security checking is enabled; a missing/unavailable scanner refuses the install (fail-closed) with a clear error. FamClaw also auto-fetches the HoneyBadger binary at startup if it is missing (`EnsureScanner`), scans pre-installed skills at boot (skipping only those already scanned within the rescan interval), quarantines failed runtime tools, and surfaces the scanner state through `/api/health`.
- **The vision "describe" step now gives an honest error.** When an image is attached but the vision system is not configured or the describe step fails, the fallback note now explains the actual reason ("the vision system is not configured or the describe step failed") instead of the misleading "I could not read the image you attached."
- **`web_fetch` now logs when the browser fallback can't fire.** When `tools.web_fetch.fallback_to_browser` is enabled but no browser pool is configured (or it failed to initialize), `web_fetch` now logs a visible warning and degrades to the plain fetch text — so you can see the missed fallback rather than silently getting thin content that the assistant might explain away. The config comment and README now state plainly that the flag requires a reachable `tools.browser.endpoint`, not just the flag.
- **Empty voice attachments are rejected before transcription.** A zero-byte audio attachment is now caught early and returns a visible "voice isn't available" reply, instead of being silently dropped or sent as empty bytes to the transcription service.
- **Binary installs no longer crash with exit 137.** The `install-rpi.sh` script, `make install`, and the Android install path now download to a temporary file in the same directory as the destination and atomically rename it into place. This fixes the SIGKILL / exit-code-137 crash that occurred when an upgrade overwrote a running binary in place (the kernel refused to re-exec the modified inode). The RPi installer was also fixed to stop aborting entirely when internal variables were unbound under `set -euo pipefail`.
- **Research tasks no longer fail instantly and report a fake timeout.** Asking the assistant to research something used to fail in about one second but be reported as "timed out after 300 seconds" — a five-minute failure that never actually happened. The research task inherited the chat turn's lifetime and was killed the moment your reply was sent, and any fast failure was re-labelled as a timeout. Research tasks now run independently of the chat turn but are still cancelled properly when the service shuts down, so a task can no longer be orphaned; saving and delivering a result is time-bounded rather than able to hang; and a cancelled or failed task is reported with its real reason instead of a fabricated timeout.

### Dependencies
- Bumped `modernc.org/sqlite` (go-minor-patch group).
- Bumped `actions/attest-build-provenance` (CI).

## v0.11.2 — 2026-08-06

### Fixed
- **Reminders are now actually delivered.** v0.11.0 added proactive family reminders, but the delivery path was broken in three ways: FamClaw resolved a family member's destination from past message activity instead of their linked `gateway_accounts`, so anyone who had been set up on a gateway but never messaged the bot was silently reported as unreachable; Discord reminders were sent to a Discord user ID where a channel ID was required, producing a permanent "Unknown Channel" 404 on every delivery attempt; and a reminder whose delivery failed was never marked as dispatched, so it was retried forever in a 30-second loop. FamClaw now resolves destinations from `gateway_accounts` (the authoritative reach record) and only uses recent message activity to prefer one gateway when several are linked — a linked-but-silent family member is always reachable; Discord reminders open (or reuse, cached) a DM channel and send to that channel; and delivery is capped at 3 attempts (`MaxDeliveryAttempts`) before the reminder is given up, so a broken destination stops hammering instead of looping forever. A family member with no linked account at all is honestly reported as unreachable.

## v0.11.1 — 2026-08-05

### Fixed
- **Conversation memory is restored.** v0.11.0 introduced a regression that broke conversation continuity: every user message was treated as the start of a brand-new conversation, so the assistant forgot everything between turns and the family lost their chat history mid-conversation (measured at roughly 2 messages per conversation on affected databases, down from the normal 30+). FamClaw now reuses the existing conversation ID verbatim for the life of a conversation, so messages keep landing in the same conversation as long as the gap between the user's last message and now is under the 6-hour `ConversationIdleTimeout`; only a longer idle gap or a cold start begins a fresh conversation. Existing conversations and their history are preserved.

## v0.11.0 — 2026-08-04

### Added
- **Voice message transcription on Telegram and Discord.** Voice notes and audio clips sent to the bot are now transcribed into text by a local speech-to-text service and handled exactly like a typed message — they pass through the same age/approval policy before reaching the LLM. This closes the previous "voice is not supported" gap where a voice message was silently dropped with no reply; when transcription is not configured, the assistant now returns a visible "voice isn't available" notice instead. Enable it under `tools.transcription` (point `endpoint` at your `/v1/audio/transcriptions` service and set `model`; default `max_bytes` is 25 MB / 26,214,400 bytes, default `timeout_seconds` is 30).
- **Proactive family reminders.** A family member can ask the assistant to be reminded about something at a specific time ("remind me to take out the trash in 2 hours" / "remind me tomorrow at 9am"), and FamClaw delivers the reminder automatically at that time — the recipient does not need to send another message first. Reminders are delivered through the recipient's most recently used messaging app. Parents can set reminders for other family members ("remind Emma to come downstairs"); children can only remind themselves. Backed by the `builtin__add_reminder` tool.
- **The assistant can message another family member.** On its own initiative, the assistant can send a message to another family member on their messaging platform — for example when a reminder fires for someone else, or when the assistant decides a note belongs to a different user. Only configured family members are addressable; if a family member hasn't messaged the bot yet, FamClaw reports that honestly rather than guessing a channel. Every proactive message is recorded in the audit log (sender, target, content) and also appears in the recipient's conversation history in the dashboard. Parent-only, via the `builtin__send_message` tool.
- **Messages now record which gateway they arrived on.** Each stored message keeps the gateway it came from (Telegram, Discord, etc.), which is what lets reminders and cross-chat messages be delivered to the right platform. Existing messages keep a `unknown` sentinel; no data is lost.
- **The current date is injected into the system prompt.** The assistant now sees the host's current date and timezone in every system prompt, so it no longer invents wrong dates ("January 8, 2026" on an August run). This is on by default for all deployments.

### Changed
- **Conversations no longer reset at midnight.** The conversation ID used to be bucketed by calendar day, so every conversation silently restarted at midnight. FamClaw now keeps a conversation going as long as the gap since the user's last message is under 6 hours (the `ConversationIdleTimeout` constant); a longer gap or a cold start begins a fresh conversation.
- **`web_search` now fails honestly when the backend is unreachable.** If your SearXNG endpoint is down, timing out, or returning errors, the assistant reports that it could not search right now instead of silently returning nothing or inventing results. A zero-hit response is still a normal "no results," distinct from an unavailable backend. FamClaw also logs a startup `WARNING` if the configured endpoint cannot be reached, so a dead search backend is never silently "configured but dead." Endpoint credentials are stripped before logging.

### Fixed
- **Gemma control tokens no longer leak into replies.** The Gemma model format (`<|tool_call_begin|>` and friends) was reaching the family as visible text when tool calls were emitted inline or streamed. FamClaw now salvages native Gemma tool calls, strips every control token from both streamed and full responses (with a carry-over buffer for tokens split across SSE chunks), and returns an honest error instead of a blank reply when the model produces no content and no tool calls.
- **Repeated failed tool calls are short-circuited within a turn.** When a tool call (e.g. `web_search`) failed and the model re-emitted the identical call, the loop could re-execute the same doomed call and repeat the apology. FamClaw now detects an identical (same name + arguments) call that already failed earlier in the turn and feeds it back a corrective result instead of running it again. Calls with different arguments or from a different turn are unaffected.

### Dependencies
- Bumped `github.com/open-policy-agent/opa` from 1.18.2 to 1.19.0 and `modernc.org/sqlite` from 1.54.0 to 1.55.0 (go-minor-patch group).

## v0.10.0 — 2026-08-01

### Added
- **MCP Servers dashboard panel.** MCP tool servers (stdio, HTTP, or SSE) can now be added and removed from the parent dashboard instead of hand-editing `config.yaml` and restarting. The new "MCP Servers" panel lists each configured server with a Remove button and includes an add form for a name, transport, and transport-specific fields (command + args for stdio, URL for http/sse), with client-side validation before the server is saved.
- **File tools are now sandboxed per conversation.** `file_read`, `file_write`, `file_stat`, and `file_list` are now scoped to each conversation — a DM on Telegram, a channel or group on Discord — so a file saved in one conversation cannot be read by another. Each conversation gets its own file root (`conversations/<gateway>/<id>`), and the gateway name and identity are sanitized so a crafted value cannot escape the sandbox tree. Family facts and user memories remain shared across all conversations. Existing per-user/per-group files are migrated to `conversations/_legacy/` automatically on first startup.

### Changed
- **Web search timeout raised to 30s.** The default timeout for `web_search` was raised from 10s to 30s because a self-hosted SearXNG instance fanning out to multiple upstreams routinely exceeds 10s (a value tuned for a commercial search API). Override with `tools.web_search.timeout_seconds` in `config.yaml`.
- **Allowlist rejections are not network errors.** When a URL host is blocked by `tools.web_fetch.url_allowlist`, the error now names the host explicitly and makes it clear this is a configuration choice — not a transient network failure — and that a parent can add the host to `url_allowlist` to permit it. The same clear message is used across `web_fetch`, `web_search`, and the browser tool.
- **Tool-failure warning is now prepended.** When every tool call in a turn fails and the model produces a final answer, the warning is now placed at the top of the response (not buried in a trailing note) so you are never misled into thinking something was actually looked up. The model's answer is preserved — it just no longer masquerades as verified research.
- **Secret-resolution diagnostics no longer echo error detail.** Diagnostic log lines about failed secret resolution no longer include the raw error text — they point to the `[vault]` log lines above for specifics, keeping sensitive context out of the summary line.

### Fixed
- **macOS binaries now run on Apple Silicon.** The released `famclaw-darwin-*` binaries were killed instantly on launch (exit code 137, no output) on Apple Silicon because the cross-compiled binary carried no valid signature and the kernel refused to exec improperly-signed arm64 Mach-O images. Release builds now ad-hoc codesign darwin binaries on a macOS runner so they run out of the box on both Intel and Apple Silicon Macs. Linux binaries are unaffected.

## v0.9.0 — 2026-08-01

### Added
- **File tools for children.** Children can now use file read/write tools
  (previously restricted to parents only) after approval.
- **Vision+tools two-step description.** Image attachments are now processed
  in two steps: first the image is described, then the agent acts on the
  description (e.g., photo of an item → add to inventory, photo of an event
  → add to calendar).

### Changed
- **Empty non-assistant messages now include content key.** Empty non-assistant
  messages now properly include a `content` key, which fixes compatibility
  with llama.cpp backends that previously rejected such messages with HTTP 400.

### Fixed
- **LLM content key consistency.** Fixed an issue where empty non-assistant
  messages lacked the `content` key, causing compatibility problems with
  llama.cpp-based local models.

## v0.8.0 — 2026-07-30

### Added
- **Image attachments forwarded to the model.** Photos sent on Telegram and
  Discord are now passed through to the LLM as `image_url` content parts
  (multimodal), instead of being dropped with an "I don't see any image
  attached" reply. Messages carrying attachments route to a configurable
  `llm.vision_profile` LLM endpoint; text-only messages stay on the normal
  per-user endpoint. The Claude CLI backend is vision-capable by default.
- **`/api/health` reports boot-skipped MCP servers.** The health endpoint now
  includes an `mcp_skipped` array listing MCP servers that failed to start at
  boot, so operators can see which servers are unavailable without inspecting
  logs.
- **Searchable user memories.** Recall from the `remember` tool can now be
  filtered by keyword: case-insensitive substring matching across the memory's
  label, value, and category, scoped per-user. Special LIKE characters
  (`%`, `_`, `\`) are matched literally.
- **web_fetch browser fallback for JS-heavy pages.** When HTML-to-text
  extraction yields too little content, `web_fetch` can fall back to a
  Playwright browser render of the page. Opt-in via
  `tools.web_fetch.fallback_to_browser` (off by default); requires
  `tools.browser.enabled`. Each failure mode — pool unavailable, browser
  error, empty render — returns a distinct error rather than a silent empty
  result.

### Changed
- **Family facts and per-user memories are now injected into the system
  prompt.** The `prompt.BuildContext` `FamilyState` and `UserMemory` fields
  existed but were never populated, so safety-critical family facts (allergies,
  dietary restrictions) were not auto-injected via the `<family_safety>` block.
  Both are now built every turn and passed into both the default and the
  operator-override (`cfg.LLM.SystemPrompt`) prompt paths. A snapshot read
  failure is logged and downgraded to an empty injection so a database hiccup
  never breaks the turn.
- **Tool definitions use bare names.** Tool definitions sent to the LLM now use
  the bare name (`web_search`) advertised in the capabilities prompt, instead
  of the namespaced `builtin__` form that strict backends (e.g. vLLM)
  rejected. MCP tool names (`mcp__<server>__<tool>`) are unchanged.
- **"No action was completed" note is language-agnostic.** The note appended
  when every tool call in a turn failed now fires on the tool loop's exit
  reason — the model produced a final answer with no further tool calls — rather
  than a curated list of success phrases, so it works in any language and does
  not misfire when the iteration cap is exhausted mid-tool-calls.
- **Grounding rule directs the model to try tools first.** The "current/live
  information" behavioral rule was reworded so the model always attempts its
  search/fetch tools before reporting it lacks current data, reserving that
  fallback for genuinely toolless cases.

### Fixed
- **Tool-call arguments serialized as a JSON string.** Tool-call arguments are
  now marshaled as a JSON string (per the OpenAI spec) instead of a JSON
  object. The previous object encoding was rejected with HTTP 400 by strict
  backends such as vLLM, which broke tool use entirely.
- **Telegram captionless photos no longer dropped.** The polling loop
  previously skipped any message with an empty `Text` field, dropping photos
  sent without a caption. Photo-only messages are now forwarded to the agent
  as image attachments.

### Dependencies
- Bumped `github.com/mark3labs/mcp-go` from 0.56.0 to 0.57.0.
- Bumped `actions/checkout` from v7.0.0 to v7.0.1 (CI).

## v0.5.0 — 2026-05-01

### Added
- **Agent dispatch via `spawn_agent` builtin tool.** The parent LLM can
  delegate sub-tasks to a different LLM profile by calling
  `spawn_agent(prompt, profile)`. The subagent runs on the specified
  profile (e.g., Qwen3-14B on local Ollama), has access to explicitly
  allowed MCP tools, and returns its result to the parent conversation.
  Concurrency controlled by the subagent scheduler (default: 2
  concurrent). Configurable timeout via `timeout_seconds` (default 5
  minutes). Parent-only role gate.
- `LLMEndpointForProfile(name)` config helper for direct profile
  resolution by name.
- `BuiltinHandler` support in the agentcore tool loop — builtin tools
  (prefixed `builtin__`) route to a handler function instead of the
  MCP pool.
- README section documenting `spawn_agent` dispatch, JSON schema, and
  subagent guarantees.

### Fixed
- **OPA policies embedded in binary.** Previous releases crashed at
  startup without a repo clone for the `internal/policy/policies/` directory. Policies
  now ship inside the binary via `go:embed`. Custom overrides still
  supported via `policies.dir` and `policies.data_dir` in config.yaml.
- **Half-overridden policy bundles rejected.** Setting only
  `policies.dir` without `policies.data_dir` (or vice versa) previously
  mixed embedded and filesystem sources silently. Now fails fast with a
  clear error.
- **Scheduler concurrency race fixed.** `Submit()` previously checked
  and acquired the concurrency slot without holding the lock (TOCTOU).
- **Subagent results no longer cross-delivered.** Each `Submit()` now
  returns a per-call result channel instead of a shared channel.
- **Sub-second `timeout_seconds` handled correctly.** Values like 0.5
  previously truncated to 0, creating an immediate-deadline subagent.
- `tool_call_id` propagated on `llm.Message` for OpenAI-compatible API
  compliance. Test coverage added for all four tool-reply branches.

### Changed
- Production `.rego` files and `topics.json` moved from `policies/`
  (repo root) to `internal/policy/policies/`. OPA test commands updated.
- Subagent tools default to deny — empty allowlist means no MCP tools.
  Parent must explicitly grant tool access via `tools` parameter.
- Startup log distinguishes `Policies: embedded (built-in)` from
  `Policies: <path> (custom override)`.
- CI: OPA install pinned to v1.15.2 from GitHub Releases with SHA256
  verification, retry/timeout, and binary caching.

### Upgrade notes
- If you have a `policies:` block in your config.yaml from an earlier
  install, remove it so the binary uses embedded policies:
  ```bash
  sudo sed -i '/^policies:/,/^$/d' /opt/famclaw/config.yaml
  ```

## v0.4.0 — 2026-04-07

Initial release with runtime security scanning, install-time skill
gating, OPA content filtering, Telegram/Discord/WhatsApp gateways,
multi-format skill adapters, and inference sidecar.
# no-op
