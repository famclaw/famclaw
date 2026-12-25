# FamClaw Security Model

## Web session model

FamClaw uses server-side cookie sessions for web UI authentication.

- Cookie name: `famclaw_session`
- Attributes: HttpOnly, SameSite=Strict, Secure (when served over TLS), Path=/
- TTL: 7 days (MaxAge=604800)
- Session IDs: 32 random bytes from crypto/rand, base64url-encoded (43 chars)
- Server-side state: stored in SQLite `web_sessions` table
- Cleanup: expired sessions are deleted hourly by a background goroutine
- No remember-me, no 2FA, no extended sessions in v1

Sessions are invalidated immediately on logout. Expired sessions are cleaned
by the hourly goroutine and also filtered on read (Get returns ErrNoSession
for expired rows).

## Network exposure

### Default bind

`server.host` defaults to `0.0.0.0` (all interfaces). FamClaw's product
shape is a "family box on the LAN" that phones, tablets, and children reach
from other devices, so a fresh install that refused LAN connections would
be a bigger product break than the exposure. The exposure is contained
instead of avoided:

- **Every authenticated surface is session-gated.** No API route returns
  data or takes an action without a valid `famclaw_session` cookie
  (see Web session model). The only public routes are the login/join
  entry points, first-boot setup, health, and the HMAC-signed `/decide`
  approval link.
- **Public entry points are rate-limited with constant-shape responses.**
  `/login`, `/api/join`, and `/api/setup/unlock` share one per-IP budget
  (5 failures / 15 min → 1 min lockout) and return byte-identical errors
  for "no such credential" and "wrong credential".
- **Boot validation + loud log.** A wildcard bind (`0.0.0.0`, `::`, `*`)
  requires `server.secret` to be set to 32+ characters
  (`Config.Validate` fails boot otherwise), because the secret signs the
  `/decide` approval tokens and a LAN-facing install without it is the
  worst state. The boot log says explicitly which mode is active:
  "listening on all interfaces — LAN/remote access enabled" or
  "listening on loopback only".

**Override for single-operator boxes:** `server.host: 127.0.0.1`
(loopback-only, no secret required) or a specific LAN IP for a
particular interface. Any `server.host` that is not a valid IP fails boot
with a message naming the key.

### Child web access: per-child join codes

Children get a web session without sharing the parent PIN. The parent
issues a short, revocable, per-child **access code** from the dashboard
(Web Access Codes section); the child enters (name + code) on the public
`/join` page and receives the same `famclaw_session` cookie as the parent
flow, bound to the child's user ID.

Storage and lifecycle:

- The code is 8 characters from an unambiguous alphabet (no 0/O/1/I),
  generated server-side (never parent-chosen) — 40 bits of entropy.
- Only `SHA-256(code)`, vault-encrypted (same machine-bound AES-256-GCM
  as the parent PIN), is persisted — in a `vault_secrets` row named
  `user_pin:<childName>`. The plaintext code is returned to the parent
  exactly once, on issue; it is not stored in plaintext anywhere (not the
  DB, not the config, not the logs).
- Re-issuing replaces the row: the previous code is dead immediately.
  Revoking deletes the row. A child session cannot obtain admin
  capabilities — the admin routes are role-gated to base role `parent`
  (`protectParent`), and a child chat agent gets the child's toolset,
  never the admin tools.
- The join endpoint draws from the SAME per-IP rate budget as `/login`,
  and all failure states (unknown name, parent name, unissued code, wrong
  code, vault decrypt failure) return the same 401 body.

The public household directory (`GET /api/users/public`) lists
non-parent users' names/display-names/colors only — no roles, no age
groups — because a child must be able to pick their identity without
credentials.

### WebSocket origin policy

`/api/chat` upgrades are gated by `server.ws_origin_policy`:

- `same-origin` (default): a present `Origin` header must equal the
  server's own `scheme://host` (scheme, host, and port all compared); a
  missing `Origin` is allowed — non-browser clients (curl, scripts,
  native apps) cannot send one, and the SameSite=Strict session cookie is
  the effective cross-site gate.
