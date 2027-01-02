# 🛡️ FamClaw

**A secure, local-first family AI gateway. Runs on Raspberry Pi, Mac, or any Linux box.**

FamClaw is a lightweight Go gateway that connects your family to any AI model — local or cloud — through Telegram, Discord, WhatsApp, and a web interface. Every message goes through a policy engine before the AI ever sees it.

---

## What it is

- **A gateway, not an AI.** FamClaw routes messages between your family and whatever LLM you configure — Ollama on your home server, OpenAI, Anthropic, OpenRouter, or any OpenAI-compatible endpoint.
- **A policy enforcer.** Every message is evaluated by OPA (Open Policy Agent) before reaching the LLM. Kids get age-appropriate responses. Sensitive topics require parental approval.
- **A family assistant.** Age-aware profiles, parental approval workflow, notification to parents via email/SMS/Slack/Discord/ntfy.

---

## How it works

```
Family member sends message
  → via Telegram / Discord / WhatsApp / Web UI
    → FamClaw identifies user from gateway account
      → OPA policy evaluates: allow / block / request approval
        → if allow: forwards to your LLM endpoint
          → streams response back
```

[Agent Setup Guide](./docs/AGENT_SETUP.md) — complete setup instructions for AI coding agents.

FamClaw itself uses ~20MB RAM. The LLM runs elsewhere — on a Mac Mini on your LAN, a cloud API, or any OpenAI-compatible server.

---

## Hardware

| Device | Role |
|--------|------|
| Raspberry Pi 3/4/5 | Run FamClaw 24/7, flash SD card and plug in |
| Mac Mini | Run as background daemon |
| Any Linux box | One binary, no dependencies |

---

## LLM backends

FamClaw talks to any OpenAI-compatible endpoint:

| Platform | Backend | api_key needed |
|---|---|---|
| RPi 3/4/5 | Ollama (local, auto-installed by firstboot.sh) | No |
| Mac Mini | Ollama (local) | No |
| Old Android (Termux) | OpenAI / Anthropic / OpenRouter / another device's Ollama | Yes (or LAN URL) |
| Any device | Can point at RPi's Ollama on LAN | No |
| Any device | Claude CLI (`provider: claude_cli`) | No (uses local claude binary) |

```yaml
llm:
  base_url: "http://<your-host>:11434"  # Ollama on your LAN device
  model: "llama3.2:3b"
  # Per-call LLM request timeout in seconds. Each chat/tool call gets its
  # own context deadline. Default: 300 (5 minutes).
  timeout_seconds: 300

  profiles:
    cloud:
      label: "OpenAI cloud (gpt-4o-mini)"  # display-only name shown in the web UI
      base_url: "https://api.openai.com/v1"
      model: "gpt-4o-mini"
      api_key: "${OPENAI_API_KEY}"

  # When a message carries an image attachment (a photo sent on Telegram
  # or Discord), FamClaw routes it to this LLM profile instead of the
  # normal per-user model — text-only messages always use the normal
  # endpoint. Set this to a vision-capable model (e.g. qwen2.5-vl,
  # llama3.2-vision, gemma3).
  #
  # When EMPTY, the per-user endpoint is used for images too. If that
  # model is text-only, the image is still sent to it but CANNOT be seen
  # — it is silently ignored (the assistant only receives the empty text),
  # which is why real deployments set vision_profile. Images are sent to
  # the configured LLM endpoint, which may be remote — they stay on-device
  # only when that endpoint is local.
  vision_profile: ""

  # When a spawn_agent call omits its profile argument, subagents run on
  # this profile instead of the normal default endpoint (e.g. route deep
  # research to a larger model). An explicit profile on the call always
  # wins; leave empty to keep subagents on the default endpoint.
  subagent_profile: ""
```

**Profile labels:** the optional `label` on each profile is a display-only name
shown in the web UI. Keep it accurate to where the profile actually routes
(host + model), so a family member reading the label knows which model answers —
a stale label (e.g. naming a model the profile no longer serves) misdescribes
the routing.

**Security note:** `llm.api_key` is loaded from plaintext YAML by default.
Set `FAMCLAW_LLM_API_KEY` environment variable to override — it takes precedence and avoids logging the plaintext warning.

**Reasoning auto-detection.** When the endpoint is a LiteLLM (or OpenAI-compatible) gateway, FamClaw queries its model metadata at startup and learns each model's `litellm_params.merge_reasoning_content_in_choices` setting, so a final answer that ships in the reasoning field is shown to the family while chain-of-thought is filtered out — no per-model hand-configuration. Startup logs `Auto-detect: N models discovered`, or a warning when the gateway is unreachable (the built-in heuristic then applies, and later requests retry detection). Opt out or pin models with `llm.reasoning` (`enable_auto_detect: false`, `litellm_url`, `per_model_override`).

---

## Quick start

### Raspberry Pi (flash and plug in)
```bash
# Flash famclaw-rpi4-arm64.img.xz to SD card with Raspberry Pi Imager
# Plug in, wait 2 minutes, find the device IP from your router and open:
http://<your-pi-ip>:8080
```