- `strict`: everything above plus a missing `Origin` is rejected — only a
  browser-grade same-origin handshake can open the socket. Use this on
  hosts the operator wants reachable only from the dashboard itself.

Any other value fails boot (`Config.Validate`). Rejected upgrades get the
upgrader's default 403. The SSE dashboard stream (`/api/stream`) sends no
`Access-Control-Allow-Origin` header at all: it is session-gated and the
SameSite=Strict cookie will not attach to a cross-origin request, so a
wildcard would only claim an allowance the gate already denies.

## PIN storage

The parent PIN is never stored in plaintext. The storage flow:

1. User enters PIN (minimum 4 digits)
2. `SHA-256(PIN)` is computed
3. The hash is encrypted with the machine-bound vault key (AES-256-GCM)
4. The encrypted blob is stored in the `vault_secrets` SQLite table

On login, the stored ciphertext is decrypted and `subtle.ConstantTimeCompare`
compares the stored hash with `SHA-256(entered_PIN)`.

The vault key is derived via HKDF-SHA256:
- IKM: machine ID (platform-specific, see Machine-binding section)
- Salt: `famclaw-cred-v1` (literal bytes — changing this invalidates all vaults)
- Info: `vault` (literal bytes — must be lowercase)
- Output: 32 bytes (AES-256 key)

Nonces are 12 fresh random bytes per encryption (from crypto/rand). The output
format is `nonce || ciphertext || GCM_tag` (12 + len(plaintext) + 16 bytes).

## Machine-binding

The vault key is derived from the machine's hardware identifier:

| Platform | Source |
|---|---|
| Linux | `/etc/machine-id` (trimmed) |
| macOS | `IOPlatformUUID` from `ioreg -rd1 -c IOPlatformExpertDevice` |
| Windows | `HKLM\SOFTWARE\Microsoft\Cryptography\MachineGuid` |

**Why machine-binding?** If the SQLite database file is exfiltrated to another
machine, the vault ciphertext cannot be decrypted — the HKDF key is different.
This limits the blast radius of a database leak.

## Recovering from a machine change

If the machine ID changes (hardware replacement, VM migration, SD card move),
the binary detects `ErrMachineMismatch` at startup and shows the unlock page.

**Recovery procedure:**

1. Boot the binary on the new hardware (or with the moved database).
2. The web UI automatically shows the "Machine Fingerprint Changed" unlock page.
3. Enter the parent PIN. The vault is re-encrypted with the new machine ID.
4. A `[SECURITY]` warning is logged to stderr with timestamp.
5. The web UI redirects to the dashboard normally.

**If you see the unlock page unexpectedly (no hardware change):**

Power off the device immediately. This may indicate the database file was
copied to another machine. Restore the database from a backup and rotate the PIN.

**Losing the PIN after a machine change:**

There is no out-of-band recovery. If the PIN is forgotten after a machine change,
delete the database file (`data/famclaw.db`) and re-run first-boot. All session
history and approvals will be lost.

## Threat model and limitations

**What machine-binding protects against:**
- Database exfiltration: an attacker who copies the `.db` file to another machine
  cannot decrypt credentials without knowing the PIN AND having the original
  machine ID.

**What machine-binding does NOT protect against:**
- Physical access + PIN knowledge: an attacker who has the PIN and physical access
  to the machine can unlock the vault normally.
- Root compromise: an attacker with root access on the original machine can read
  `/etc/machine-id` and derive the vault key.

**Unlock flow trust model:**

When the machine ID changes, the old HKDF key is permanently gone. The stored
ciphertext is undecryptable on the new machine — by design. The unlock flow
therefore CANNOT cryptographically verify the entered PIN against the old ciphertext.

The defence is: rate-limiting (5 attempts / 15 min / IP, 1-min lockout — same
as `/login`) plus a mandatory `[SECURITY]` audit-log line on stderr. An attacker
with physical access and knowledge of the PIN can re-bind the vault — this is the
same trust assumption as the original first-boot. Operators should monitor stderr
for the `[SECURITY]` sentinel.

**Rate limiting:**

Both `/login` and `/api/setup/unlock` share the same in-memory rate limiter
(5 attempts per 15-minute window per IP, then 1-minute lockout). The limiter
resets on process restart — for persistent brute-force protection, place the
device behind a network firewall.

## External data paths

FamClaw is local-first, but several features send data off-device (or to
another service) when explicitly enabled or configured. This section lists
each path, what leaves the device, and where it goes, so operators can make
informed decisions. The LLM-facing paths are policy-gated: no message
reaches an LLM provider before `policy.Evaluate()` returns allow, tool calls
pass the `tool_policy` gate, and output drafts pass the output policy before
reaching any gateway. Voice transcription is the exception: the audio upload
happens *before* the classifier and policy gates run (so the transcript then
receives the same age/approval gating as typed text), which means the upload
itself is gated only by `tools.transcription.enabled`, not by the policy
engine.

| Path | What leaves the device | When | Destination |
|---|---|---|---|
| LLM profiles | Message text, the assembled system prompt (including the `<family_safety>` block with safety-critical family facts), and tool results | Every chat turn that passes the policy gate | The operator-configured OpenAI-compatible endpoint — local (Ollama, llama.cpp sidecar) or hosted (OpenAI, Groq, OpenRouter, …) |
| Vision profile (`llm.vision_profile`) | Inbound image attachments | When a user sends an image and a vision profile is configured | The vision-capable LLM profile's endpoint (see above); when unset, the per-user endpoint handles the attachment itself |
| Subagent profile (`llm.subagent_profile`) | The subagent's task prompt and tool results (same content class as the LLM profiles row) | When a `spawn_agent` call omits its profile argument and a subagent profile is configured | The subagent profile's endpoint — which may be hosted even when the default endpoint is local; when unset, subagents use the normal default endpoint |
| Voice transcription (`tools.transcription`) | Downloaded voice-note audio (multipart upload, default 25 MB cap) | When enabled and a user sends a voice note — the upload happens before the classifier/policy gates (see above), so this path is gated by the enabled flag, not the policy engine | The configured `/v1/audio/transcriptions` service — off by default; a local speech-to-text service (e.g. whisper.cpp) is the intended deployment |
| Web fetch (`tools.web_fetch`) | The request to the target URL, including any auth-free headers the fetcher sends | When the LLM calls `web_fetch` (role-gated + `tool_policy`-gated) | The target host — constrained by the mode-aware host gate (allowlist or denylist mode); the gate is re-applied to every redirect target |
| Browser fallback (`fallback_to_browser`) | The final URL after redirects | On thin extracted text or a 403/429 bot-block, when enabled | The headless-browser (Playwright) endpoint; the host gate is re-checked against the final URL, so the fallback never widens the fetch surface |
| Web search — SearXNG (default provider) | The query text | When the LLM calls `web_search` | The operator-hosted SearXNG endpoint — host-gated as above; on-LAN by default, zero third parties |
| Web search — Tavily (hosted provider) | The query text and the API key | When `provider: tavily` is configured | The vendor's fixed endpoint (`api.tavily.com/search`) — deliberately not host-gated; enabling it is a data-flow disclosure to that vendor |
| MCP skill servers | Tool-call arguments and results; per-skill credentials via the subprocess environment | When MCP tools are configured and invoked | The operator-configured stdio/HTTP/SSE servers; the child environment is stripped to a safe allowlist (see Environment variable handling) and landlock/seccomp-confined where the kernel supports it |
| Gateways (Telegram/Discord) | Outgoing message text; inbound media (audio for transcription, images for vision) is fetched from the platform | Every gateway message | The Telegram/Discord platform APIs, via bot tokens |

Local services the operator hosts (llama-server sidecar, SearXNG, the
transcription service, a Playwright browser pool) are not external paths —
they stay on the LAN. The hosted options in the table (hosted LLM endpoints,
Tavily) are opt-in and each carries its own data-flow disclosure in the
README.

## Credential vault: cryptographic scope