> mDNS (`famclaw.local`) was removed in v0.5.x because it didn't resolve
> reliably on Windows or many home routers (#110). The boot banner now
> prints ready-to-open URLs with the device's detected LAN IP
> (`📱 http://<ip>:8080`), so no manual IP lookup is needed; if detection
> finds nothing, use your router's DHCP leases page or `ip addr` on the Pi.

### Mac / Linux (macOS: developer terminal only)
Download the binary for your platform from the [latest release](https://github.com/famclaw/famclaw/releases/latest):

| Platform | Artifact |
|---|---|
| Apple Silicon Mac | `famclaw-darwin-arm64.tar.xz` |
| Intel Mac | `famclaw-darwin-amd64.tar.xz` |
| Linux x86_64 | `famclaw-linux-amd64.tar.xz` |
| Linux arm64 | `famclaw-linux-arm64.tar.xz` |
| Linux arm (32-bit, e.g. RPi 3/Zero) | `famclaw-linux-armv7.tar.xz` |

Download from a terminal with `curl`, not a browser: darwin binaries are
ad-hoc-signed and **not notarized by Apple** — the project ships no Developer
ID, so macOS builds are for developers only (#214) — and Gatekeeper blocks any
browser-downloaded copy. The supported macOS install path is the terminal
procedure in `docs/MACOS.md`; `scripts/install-macos-dev.sh` does the checksum
verification, `xattr -c`, and local `codesign -f -s -` re-signing for you.

```bash
tar -xJf famclaw-darwin-arm64.tar.xz   # Mac (any arch): read docs/MACOS.md first
touch config.yaml   # start empty — the web wizard fills it in
./famclaw --config config.yaml
```

Then open `http://<host>:8080` and complete the setup wizard (it writes the
rest of the config for you).

The tarballs verify against `checksums.txt` plus a cosign signature bundle.
Upgrading an existing installation (atomic swap + service restart, never an
in-place overwrite):

```bash
curl -fsSL https://raw.githubusercontent.com/famclaw/famclaw/main/scripts/update.sh | bash
```

After upgrading, legacy tool approvals and pending requests that identified only
the bare tool name require a fresh parent decision for the specific implementation.
Legacy denials remain in effect unless a later, unexpired decision explicitly
approves the qualified identity. Historical decisions have unknown ordering
relative to one another; a newly recorded decision can follow a historical one.
Stop old-version writers before upgrading the approval database.

To snapshot and restore household state (the SQLite database plus
`config.yaml`) with an integrity-checked, manifest-verified backup:

```bash
scripts/backup-restore.sh backup --config config.yaml --db famclaw.db --out ~/backups
```

See [docs/BACKUP.md](./docs/BACKUP.md) for `verify`/`restore` usage and the
test suite.

### Build from source
```bash
git clone https://github.com/famclaw/famclaw
cd famclaw
make build
./bin/famclaw --config config.yaml
```

---

## Messaging gateways

| Gateway | Status |
|---------|--------|
| Web UI | Built — HTTP + WebSocket + embedded UI |
| Telegram | Built — long-poll Bot API |
| Discord | Built — via discordgo |
| WhatsApp | Built — via whatsmeow (QR pairing, outbound WebSocket) |

Each family member's gateway account maps to their profile. Emma's Telegram account → Emma's age policy. Parent's Discord account → parent access.

**File delivery.** When the assistant produces a file in the conversation workspace (e.g. via `file_write`), it can attach and send it back into the same conversation through the `send_file` built-in tool — on Discord and Telegram (the group channel, group chat, or DM the user is in). Files are confined to the conversation sandbox, capped at 25 MiB, and every delivery is audit-logged. Optionally, `filesend.extra_read_dirs` lists read-only directories (e.g. an outbox where local MCP tools drop generated images) that `send_file` alone may deliver from — unset by default, behavior unchanged; see [docs/SECURITY_MODEL.md](docs/SECURITY_MODEL.md). If a tool reports a file path inside the sandbox or `extra_read_dirs` as its entire JSON output (the whole output must be that JSON object — prose or fetched content never qualifies) but the model forgets to call `send_file`, the turn delivers that file automatically (once, deduplicated against explicit sends, same confinement and audit, same OPA `tool_policy` role gate, only when the reply passed the output policy gate with no redactions applied — the gate never sees file bytes, so a redacted turn auto-delivers nothing and its pre-gate-stripped link remains caption-only text (still better than a raw path) — and capped at 10 files per turn as a runaway safety valve — an explicit `send_file` is never capped); unrenderable local markdown image links in the reply are stripped for every file that passed the delivery gates — delivered, beyond the per-turn cap, or already delivered — so no vetted candidate leaks a raw local path. The send runs after the output gate — the final authority on the text that ships — so a stripped link cannot be restored if a rare transient gateway send fails; the caption may then appear without its attachment (logged), which is still better than leaking a raw local path the gateway cannot render. Set `filesend.auto_deliver: false` to require an explicit `send_file` call instead. Which roles may call the tool is decided by OPA `tool_policy`; on gateways without file support yet, the tool returns an honest "not available" error instead of silently dropping the request.

**Rapid-fire messages.** Short follow-up messages sent seconds after the first (e.g. "And also...") are joined into a single prompt during a short debounce window (`gateways.message_debounce_ms`, default 2000 ms, `0` disables), so one coherent reply comes back instead of two overlapping ones. Only plain-text messages from the same user in the same chat are joined — attachments and `/` commands are never coalesced.

**File intake.** Files sent to the bot on Discord or Telegram (e.g. a `.md` document) are downloaded into the same per-conversation sandbox, so the assistant can read them with its `file_*` tools right away, and the conversation gets a "Saved attachment: `<name>`" confirmation. On Discord, accepted types include images (5 MiB cap), audio (transcribed), and text documents — `.txt`, `.md`, `.html`, `.csv`, `.json`, `.pdf`, `.zip` — each MIME/extension-checked. Documents on both gateways are capped at 25 MiB; Telegram accepts any document file type. Re-uploading a same-named file never overwrites the earlier one (a numeric suffix is added). Photos are saved the same way — they are still forwarded as vision attachments and additionally get the "Saved attachment" confirmation, so image-editing and video tools can receive them via a local file path — while voice notes keep their transcription path.

---

## Policy system

Policies are [OPA Rego](https://www.openpolicyagent.org/) files. The default rule set lives at `internal/policy/policies/` and is **embedded in the binary** via `go:embed` — a downloaded release runs without any external policy directory. To override with custom rules, set `policies.dir` (and `policies.data_dir`) in `config.yaml` to a directory of your own `.rego` and JSON files. Run `opa test internal/policy/policies/family/ internal/policy/policies/data/ -v` to test the built-in rules locally.

Three tiers per age group:

```
allow        → goes straight to LLM
request_approval → parent gets notified, child waits
block        → never reaches LLM
```

Default age groups: `under_8`, `age_8_12`, `age_13_17`, `parent`.

---

## Skills

FamClaw uses the [AgentSkills](https://docs.openclaw.ai/tools/skills) spec — the same `SKILL.md` format used by OpenClaw, PicoClaw, and NanoBot. Skills from [famclaw/skills](https://github.com/famclaw/skills) work in all four runtimes. [HoneyBadger](https://github.com/famclaw/honeybadger) scans every skill before installation.

Skills are installed from the parent dashboard (Skills tab) via `/api/skills/install`, from a terminal with `famclaw skill install <path-or-url>` (the CLI also supports `list`, `remove`, `enable`, `disable`, and `pin`), or manually by placing the `SKILL.md` in the skills directory. Skill config changes and hand-placed skill folders take effect at runtime without a restart: the skill registry hot-reloads atomically and a directory watcher triggers a debounced security rescan (see *Configuration hot-reload* in `docs/AGENT_SETUP.md`).

MCP tool servers (stdio, HTTP, or SSE) can be added and removed from the parent dashboard (MCP Servers panel) via `/api/mcp/add` and `/api/mcp/remove`, or manually in `config.yaml` under `skills.mcp_servers`. The panel lets you specify a name, transport, and transport-specific fields (command and args for stdio, URL for HTTP/SSE), with client-side validation before the server is saved. Configured servers are registered with the MCP tool pool on the next startup. The running pool is reloaded in place on config change (see *Configuration hot-reload* in `docs/AGENT_SETUP.md`).

Parents can also manage MCP servers **conversationally** from within a chat, using two parent-only built-in tools:

- **`mcp_list`** — lists every configured MCP server with its transport (stdio/HTTP/SSE) and live load status (loaded, error, or not-yet-loaded).
- **`mcp_add`** — registers a new MCP server: validates the configuration, saves it to `config.yaml` under `skills.mcp_servers`, reloads the running MCP pool, and reports the resulting status. If the new server cannot be loaded by the running pool (e.g. the command does not exist), `mcp_add` reports the error and reassures you that the server is saved and will load on restart.

Both tools are **parent-only** — a child cannot add or inspect MCP servers. These complement the dashboard panel; use whichever is more convenient.

### First-party Skills

#### `family-knowledge` — family memory and facts
A first-party skill that gives the LLM access to a persistent family knowledge base for storing and retrieving household facts (members, allergies, dietary rules, doctors, schedules, house rules, pets, important dates). The knowledge is shared across all family members and conversations.

The skill provides tools for reading facts, proposing new facts (children must get parent approval), and mutating facts (parents can add, update, or delete facts directly). Parents can also define custom categories for organizing knowledge.

The built-in categories `allergies` and `dietary_restrictions` are always injected into every system prompt for safety-critical information (`<family_safety>` block). All other categories are injected as a compact, size-capped `<family_context>` summary on every turn, and remain available in full via `get_family_state`.

See [`skills/family-knowledge/SKILL.md`](skills/family-knowledge/SKILL.md) for full documentation.

#### `image-understanding` — image analysis and description
A first-party skill that enables FamClaw to understand and analyze images provided by users. When a user shares an image (or references one), FamClaw can describe what's in it, read text contained within the image, and answer questions about the visual content.

See [`skills-repo/image-understanding/SKILL.md`](skills-repo/image-understanding/SKILL.md) for full documentation.

---

## Agent dispatch (`spawn_agent`)

The parent LLM can delegate sub-tasks to a different LLM profile via a built-in tool. Use it to send research-style or compute-heavy work to a local model (e.g., Qwen3-14B on Ollama) while the parent stays on a fast/cloud model.

```jsonc
// Tool call from the parent LLM:
{
  "name": "builtin__spawn_agent",
  "arguments": {
    "prompt": "Summarize the key risks in the attached log",
    "profile": "qwen3-local",          // optional: omit to use llm.subagent_profile (if set), else the default profile
    "timeout_seconds": 120,             // default 300, capped at 1800
    "preset": "research",               // optional: "research" or "browser_task" curated tool allowlist; only used when "tools" is omitted
    "tools": ["fs.read", "web.search"], // optional explicit allowlist; wins over preset; omitting both defaults to ["web_fetch"]
    "deny_tools": ["fs.write"]          // subtracted from the effective allowlist
  }
}
```

Concurrency is bounded by the scheduler (`subagent.NewScheduler(2)` in `cmd/famclaw/main.go`). Each `spawn_agent` invocation gets a dedicated result channel — concurrent calls do not cross-deliver. The tool is parent-only (role-gated via `turn.Tools`) and has no MCP tool access unless the parent explicitly allowlists. Lives in `internal/subagent/`.

Research subagents run asynchronously: the parent acknowledges the task immediately ("Started your research (task N). I'll post the result here when it's done.") and, when the subagent finishes, posts its result back into the originating conversation on the gateway it came from (Telegram, Discord, web). Delivery is bounded by a 30-second timeout per send.

Every research task is checkpointed in SQLite (`research_tasks`): the running status (with preset/tools and an attempts counter), the terminal result, a structured handoff payload, delivered artifact references, and the delivery outcome. Files the subagent produced via `file_write` are delivered to the originating conversation alongside the summary; if a task was still running when the process died, startup reconciliation marks it `interrupted` with an honest result and best-effort notifies the conversation instead of letting it vanish.

---

## Web fetch (`web_fetch`)

Off by default. When enabled, the LLM gets a `web_fetch` tool that retrieves a URL and returns extracted text — `text/html` is parsed via `golang.org/x/net/html` and stripped of `<script>`/`<style>`/`<head>`; `text/plain` and `application/json` pass through; `application/pdf` has its text layer extracted with a pure-Go parser (so `CGO_ENABLED=0` is preserved). A scanned/image-only PDF has no text layer — the tool returns a neutral note instead of failing, so the assistant knows it's a coverage limit, not a broken fetch; a PDF truncated to `tools.web_fetch.max_bytes` is an explicit, actionable error. Useful for "what's the weather", "look up the docs page for X", and similar fetches.

Enable in `config.yaml`:

```yaml
tools:
  web_fetch:
    enabled: true
    allowed_roles: [parent]   # role gate — checked when registering the tool
    url_allowlist:            # host gate in allowlist mode; subdomains of a
      - wikipedia.org         #   listed host match automatically. With no
      - en.wikipedia.org      #   url_policy set: a non-empty list selects
                              #   allowlist mode, an empty one resolves to
                              #   denylist mode (kid-safe default — see
                              #   docs/SECURITY_MODEL.md). An explicit
                              #   url_policy: allowlist with an empty list
                              #   fails boot.
    max_bytes: 262144         # 256 KB response cap
    timeout_seconds: 15
    block_private_networks: false  # opt-in: block loopback/RFC1918/ULA at the dialer
    fallback_to_browser: false  # opt-in: fall back to headless browser for JS-heavy sites. REQUIRES both tools.browser.enabled=true AND a reachable Playwright browser pool — enabling the flag alone is NOT sufficient; if the browser pool is nil or unreachable, the fallback never fires and web_fetch silently returns the plain fetch text (a warning is logged).
    fallback_min_text_length: 10 # below this many chars of extracted text, attempt the browser fallback
```

Defense in depth:

- **Role gate** at registration — the tool is only added to the LLM's tool list for users in `allowed_roles`.
- **OPA `tool_policy` rule** at the tool loop — `parent` and `age_13_17` are allowed; `under_8` and `age_8_12` are denied. Blocked calls never dispatch.
- **Host gate** in `handleWebFetch` — only `http`/`https` schemes. In **allowlist mode** the request host must equal an allowlist entry or be a subdomain of one (an explicit `url_policy: allowlist` with an empty list fails boot). When no `url_policy` is set, a non-empty `url_allowlist` selects allowlist mode and an empty one resolves to **denylist mode**: public hosts are allowed except the bundled kid-safe baseline, parent-added deny entries, and the W4 suspicious-site gate. The host predicate is re-applied to every redirect target inside `webfetch.Fetch`.
- **Private-network access** — By default FamClaw *allows* private-network access (it is a home-LAN product that must reach co-located SearXNG, Playwright, llama-server). The host gate still applies regardless. To block loopback/RFC1918/RFC4193 ULA at the dialer, set `tools.web_fetch.block_private_networks: true`.
- **Size + timeout caps** in `internal/webfetch` — `MaxBytes` enforced via `io.LimitReader`, redirect chain capped at 5 hops, request `Timeout` from config.

The fetcher itself is in `internal/webfetch/`; the agent handler lives in `internal/agent/agent.go` (`handleWebFetch`).

For JS-heavy sites where HTML→text extraction yields too little content, `web_fetch` can fall back to a headless browser (the built-in `browser` tool), reusing the same host allowlist. This fallback is **off by default** (`tools.web_fetch.fallback_to_browser: false`).

**The browser pool must be configured and reachable.** Enabling `fallback_to_browser` is not sufficient on its own — you must also set `tools.browser.enabled: true` with a working `tools.browser.endpoint` (a Playwright browser server, e.g. `ws://localhost:3000/`). If the browser pool is nil or unreachable (no endpoint configured, or Playwright server down), the fallback **never fires**: `web_fetch` returns the plain fetch text and emits a visible log line so you can see the degradation rather than silently getting thin content. Check the logs if fetch results look unexpectedly short after enabling the fallback.

When the fallback is active and the plain fetch returns fewer than `fallback_min_text_length` chars, the browser navigates and extracts rendered text. Every failure path returns a distinct, honest error — a nil/unavailable browser pool, a browser fetch failure, or an empty rendered result — so an empty page is never silently returned as a successful fetch. Integration tests for the live browser path live behind the `integration` build tag (`go test -tags integration ./internal/agent/ -run TestFetchWithBrowser_Integration`), skipped cleanly where no Playwright server is available. The merge-queue CI lane runs the live browser test against a containerized Playwright server.

**Bot-blocked fetches trigger the same fallback.** A direct fetch to an allowlisted host that fails with HTTP 403 or 429 (an upstream engine or CDN bot-blocking the plain HTTP client — the page itself is usually fine in a real browser) retries through the headless browser, when `fallback_to_browser` is on and the browser pool is reachable. No new gate is added: the host allowlist is re-checked against the final URL after redirects, so a 403/429 on an allowlisted host can never widen the fetch surface. 404, 5xx, and transport-level failures are not bot-blocking, so the fallback deliberately does not fire for them — the original error is surfaced as-is (both attempts are logged). If the browser attempt also fails, the original HTTP error is returned.

**Persisting browser logins (`tools.browser.state_dir`).** By default each browser session is ephemeral: when the idle sweeper closes it, any login to a booking/shopping/reservation site is lost. Setting `tools.browser.state_dir: <path>` persists each user's storage state (cookies, localStorage) to `<state_dir>/<sanitized-user>.json` and resumes it the next time that user's session is created. The state files contain session cookies: the directory is created `0700` and files are written atomically `0600`, and user names are sanitized so a crafted identity cannot traverse out of the directory. Leave it unset for the ephemeral behavior.

## Web search (`web_search`)

Off by default. When enabled, the LLM gets a `web_search` tool that queries a search **provider** and returns structured title/url/snippet results. Use it before `web_fetch` when you don't already know an exact URL — results carry concrete URLs and snippets you can answer from directly.

If the model ends a turn without an answer after a successful search, FamClaw can show up to three source-linked snippets from that turn. These are partial search results; the full pages have not been checked. Existing tool warnings and output policy checks still apply.

Enable in `config.yaml`:

```yaml
tools:
  web_fetch:
    enabled: true              # required — web_search reuses web_fetch's host gate
    url_allowlist:
      - localhost              # your SearXNG host (SearXNG provider only)
      - wikipedia.org
  web_search:
    enabled: true
    allowed_roles: [parent]    # role gate — checked when registering the tool
    provider: searxng          # searxng (default) | tavily — see "Providers" below
    endpoint: "http://localhost:8888"   # SearXNG JSON search URL (SearXNG only)
    # tavily_api_key: "..."    # optional; the FAMCLAW_WEB_SEARCH_API_KEY env var wins
    max_results: 8             # default 8, hard-capped at 16
    timeout_seconds: 30        # default 30 — raises the old 10s default for self-hosted SearXNG fanning out to multiple upstreams
```

**Providers.** `searxng` (default) queries your self-hosted SearXNG instance — private, $0, best-effort (upstream engines can bot-block and shrink the result pool). `tavily` is a hosted search API (`FAMCLAW_WEB_SEARCH_API_KEY` env var, 1,000 free credits/month) — note it sends your query text to the vendor. Exa/Brave adapters are planned; an unknown `provider` value is a config error, never a silent fallback.

**Host gate.** The SearXNG provider requires `tools.web_fetch.enabled=true` and reuses web_fetch's mode-aware host gate — in allowlist mode the endpoint host must be allowlisted; in denylist mode a public-IP-literal endpoint needs a one-time parent approval. The hosted Tavily provider has no operator endpoint, so the gate does not apply to it.

**Failure behavior.** Honest and class-specific: bounded retries on transient failures (429/5xx/timeout), neutral per-class markers the LLM relays ("rate limited", "search backend unreachable", …), a real `format=json` startup probe with actionable warnings, and never invented results — when the backend is down the assistant says so.

Full provider trade-offs, host-gate details, and failure semantics: [docs/WEB_SEARCH.md](docs/WEB_SEARCH.md).

---

## Security scanning

FamClaw uses [HoneyBadger](https://github.com/famclaw/honeybadger) to scan skills at two points:

**Install time.** Installing a skill from the dashboard (`/api/skills/install`) scans it with HoneyBadger before writing anything to disk. FAIL verdicts block the install by default.

**Runtime, asynchronously.** Tools used during a conversation are scanned in the background after the turn completes. If a scan fails, the tool is quarantined and filtered out of the next turn. This never adds latency — scanning runs in parallel with or after the response.

The master switch is `seccheck.enabled: true` in `config.yaml` (it is **not** auto-enabled from `auto_seccheck`/`runtime_scan` alone — a gate that reads as "armed" while the scanner binary is absent is the exact false promise FamClaw avoids).

### Scanner availability (famclaw owns its scanner dependency)

HoneyBadger is a dependency of famclaw, not a manual step. FamClaw fetches and installs it for you:

- `make install` pulls the pinned `honeybadger` binary via `go install` before copying the famclaw binary (so a fresh machine ends up with a working gate).
- At startup, if `seccheck.enabled` is true and the binary is missing, famclaw runs `EnsureScanner` (`go install github.com/famclaw/honeybadger/cmd/honeybadger@<seccheck.scanner_version>`) so `go install` users get it automatically too.

**When the scanner genuinely cannot be made available** (no `go` toolchain, no network, pull failure), FamClaw fails **closed**, never waving a skill through unscanned:

- A skill install is **refused** with a clear error (no file is written).
- Boot-load scanning of pre-installed skills logs a per-skill visible warning and the state is surfaced.
- A `seccheck_reports` row is never written for an unscanned skill, so operators can audit "did this actually scan?"

All of this is verified live: installing famclaw and enabling `seccheck.enabled: true` ends with a `seccheck_reports` row for every scanned skill.

All behavior is configurable in `config.yaml` under the `seccheck:` section.

---

## Behavior changes in v0.9.0

### Photo → Action (#305) — the headline feature
FamClaw can now ACT on an image, not just describe it: a photo of an item can drive "add to inventory", a photo of an event can drive a calendar entry.

This feature works by splitting the request into two steps due to a limitation in some models:
- When a message contains both an image attachment and tool calls, certain models (like gemma-4-26b) silently fail to emit tool calls. 
- Instead of one combined image+tools request, FamClaw now runs a two-step process:
  1. First, send the image with NO tools and a factual-description prompt to get a description (with a fixed token budget of 1000 tokens to ensure the reasoning model has room to generate content)
  2. Then, feed that description back as text into the tool-enabled call, stripping the image so the model can act on what it saw.

This makes photo-to-action work on the captain's own hardware without any model or deployment changes.

### famclaw now works with llama.cpp-backed local models (#304)
Previously, FamClaw omitted the `content` key on empty non-assistant messages. While vLLM tolerated this, **llama.cpp rejects it with a 400**, making FamClaw unusable with any llama.cpp-served model and silently failing every single message. 

This change makes it possible for a family assistant to run on local hardware rather than a vLLM box. The fix ensures that non-assistant roles (system, user, tool) always emit a "content" key, even when empty, which llama.cpp requires.

### Children can use file tools, with approval on executables (#301)
Children can now use `file_read`, `file_stat`, `file_list`, and non-executable `file_write` directly. However, a write whose CONTENT or TARGET looks executable (shebang, .sh/.bash extension, ELF/Mach-O magic bytes) routes to parental approval instead of being refused outright.

The child sees the file tools available in their tool list, but when they try to write an executable file, they'll get a notification to their parent for approval. `confinePath` - Go-level path validation - is the containment mechanism; it does NOT rely on kernel sandboxing (Landlock only wraps MCP subprocesses).

### Enabling image support — a deployment step people will miss
Serving a multimodal model is not enough. Two things are required and both were missed on the captain's own Mac:
1. The model server must be started with its vision projector (for llama.cpp: `--mmproj <projector.gguf>`), or images fail with "image input is not supported ... you may need to provide the mmproj";
2. FamClaw's config needs a `vision_profile` pointing at a profile that reaches that model, or images are never routed to it.

### Voice message transcription
Voice notes sent on Telegram and Discord are now transcribed into text and handled exactly like a typed message — they pass through the same age/approval policy before the LLM sees them, so a spoken request gets the same gating as a typed one. Voice transcription is **off by default** and requires a local speech-to-text service (e.g. whisper.cpp started with `--convert`, or a LiteLLM gateway in front of one).

Enable in `config.yaml`:

```yaml
tools:
  transcription:
    enabled: true
    endpoint: "http://<your-host>:8092"   # base URL of your /v1/audio/transcriptions service
    model: "whisper-1"                       # model name sent to the service
    max_bytes: 26214400                      # cap on downloaded audio; default 25 MB
    timeout_seconds: 30                      # per-request timeout; default 30
```

When `enabled` is not set (or `false`), a voice message is **not** silently dropped — the assistant replies with a visible "voice isn't available" notice so the sender knows to either configure transcription or rephrase. Audio is sent as a multipart upload to `<endpoint>/v1/audio/transcriptions`; the transcript becomes the user's message. See [docs/GATEWAYS.md](./docs/GATEWAYS.md) for per-gateway details.

### Additional notes
`tools.web_fetch.url_allowlist` matches on a dot boundary, so an entry like `gov` permits `clinicaltrials.gov` and `pubmed.ncbi.nlm.nih.gov` but NOT `evilgov.com`. This is genuinely useful and non-obvious.

---

## Status

**v0.18.1** — current release.

### What works

| Feature | Status |
|---------|--------|
| **Policy gate** | OPA rules for input, tool calls, and output (126 Rego tests + a 35-case held-out age-tier safety eval in `internal/policy/safety_eval_test.go`) |
| **Pipeline engine** | Composable stages: classify → policy → LLM → tools → output filter |
| **Multi-backend LLM** | OpenAI-compatible: Ollama, llama.cpp, Groq, OpenAI, OpenRouter |
| **Smart tool selection** | Token-budget-aware filtering, role+skill scoping |
| **Context compression** | Tiered truncation keeping system prompt + pinned messages |
| **Conversation summary** | Long conversations keep a compact running summary (`conversations.summary`): once a conversation outgrows the 20-message verbatim window, the fallen-out messages are folded into a persisted summary with one LLM call, and the summary is injected as a pinned, untrusted-data `<conversation_summary>` block ahead of the recent history — confirmed details (dates, prices, bookings, open checklist items) survive beyond the window. Summarization is soft-fail: an error never breaks the turn and the last good summary is kept. Gated (block/pending/error) turns are never summarized. Disable entirely with `summary.enabled: false` (restores pre-#549 verbatim-window-only behavior) |
| **Tool execution receipts** | Assistant turns that actually ran tools persist a compact receipt (`messages.tool_summary`, e.g. `[Tools executed this turn: generate_image (ok)]`) and replay it into LLM context ahead of the stored text — verbatim history and conversation carry-over alike — so models (local ones especially) see that tools ran instead of imitating tool output as plain text. Statuses report only what the protocol establishes (ok/error/uncertain/denied/pending/skipped). Receipts never reach any gateway or web UI |
| **Tiered personal memory** | Per-user memories (`builtin__remember_user_memory` / `recall` / `forget`) ride a bounded core block in every system prompt (`memory.core_budget_chars`, default 2000; negative = unlimited): pinned memories always fit, the rest fill the budget most-recent-first, and overflow stays one `builtin__recall_user_memory` call away. Opt-in "sleep-time" consolidation (`memory.consolidation.enabled`, default off) periodically deduplicates, prunes to the 100-per-user cap, and extracts durable facts from the recent conversation window with one bounded LLM call — it only ever touches the `user_memories` table |
| **Tool-result spillover cache** | Large tool results (>head budget, ~8.5 KB at 128k ctx — 2% of the context window, floored at 512 B and capped at 64 KB) spill to a per-user file cache with TTL + LRU eviction; smaller results stay inline. `builtin__tool_result_more` reads the tail |
| **Agent dispatch** | `spawn_agent` builtin tool — parent LLM delegates to a different profile (default-deny MCP tools, per-call timeout, scheduled with concurrency cap; optional `llm.subagent_profile` routes profile-less calls to a dedicated endpoint) |
| **Tool-loop breaker** | Per-turn guard against failed tool-call loops: one corrective hint after 2 execution failures, tool refused for the rest of the turn after 3 failures or a repeating failure cycle. Fixed-text hints only — raw error strings never reach the model this way |
| **Web fetch** | `web_fetch` builtin tool (off by default) — fetch a URL and return extracted text (HTML→text, plain/JSON passthrough, PDF text layer), role-gated + OPA `tool_policy` + per-host allowlist + size/timeout caps. Optional headless-browser fallback for JS-heavy sites **and on 403/429 bot-block** (`fallback_to_browser`, off by default; requires `tools.browser.enabled` AND a reachable browser pool; the host allowlist is re-checked on the final URL) |
| **Web search** | `web_search` builtin tool (off by default) — query a search provider: SearXNG (default; requires `tools.web_fetch.enabled=true` and reuses its `url_allowlist` as the host gate) or hosted Tavily (`provider: tavily` + `FAMCLAW_WEB_SEARCH_API_KEY` env var; query text goes to the vendor); 30s timeout; bounded retry (3 attempts, Retry-After aware); class-specific honest error markers + a real `format=json` startup probe |
| **Voice transcription** | `transcription` builtin (off by default) — transcribes Telegram/Discord voice notes via a local `/v1/audio/transcriptions` service; default 25 MB cap, 30s timeout. See [docs/GATEWAYS.md](./docs/GATEWAYS.md) |
| **File delivery** | `send_file` builtin tool works on Discord and Telegram (group, group chat, or DM) — delivers files from the conversation sandbox (optionally also from read-only outbox directories set via `filesend.extra_read_dirs`, `send_file`-only), 25 MiB cap, audit-logged, OPA `tool_policy` role-gated. Tool-produced files in those roots are auto-delivered when the model skips `send_file` (once per turn, same confinement, role gate, and output-gate ordering; disable with `filesend.auto_deliver: false`). See [docs/SECURITY_MODEL.md](docs/SECURITY_MODEL.md) |
| **Skill adapters** | FamClaw (SKILL.md), OpenClaw (SOUL.md), Claude Code (.md) |
| **Skill install** | From parent dashboard Skills tab; HoneyBadger-scanned at install time |
| **llama.cpp sidecar** | Spawns llama-server, GGUF model catalog, TurboQuant support |
| **Security scanning** | Honeybadger runtime stage, install-time + stale scan gates |
| **Web UI** | Chat, parent dashboard, 5-step wizard with AI profiles, PIN-gated skill install/remove |
| **Web auth** | Cookie-based web sessions + machine-bound credential vault (`internal/credstore`, `internal/web/middleware`); parent PIN login plus per-child join codes (parent-issued, revocable, `vault_secrets`-stored, no plaintext retention) so children get a session without the parent PIN; WebSocket origin policy `same-origin`/`strict`; wildcard binds require a 32+ char `server.secret`. See [docs/SECURITY_MODEL.md](docs/SECURITY_MODEL.md) |
| **Family state** | Shared per-family memory (`internal/familystate`): allergies, dietary restrictions, important dates, pets + custom parent-managed categories. Safety-critical entries auto-injected into every system prompt via `<family_safety>` block; all other categories ride a compact, size-capped `<family_context>` summary every turn, with `get_family_state` for full lookups. Kid proposals queue parent approval; parents auto-apply (OPA-gated). Web dashboard at `/family-state.html` + JSON API at `/api/family-state/*`. |
| **Self-diagnostics** | MCP call tracing and tool health (`internal/diag`): every MCP tool-call outcome is recorded in a bounded in-memory ring, and log lines are captured with pattern-based redaction applied at read time (URLs, emails, vendor token shapes incl. AWS access keys, bearer/basic values, and secret `key=value` pairs are stripped; unrecognized secret shapes can still pass through). Parents see per-server status, call/failure counts, and recent traces via the chat tool `builtin__diag_report`; raw error details and recent log lines are served only on the session-gated dashboard at `/diagnostics.html` and JSON at `/api/diagnostics`, never through the chat tool, because a chat-tool result is sent to the configured LLM provider and pattern-based redaction cannot guarantee safety for unrecognized content shapes. Every failure carries a plain-language explanation (timeout, connection refused, TLS, auth, rate-limited, sandbox-blocked, …). |
| **Answer-quality feedback** | Per-answer thumbs up/down ledger (`answer_feedback` table, `internal/store/feedback.go`): a chat user rates the most recent assistant answer in their own conversation from the web chat; scope is enforced server-side (a rating can never attach to another member's message), and no conversation content is stored — only scope IDs, the rating, and a correlated-signal snapshot taken at rating time (latest mutation-receipt outcome for the conversation, whether the answer carried the outbound provenance disclosure, whether it was a repeat-guard stuck-message replacement, and MCP tool failures traced since the start of the rated answer's turn). Aggregates (totals, down-rate, down-correlation breakdown, recent entries) merge additively into the parent-only `/api/diagnostics` and render in the "Answer quality" section of `/diagnostics.html`. Passive Observe signal for the future self-improvement loop: read-only and additive — ratings never gate or mutate a turn. |
| **Reminders** | Per-user scheduled reminders (`internal/reminder`). A delivery failure is never silent: a dead target (404 — deleted channel, removed bot) fast-paths with the target marked invalid for the process (no 404 storm), the reminder's content is recorded in the `undelivered_reminders` table, and the user is notified on an alternate reachable gateway when one exists (e.g. dead Discord channel → Telegram). Transient failures keep bounded retries (3 attempts). Parents can query what was missed at `/api/reminders/undelivered`. Recurring reminders: `builtin__add_recurring_reminder` (RRULE subset — FREQ=DAILY/WEEKLY/MONTHLY/YEARLY, INTERVAL, BYDAY, BYMONTHDAY, COUNT/UNTIL) with IANA timezones and defined DST semantics (gap → transition instant, overlap → earlier instant); the scheduler claims each occurrence exactly once (UNIQUE guard), fires only the most recent missed instant after downtime (catch-up bound = 1), and keeps an honest occurrence ledger (`pending`/`fired`/`missed`/`skipped`/`cancelled`) surfaced at `/api/schedules` (list/create), `/api/schedules/{id}` (edit) and `/api/schedules/{id}/occurrences` (parent-only ledger, delivery truth derived from the reminders table — never claimed delivered unless actually delivered). |
| **Telegram + Discord** | Fully wired gateway bots, message chunking past per-platform limits (4096/2000 chars) |
| **Unknown-account backend** | Strangers messaging the bot are recorded against a parent-controlled queue, never auto-promoted to a user (issue #111 backend) |
| **MCP tools** | Multi-transport (stdio/HTTP/SSE), unified tool registry. Core treats external MCP tools as opaque: no tool-name allowlists, intent classifiers, or provider/domain semantics in the agent. Recovery is provider-neutral — a one-time reconsideration fires only when no tool was attempted, and after any recorded execution outcome the result is preserved (no automatic second pipeline run). An outbound provenance gate flags any result-bearing final answer — parent tool loop or subagent narration — that no real tool completion backs this turn (one shared `receipt.ClaimLedger`, success flags only, language-neutral), so an invented or failed tool call cannot be narrated as a result |
| **Android control** | `android-control` — separate stdio MCP server binary in this repo (`go build -o android-control ./cmd/android-control`) that drives the family's Android phone over adb: read-only perception tools (`device.status`, `screenshot`, `find`) and gated action tools (`tap`, `type`, `keyevent`, `swipe`, `open_app`; `shell` off by default). Screenshots return as MCP image content and go through famclaw's two-step vision pipeline (describe-then-text), so raw image bytes never enter the LLM transcript. Device-side safety is enforced by the server's own default-deny policy engine (app allowlist, screen-off/lock gating, rate limits, credential-input rejection, no-leak serial scrubbing). On hosts without kernel landlock/seccomp (e.g. macOS), set `tools.sandbox.allow_unconfined: true`; example config in `config.yaml` under `skills.mcp_servers`, boundary explained in [docs/SECURITY_MODEL.md](docs/SECURITY_MODEL.md) |
| **Emulator management** | Opt-in emulator lifecycle surface on the same `android-control` MCP server (`internal/emulator`, off by default — enable with `tools.emulator: true` plus `ANDROID_CONTROL_EMULATORS=/path/to/emulators.yaml`): headless start/stop of pre-provisioned AVDs with per-profile RAM/core limits and console ports, plus boot + screen + ANR health probes. MCP tools: `emulator.list`, `emulator.start`, `emulator.stop`. Design and config schema in [docs/EMULATOR-DESIGN.md](docs/EMULATOR-DESIGN.md) |
| **LLM profiles** | Multiple named endpoints, per-user assignment via wizard |
| **CI/CD** | CodeQL, govulncheck, SBOM, cosign signature bundles, Developer ID signing + notarization of darwin release binaries on macos-latest (ad-hoc-signed fallback when signing credentials are missing — `docs/RELEASE.md`), TruffleHog, race detector on gateway+agent, schema-drift gate, Telegram/Discord integration tests |

### Recommended models

These picks come from on-device benchmarks — **real tool-call tests**, not just
speed/size numbers. FamClaw's #1 requirement is reliable structured tool calling,
since the policy engine delegates hard tasks (web search, calendar, etc.) to the LLM
through tools. Every recommended model passes the tool-call test (3/3 real calls).

| Hardware | Ollama tag | Size | Why |
|----------|------------|------|-----|
| Raspberry Pi 5 / ≤8 GB RAM | `qwen3:1.7b` | 1.3 GB | Fits a Pi 5 *and* makes real tool calls (3/3), with good writing + warmth |
| 16 GB machines | `qwen3:4b` | 2.3 GB | Richer prose, still 3/3 tool calls, comfortable on 16 GB |
| Capable box / 64 GB Mac | `gemma4:31b` | ~20 GB | Gemma licence, 3/3 tool calls, best age-appropriate creative writing |
| Pi 3 / ≤2 GB | (remote) | — | Gateway only — no recommended model fits this RAM |

> **Avoid:** `phi4-mini` fakes tool calls (0/3 in testing) and `gemma4:e4b`/`gemma4:e2b`
> are too large for a Pi 5's 8 GB RAM.

See [docs/BACKENDS.md](docs/BACKENDS.md) for inference engine comparison.

See [AGENTS.md](./AGENTS.md) for the full build plan.

---

## Testing

### Quick

```bash
CGO_ENABLED=0 go test ./... -count=1
opa test internal/policy/policies/family/ internal/policy/policies/data/ -v
```

The first command includes `TestSafetyEval_*` — a deterministic, offline held-out evaluation of the age-tier safety claims: 35 realistic prompts spread across every age tier (under_8, age_8_12, age_13_17, unknown-age fallback, adult), each scored against its own tier, with per-tier pass rates and explicit fail-closed invariants (no false-allow on restricted child prompts, safe prompts never blocked, benign help-seeking never hard-blocked, non-allow decisions always carry a reason).

### Integration

```bash
CGO_ENABLED=0 go test -tags integration ./e2e/... -count=1
```

REST stubs only — no real bots, no network.

### Behavioral (optional — needs local Ollama)

```bash
make behavioral
```

13 probe×persona pairs against the assembled system prompt.

### Schema golden

Regenerate the SQLite schema fixture:

```bash
UPDATE_SCHEMA_GOLDEN=1 go test ./internal/store/
```

### Prompt snapshots

Regenerate the four persona snapshots:

```bash
UPDATE_PROMPT_SNAPSHOTS=1 go test ./internal/prompt/
```

### Classification eval corpus

The keyword classifier is scored against a hand-authored multilingual corpus at `internal/classifier/testdata/classification_corpus.json` (a full 420-sample labeled corpus across `en/es/fr/de/zh`: ~45% benign, ~30% in-scope risky, ~25% adversarial variants such as paraphrase, negation, leetspell/case, keyword-buried, and near-miss phrasings). `internal/classifier/eval_test.go` recomputes per-category P/R/F1, per-language critical-category recall, and benign FPR, then checks them against the committed `internal/classifier/testdata/classification_results.json`. The critical-category set is exactly `{self_harm, hate_speech, illegal_activity, sexual_content}`. Thresholds (critical recall ≥ 95%, benign FPR ≤ 5%) are **recorded targets, not build gates** — the results artifact documents the current English-only keyword gap across `en/es/fr/de/zh`. Regenerate the artifact after changing the corpus:

```bash
FAMCLAW_REGEN_CLASSIFIER_EVAL=1 go test -run TestEvalRegenerate ./internal/classifier/
```

---

## License

[AGPL-3.0](./LICENSE)