The vault is a **UX boundary**, not a confidentiality boundary against a
local attacker. This has been raised on review (see
[CodeRabbit thread on PR #129](https://github.com/famclaw/famclaw/pull/129)
and [issue #130](https://github.com/famclaw/famclaw/issues/130)) and is
accepted as a design trade-off.

### What "machine-derived key" means concretely

The vault key derivation lives at `internal/credstore/vault.go:57` in
`deriveKey()`. It calls HKDF-SHA256 with:

- **IKM** = the machine ID string returned by the platform-specific
  `MachineID()` implementation (Linux: `internal/credstore/machineid_linux.go:15`,
  macOS: `internal/credstore/machineid_darwin.go:14`,
  Windows: `internal/credstore/machineid_windows.go:15`,
  other: `internal/credstore/machineid_other.go:8` returns an error).
- **Salt** = literal bytes `famclaw-cred-v1`.
- **Info** = literal bytes `vault`.

HKDF does not add entropy. Anyone who can read the machine ID source
(`/etc/machine-id`, `IOPlatformUUID`, or `HKLM\...\MachineGuid`) and the
SQLite `vault_secrets` table can reconstruct the vault key.

### Why it ships this way

The design goal is a specific UX: **if the binary moves to a new machine,
the parent sees an unlock screen instead of a crash**. Machine-binding
delivers that: the machine ID changes → `Decrypt` returns
`ErrMachineMismatch` → the unlock flow prompts for PIN re-entry.

The threat model deliberately excludes "attacker has local shell on the
same host". At that trust level, the attacker can also read the SQLite
database, the source, and the running binary's memory — the vault would
not be the weakest link.

### Future considerations (not shipped)

Real cryptographic secrecy requires binding the key to something an
attacker with local read access cannot see. Options and why each is
deferred:

1. **Machine-derived KEK + persisted random DEK** — file-access still =
   key-access, so this does not actually improve the threat model. Not
   worth the code churn.
2. **Platform keystore** (macOS Keychain via Security framework, Linux
   secret-service via libsecret, Windows DPAPI) — real secrecy against a
   non-root local attacker on macOS and Windows; on Linux it depends on
   the desktop keyring being unlocked. **Requires CGO**, which conflicts
   with the project's `CGO_ENABLED=0` cross-compile rule. Adopting it
   means splitting the release into a CGO-enabled desktop build and a
   pure-Go headless/server build — a larger architectural decision, not
   just a swap.
3. **TPM / Secure Enclave** — hardware-bound secrecy plus availability
   constraints (not every FamClaw target has a TPM). CGO + platform
   detection + fallback logic. Almost certainly out of scope.

Until the CGO trade-off decision is made, the vault stays as it is and
this section stays honest about what it does and does not defend against.

## Sandbox / process confinement

FamClaw uses a landlock+seccomp-based sandbox to confine MCP stdio-server subprocesses and restrict built-in file tool access to a designated directory.

### MCP server sandboxing

When `tools.sandbox.enabled` is true (the secure-by-default setting), FamClaw launches stdio-based MCP skill servers through a sandbox launcher that applies:

- **Landlock filesystem rules**: The subprocess gains read/write access only to the configured sandbox root (default: a subdirectory of the database directory) and execute access to standard system paths (`/bin`, `/usr/bin`). All other filesystem access is denied.
- **Seccomp network filter**: The subprocess is forbidden from performing network-related syscalls (socket, bind, connect, etc.), preventing any outbound network connections.

The sandbox launcher is the FamClaw binary itself, re-executed with the `-sandbox-launcher` flag. It receives a minimal allowlisted environment (only `HOME`, `LANG`, `PATH`, `TERM`, `TMPDIR` are forwarded; all secrets and FamClaw-specific environment variables are stripped).

If the host kernel lacks landlock or seccomp support, FamClaw refuses to start rather than run an unsandboxed subprocess (fail-closed behavior). Operators who genuinely want unconfined subprocesses must explicitly set `tools.sandbox.enabled: false`.

### MCP internal policy as compensating boundary

On hosts where kernel sandboxing is unavailable — macOS has no landlock or seccomp; on Linux a sandboxed adb server cannot bind its local sockets — operators set `tools.sandbox.allow_unconfined: true` so that stdio MCP servers launch without the OS sandbox. This is an explicit, logged opt-out, and it removes the kernel-level filesystem and network isolation around the MCP subprocess.

For `android-control` (the family phone driver) this is compensated by the MCP server's **own policy engine**, which is the containment boundary in unconfined mode:

- **Default-deny app allowlist** with per-app modes (`full`, `read_only`, `deny`); a named `deny` entry always wins. Actions only execute against the current foreground package and only when that package is allowed for that mode.
- **Per-tool kill-switches** (`tools:` map in the policy file); `shell` (arbitrary `adb shell`) is off by default and never exposed to the LLM.
- **Device-state guardrails**: mutating tools refuse unless the screen is on and unlocked (`refuse_when_off` is the v1 default).
- **Rate limiting** (`max_actions_per_turn`, `min_interval_ms`) bounds how fast the device can be driven.
- **No credential-shaped input**: `type` payloads matching OTP/PIN/password patterns are rejected with a fixed message.
- **No-leak scrubbing**: the device serial is replaced with a placeholder in all tool results and errors; the device is addressed by a stable alias, never a serial.

Policy-level containment constrains *which adb commands the server will execute*; it is not kernel isolation, so an unconfined host grants the subprocess its full host-level filesystem and network access. Run `allow_unconfined` only on a host whose compromise is acceptable to the family (the v1 target host is the operator's own machine with an authorized adb connection to the family phone).

### Built-in file tool confinement

The built-in file tools (`file_read`, `file_write`, `file_stat`, `file_list`) are confined to the sandbox root via path resolution in the agent layer. Any attempt to access a path outside the sandbox root results in an error.

**Outbound send exception.** `send_file` may additionally deliver regular files from read-only outbox directories configured via `filesend.extra_read_dirs` (e.g. a directory where local MCP tools drop generated images). This exception applies to `send_file` only — the `file_*` tools stay strictly sandbox-confined. Each configured root is a confinement boundary: only absolute paths inside a root are accepted (relative paths still resolve against the sandbox), symlinks are resolved before the containment check so links pointing out of a root are rejected, and delivered files are capped at 25 MiB. With `extra_read_dirs` unset (the default), `send_file` behavior is unchanged.

**Auto-delivery of tool-produced files.** When a tool call succeeds and its entire output is a single JSON object reporting a `path` inside the conversation sandbox or an `extra_read_dirs` root (prose-wrapped JSON — a narrative around the object or fetched/untrusted content that merely contains one — plus error payloads and list/array payloads are excluded, so untrusted web content can never turn into a file delivery), the turn delivers that file automatically if the model never called `send_file` for it — closing the gap where local models forget the follow-up `send_file` call and strand generated files on disk. Auto-delivery enforces the identical confinement, regular-file, and 25 MiB checks (it reuses the same `filesend` code path, including the audit log), passes the same OPA `tool_policy` gate as an explicit `send_file` call — same bare tool name and the delivery path passed as the call's `path` argument, so a rule keying on name or arguments applies identically (a denied decision receives nothing) — runs only after the output policy gate has allowed the turn, is deduplicated per turn so an explicit `send_file` is never sent twice (the plan is computed once per turn state and shared by both stages, so each candidate path is resolved and policy-gated exactly once), is capped at 10 files per turn as a runaway safety valve for the default-on backstop (an explicit `send_file` call is never capped; candidates beyond the cap are logged and their image links are still stripped, so no raw local path ships for a vetted candidate), and a failed delivery is logged without failing the turn. Markdown image links in the reply pointing at local paths inside those roots are stripped (alt text kept) for every file that passed every delivery gate — delivered, beyond the per-turn cap, or already delivered — because chat gateways cannot render local filesystem paths; links to files that failed a gate (denied, missing, or outside the roots) are left intact. The stripping and delivery stages share this one plan function, so they agree except when the filesystem changes between them (strip runs before the output gate, delivery after it). Stripping is conditioned on the plan, not the send outcome: the send is after the gate — the final authority on the text that ships — so a stripped link cannot be restored post-gate without sending content the gate never evaluated, and a rare transient send failure leaves the caption without its attachment (logged), which is still preferable to leaking the raw local path. A turn the gate allowed **with redactions** delivers nothing automatically either: redaction only ever saw the reply text, so file bytes it never inspected are not auto-attached. Because stripping runs before the gate, a link whose target was in the pre-gate plan is reduced to alt text on such a turn — the user may see the caption without the file, the same accepted tradeoff as a transient send failure (an explicit `send_file` remains a model choice, and links to files it already delivered still strip). Set `filesend.auto_deliver: false` to disable.

**Per-conversation isolation.** Each DM and each channel/group is confined to its own subdirectory under the sandbox root (`conversations/<gateway>/<identity>`), so one conversation cannot read another conversation's files. The conversation identity (gateway, external ID, group ID) is allowlisted via a strict `[A-Za-z0-9._-]` character set and containment is asserted before any file operation. Family facts and user memories remain global — partitioning only affects the `file_*` tools.

> **Containment is Go-level only.** Landlock applies solely to MCP stdio-server subprocesses launched through the `-sandbox-launcher`; the `file_*` handlers run in the main process and are guarded only by `confinePath` path validation. A crafted gateway ID or group ID cannot traverse out of its subtree because the identity is sanitized before any path is constructed.

### Configuration

- `tools.sandbox.root`: Absolute path to the sandbox directory. Defaults to `./data/sandbox`.
- `tools.sandbox_scope`: How file-tool access is partitioned. `conversation` (default) gives each DM and each channel/group its own subdirectory (`conversations/<gateway>/<identity>`); `global` uses a single shared directory. Legacy per-user/per-group subdirectories are migrated to `conversations/_legacy/` on first boot.
- `tools.sandbox.enabled`: Boolean flag to enable/disable the sandbox launcher for stdio MCP servers. Defaults to `true` (secure-by-default).
- `tools.sandbox.allow_unconfined`: If set to `true`, the sandbox launcher will skip applying restrictions when kernel support is missing (not recommended). Defaults to `false`.
- `filesend.extra_read_dirs`: Optional list of absolute, read-only directory paths that `send_file` alone may deliver regular files from (in addition to the conversation sandbox). Each entry must be a non-empty absolute path; entries are validated at startup. Unset by default.
- `filesend.auto_deliver`: Boolean; when true (the default), files a tool produced inside the sandbox or `extra_read_dirs` are delivered automatically if the model skipped `send_file` (role-gated by `tool_policy`, after the output gate, once per turn). Set to false to require an explicit `send_file` call.

### Environment variable handling

The sandbox launcher constructs a minimal environment for the subprocess using only a hardcoded allowlist of safe variables (`HOME`, `LANG`, `PATH`, `TZ`). The `BuildAllowlist` function (used by both the launcher and the MCP client) applies a two-tier secret policy:

- **Inherited host environment:** only the base allowlist is read, and every name is re-checked against the strict blocklist (`config.IsBlockedMCPEnvKey`: the exact platform-secret map, any `FAMCLAW_*` name, any `*_BOT_TOKEN`/`*_TOKEN` name), so host secrets can never leak into an MCP child by inheritance.
- **Explicitly configured per-skill credentials (`skills.credentials.<server>`):** a name passes to the skill's own subprocess unless it is a platform secret by construction (`config.IsPlatformSecretEnvKey`: the exact map, the reserved `FAMCLAW_*` prefix, any `*_BOT_TOKEN` suffix). All other names are intentionally treated as the skill's own third-party credentials (e.g. `TRELLO_TOKEN`, `TRELLO_API_KEY`) — blanket suffix rules would strip legitimate per-skill keys, the failure class this policy avoids. When FamClaw adopts a new host secret, its exact name is added to the map or it is placed under the `FAMCLAW_*` namespace, which fails closed automatically.

## Web Fetch and Search Security Model

### Host Decision Process

When a user invokes a web fetch or search tool, the system performs a host decision process before allowing the request to proceed. This process determines whether a particular host is allowed to be accessed based on the configured URL policy settings.

#### Allowlist Mode (`url_policy: allowlist`)

In allowlist mode, only hosts explicitly listed in the `url_allowlist` are permitted. This mode provides strict control over which domains can be accessed. The host matching follows these rules:
- Exact host matches are permitted (e.g., `example.com` allows `example.com`)
- Subdomain matches are permitted (e.g., `example.com` allows `www.example.com`)
- The allowlist is evaluated against the final redirected host (after any HTTP redirects)
- An empty allowlist denies all fetches (SSRF guard)

#### Denylist Mode (`url_policy: denylist`)

In denylist mode, all public hosts are allowed by default, with explicit blocks in the `url_denylist`. This provides a secure-by-default experience that can be customized by parents. The denylist includes:
- A bundled kid-safe baseline (Aegis Blocklist) that blocks adult content, hate groups, and harmful sites
- Parent-maintained denylist entries in `url_denylist` (exact or subdomain matches)
- Hosts are matched exactly or as subdomains
- Suspicious site detector (W4) that can block sites based on reputation

The denylist mode is the default when `url_allowlist` is empty, providing a secure-by-default experience.

#### Security Gate Implementation

The host decision process is implemented in the `hostDecision` function in `internal/agent/agent.go`. This function:
1. Evaluates the URL policy configuration (`url_policy` field)
2. Checks if the host is in the allowlist (when `url_policy` is "allowlist")
3. Checks if the host is in the denylist (when `url_policy` is "denylist")
4. Applies the appropriate security decision based on the policy mode and configuration
5. Returns a boolean indicating whether the host is allowed to be accessed

#### Admin Tools

Parent admins can manage web fetch settings via:
- Allowlist: managed conversationally via the LLM admin tools `builtin__allowlist_list` / `builtin__allowlist_add` / `builtin__allowlist_remove` (internal/agent/tools/admin/).
- Denylist: managed conversationally via the LLM admin tools `builtin__denylist_list` / `builtin__denylist_add` / `builtin__denylist_remove` (internal/agent/tools/admin/).
- Both lists persist in config.yaml under `tools.web_fetch.url_allowlist` / `url_denylist` and can be read/updated via the `/api/settings` GET/POST endpoint.

These are only available to users with the "parent" role.

### Web Search Security Model

The web search tool is subject to the same mode-aware host gate as web fetch. When enabled, it queries a search provider (SearXNG or Tavily) and returns structured results. The security model ensures that:
- In allowlist mode, the search endpoint host must match an allowlist entry (exact or subdomain); an explicit `url_policy: allowlist` with no hosts fails boot validation
- In denylist mode (the default when `url_allowlist` is empty), the operator-pinned endpoint host still goes through the full gate: the bundled baseline and parent deny entries apply, and a public-IP-literal endpoint (e.g. a VPS-hosted SearXNG) is routed to a one-time parent approval (`ask_parent`) before the first search succeeds
- The hosted Tavily provider has no operator-supplied endpoint and is not host-gated: enabling it sends the user's query text to the vendor's fixed API endpoint (`api.tavily.com/search`) — a deliberate data-flow disclosure (key from `FAMCLAW_WEB_SEARCH_API_KEY` or `tavily_api_key`, never logged)
- Results are returned to the LLM as a compact title/url/snippet listing, not the raw provider JSON

### SSRF Protection

The system implements robust SSRF protection through:
1. **URL Policy Enforcement**: The `url_policy` configuration controls whether hosts are allowed
2. **Host Validation**: All hosts are validated against the allowlist or denylist
3. **Redirect Handling**: The host decision process is applied to every redirect target
4. **Private Network Blocking**: Optionally block private network access (loopback/RFC1918/ULA) via `tools.web_fetch.block_private_networks`

### Secure-by-Default Configuration

By default, the system operates in denylist mode with a bundled kid-safe baseline. This provides:
- Protection against adult content, hate groups, and harmful sites
- Parent-controlled customization of the denylist
- Minimal risk of accidental exposure to inappropriate content
- Clear security boundaries for web access

This security model ensures that all web tool usage is subject to the configured security policies, with clear separation between different permission levels and security configurations.
