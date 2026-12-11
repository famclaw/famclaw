# Design: Butler retrieval from the household LLM-wiki

Status: **design-only proposal**. No implementation, no retrieval-path code, no live inference, no service/model/routing changes are part of this document. Every decision that requires the captain is listed explicitly in §10.

Author context: Kandev task `29412292` (design-only), 2026-12-11. Grounded in the wiki pages listed in §12 and in source at main `53b764c` (post-v0.16.1).

## 1. Problem

The household wiki (canonical root at `~/Workspace/knowledge/llm-wiki/` on the maintainer host) is the mandated shared memory for authorized agent work (`wiki/agent-memory-contract.md`), but Butler has no retrieval path into it:

- `wiki/infrastructure-project-inventory.md`: "Butler automatic wiki retrieval is not implemented/proven."
- `wiki/butler-observed-empty-answers.md`: "Wiki instructions do not give Butler retrieval automatically." The wiki app at `127.0.0.1:3737` serves explicit coder-route queries; running applications do not gain retrieval merely because a model endpoint serves requests.

Observed consequence class: Butler answers household/operational questions from parametric memory or invents access/deployment facts (the Nov 18 OAuth incident, the Dec 8 failed-tool incident, the Dec 10 Trello false-zero incident). The #462/#463/#464 gates shipped in v0.16.1 make *unverified* claims disclose themselves, but they cannot make *verified* claims that require retrieval Butler does not have.

## 2. Constraint reality

- The wiki contains **private household/operational records**: 56 of 77 pages carry `tags: ["private", ...]` frontmatter; pages embed `.trials/` evidence paths, hostnames, service names, incident timelines, and token *names* (never credential values — the memory contract forbids storing them).
- Butler serves the **whole family including children** (roles `parent`/`child` resolved from `gateway_accounts`/identity store; e.g. Julia=parent, Teo=child on the Mac Butler config).
- A **curated public subset already exists**: `export.py` writes exactly the pages allowlisted in `index.json` to a read-only LAN site (currently 5 research pages). Private pages are excluded by construction there.
- Butler runs on the Mac (port 8085, LaunchDaemon-managed, v0.16.1 since 2026-12-10 23:34 UTC), so the canonical wiki directory is on the same host and reachable by filesystem.
- Repo rules that bind any future implementation: OPA is the gate (fail-closed, `internal/policy/evaluator.go`), per-user scoping is enforced server-side in handlers (precedent: `search_conversations`/convmem, `internal/usermemory`), no brittle string matching for logic decisions, table-driven tests, `CGO_ENABLED=0`, DI via constructors, errors wrapped with `%w`.

## 3. Goals / non-goals

**Goals**

1. Butler can retrieve grounded household knowledge (facts, decisions, statuses, procedures) from the canonical wiki when a family member asks, and can cite what it read.
2. Retrieval is authorized per user: role/age-scoped, fail-closed, and never exposing credentials, private operational records, or other users' data to children or unknown accounts.
3. Honest failure: when retrieval is unavailable, denied, or fails, Butler says so — tied to the v0.16.1 gate semantics (#462 capability manifest, #463 outbound provenance, #464 failed-tool disclosure) — and never fabricates retrieval results.
4. The wiki stays the source of truth; retrieval is read-only (writes remain the agents' wiki-contract job, out of scope here).

**Non-goals**

- Full semantic/RAG indexing ("No broad semantic archive indexing ... is implied" per the inventory page; a catalog-first keyword path is deliberately chosen instead).
- Wiki *writing* from Butler.
- Changing the wiki app, the export pipeline, or any service/routing.
- Public disclosure of private pages (the existing 5-page export remains the only public surface).

## 4. Architecture options

### Option A — Builtin `wiki_search` / `wiki_read` tools (recommended)

Two new builtin tools registered in `cmd/famclaw/main.go` alongside `familystate`/`usermemory`/`convmem` (main.go:857–885 pattern), gated by a new `wiki` config section (pattern: `WebSearchConfig` with `enabled` + `allowed_roles`, internal/config/config.go:207):

- `wiki_search(query)` — searches the **catalog first**: `index.json` (slug/title/summary/checked) plus page frontmatter (title, tags, `updated`). Returns bounded hits: slug, title, summary, checked date — metadata only, no page bodies.
- `wiki_read(slug)` — returns one page body, **only after** the per-user authorization check (§6) passes. Path containment is asserted against `wiki.dir` exactly like `internal/sandboxpath` containment for `file_*` tools.

Pros: single binary and DI as required; native OPA tool-policy integration (`EvaluateToolCall` already receives `{user, tool_name, args}` — internal/policy/types.go:38); native receipt-ledger integration so a successful read produces a real `tool_ok` that grounds the answer under #463; server-side per-user scoping matches the convmem/usermemory precedent; no new process.

Cons: puts household-wiki semantics in core. Mitigation: the tools are generic *readers over an authorized local markdown corpus* (dir + audience metadata), not calendar/Trello-style provider semantics; the audience decision lives in OPA + frontmatter, not in tool-name routing. Still a boundary judgment call for the captain (§10 D1).

### Option B — MCP skill server (`wiki-mcp`)

Same filesystem/catalog logic packaged as an on-demand MCP server (like trello/calendar), installed via skillbridge.

Pros: cleanest fit to "external integrations stay outside core"; independently versioned; core stays routing-neutral (opaque tool names).
Cons: a separate process for what is first-party local memory (familystate/usermemory precedent argues builtin); policy still needs a `tool_policy.rego` allow entry by name (the authorization layer is explicitly allowed to name tools — AGENTS.md keeps `AllowedForRole` mandatory); receipt/claim-ledger wiring works the same, so honesty semantics are unaffected; extra install/upgrade surface on every host.

### Option C — HTTP client to the loopback wiki app (`127.0.0.1:3737`)

Butler proxies queries to the running app.

Pros: reuses the app's existing bounded-query behavior; zero new indexing.
Cons: the app has **no per-user identity or auth** — Butler would have to forward or fake identity, so per-user scoping cannot be enforced at the retrieval boundary (it would have to be re-implemented in Butler anyway, at which point direct file access is simpler); Mac-only; couples Butler to a service lifecycle it does not manage. **Not recommended.**

### Option D — Catalog injection into the system prompt

Pre-inject `index.json` summaries (like the #462 capability manifest does for tools).

Pros: near-zero latency for "what do we know about X" hints.
Cons: summaries would enter every prompt including children's — private summaries leak; no body access, so most questions still fail. Useful at most as a *parent-only* augmentation later. **Not recommended as the primary path.**

**Tradeoff summary**

| | A: builtin | B: MCP skill | C: app HTTP | D: prompt injection |
|---|---|---|---|---|
| Per-user authz at boundary | native (OPA + handler) | native (OPA + handler) | ✗ (no identity in app) | ✗ (all roles see it) |
| Single binary / DI | ✓ | ✗ (extra process) | ✓ | ✓ |
| Core-boundary purity | judgment call | ✓ | ✓ | ✓ |
| Receipt/honesty integration | native | native | awkward | n/a |
| Ops surface | config flag | install/upgrade per host | service dependency | none |
| Recommendation | **yes (slice 1)** | fallback if captain prefers | no | no |

## 5. Retrieval path (Option A detail)

1. **Config gate**: `wiki.enabled` (default `false`) and `wiki.dir` (canonical directory). When disabled, the tools are not registered at all — so #462's capability manifest lists them under "Explicitly unavailable this session" (`internal/prompt/components.go:184`) and Butler cannot claim wiki access it does not have.
2. **OPA gate first**: every call passes `EvaluateToolCall` with `{user: {role, age_group, ...}, tool_name, args}` before any file is read (policy is the gate; LLM/tool side effects never precede allow). Fail-closed on evaluation error, as today.
3. **Catalog search** (`wiki_search`): loads `index.json` + frontmatter (mtime-keyed reload, bounded size; 77 pages today). Ranks by exact slug/title match, then summary — deliberately simple keyword matching, no embeddings. Never returns page bodies from this stage. **Ordering guarantee**: the audience filter runs *before* any page file is opened — for a child query, only catalog metadata of `audience: family` entries is ever scored, so private page bodies are never read into the process. Body-substring ranking exists *only* for parent queries (whose audience scope permits opening those files) and only after the same filter. A child never even learns a private page exists.
4. **Gated read** (`wiki_read`): re-runs the audience check per read (no trust in a prior search), asserts containment under `wiki.dir` (reject `..`, symlinks escaping the root — same discipline as `sandboxpath`), then returns the page with its frontmatter stripped of internal fields and a citation header (slug, title, `updated` date) so the model can cite and the answer stays attributable.
5. **Receipts**: successful read/search produce a normal `tool_ok` in the turn's `ClaimLedger` (`internal/receipt/receipt.go`), so a result-bearing Butler answer about wiki content carries real provenance under #463.

## 6. Privacy / authorization model

**Classification (structural, not regex-on-content).** A page's audience comes from frontmatter: new optional field `audience: family | parents` (default when absent: `parents`, i.e. private — fail-closed). The existing `tags: ["private"]` is honored as a hard private signal. The curated 5-page public export (`index.json` allowlist via `export.py`) is the reference model for a `family` subset; slice 1 may simply treat *all* pages as `parents` and defer subsets.

**Per-user scoping.**

| Caller | `wiki_search` | `wiki_read` |
|---|---|---|
| parent (verified identity) | all catalog entries | all pages except never-retrievable (§6.2) |
| child | only `audience: family` entries (slice 1: nothing, if captain picks deny-all) | only `audience: family` pages |
| unknown/unlinked account | never reaches tools — existing onboarding gate | — |
| role/age_group missing or invalid | treated as most restrictive, mirroring `effective_age_group` in `tool_policy.rego` | — |

**6.2 Never retrievable (hard deny for every role, enforced in the handler *in addition* to OPA — defense in depth, handler-side so it cannot be config-loosened):**

- **Structural guard (the guarantee)**: audience classification is the only hard boundary, and it is structural — frontmatter `audience` (default `parents`), `tags: ["private"]`, and the `index.json` allowlist. A page is retrievable by a child if and only if it is structurally marked `audience: family`; everything else is denied for children regardless of content.
- **Best-effort content scan (defense in depth, NOT a security boundary)**: as a supplementary layer, pages whose *content* matches credential shapes (`credstore`-style keys, token patterns) or references `.trials/` receipts / host inventories / service-account details are denied for every role. Per §6.3 this is deliberately pattern-based and can be evaded (e.g. a token stored as prose or base64); it makes retrieval *robust to a future wiki-contract violation* but its absence never certifies a page safe — the structural audience default is what carries the guarantee.
- Per-user memory stores (`usermemory` rows of *other* users) and cross-user family facts are not wiki pages and are untouched by this design; conversely, wiki content must not be copied into `familystate` (globally visible) without the provenance note in §6.3.
- Anything outside `wiki.dir` (path containment).

**6.3 Redaction strategy: page-level allow/deny, not inline scrubbing.** Inline regex redaction of "secrets" is brittle string matching — a known recurring defect class in this repo — and gives false assurance. Page-level decisions are structural, testable, and fail-closed. The existing output policy (`EvaluateOutput`, which already supports a `Redact` action) remains the second gate for anything the model *says*, unchanged. Related leak vector to respect: if Butler stores wiki content via `remember_user_memory`, that content becomes retrievable per that user only — acceptable; writing wiki content into `familystate` would widen visibility to the whole family and should require explicit user intent, never automatic caching.

## 7. OPA policy integration

Add to `internal/policy/policies/family/tool_policy.rego` (default-deny file, tested by `tool_policy_test.rego`):

- **Ownership split (explicit, to avoid a fail-open path)**: the Go handler owns subset membership — it is the only side with frontmatter/file access, so it computes the structural audience class (§6.2) and passes it to OPA as a *required* derived field: `input.args.wiki_audience ∈ {"family", "private"}`. The rego rule then decides role × audience: `allow` for `role == "parent"`; for `role == "child"`, `allow` only when `wiki_audience == "family"`, else `request_approval` or `block` per captain's choice (§10 D3; slice 1 recommendation: `block`). **Fail-closed contract**: if `wiki_audience` is absent or has any value outside the enum, the child branch matches no allow rule and the file's `default action := "block"` applies — a missing field can never produce allow. The handler enforces the same audience check independently (double gate: either side denying results in denial), so OPA is not a rubber stamp — it adds the role dimension and pins the missing-field-denies behavior in rego tests.
- OPA also carries the reason string ("This wiki page is restricted to parents"). This mirrors how `file_write` executable-content approval is decided in rego from `input.args` while containment stays in Go.
- Policy tests (rego, table-driven, in the existing 123-test suite style): parent allow; child block/approval per chosen mode; unknown-role deny; missing-age-group treated as `under_8` (most restrictive).

No new policy stages, no changes to input/output gate ordering — the tool gate is evaluated exactly once at the tool stage, per repo rules.

## 8. Honest failure semantics (tie to #462/#463/#464, live in v0.16.1)

| Failure | Behavior | Gate that enforces honesty |
|---|---|---|
| Wiki not configured / disabled / dir missing | Tool absent or returns a static, honest "wiki retrieval is not available on this installation" (pattern: `webSearchError` in `internal/agent/agent.go`, static message + logged diagnostic cause). Never an error-string leak, never a fabricated answer. | #462: absent tool appears in "Explicitly unavailable this session" so the manifest itself discloses the gap. |
| Policy deny (child → private page) | Tool returns the rego reason; agent surfaces it verbatim-ish; no content. | Existing tool-gate disclosure; #464-class test pins the transcript shape. |
| Read/search fails (permissions, IO) | Classified error → honest "I could not retrieve that"; logged, not swallowed. | #464 (`TestFailedToolUnverifiedGate_RealChat` shape): a failed tool + confident claim gets `UnverifiedResultNote` prepended. |
| Model asserts wiki facts with **no** `tool_ok` this turn | Butler's answer is prepended with `receipt.UnverifiedResultNote` ("...any result described below was not actually obtained and is unverified."). | #463 provenance gate — this is the direct fix for the "Butler invented deployment facts" class. |
| Tool attempted then failed, model retries the pipeline | No automatic second run after any recorded outcome (no-replay). | #440/AGENTS reconsideration semantics, unchanged. |

Known residual gap (documented, not fixable in core): confident *cross-turn* re-assertion without any tool attempt remains ungated by design (needs topic semantics, forbidden in core — same limitation noted for the Trello incident). Retrieval lowers the frequency of this class but does not eliminate it.

## 9. Acceptance tests (all table-driven, RED→GREEN protocol)

1. `tool_policy_test.rego`: parent allow; child allow only for `wiki_audience == "family"`; child deny/approval per D3; **missing or out-of-enum `wiki_audience` → block (fail-closed pin)**; unknown role deny; empty age_group → restrictive bucket. (Runs in existing `opa test` suite.)
2. Catalog filtering + ordering: child query returns only `audience: family` slugs; private slugs absent from results *and* from any "did you mean" hints; parent sees all. A file-open spy asserts a child query never opens a private page file (body ranking is skipped, not filtered after the fact).
3. `wiki_read` containment: `../`, absolute paths, symlink escapes rejected (mirror `sandboxpath` test table).
4. Never-retrievable guard: (a) structural — child read of a page without `audience: family` frontmatter is denied for every child-audible path (fixture pages in testdata); (b) best-effort content scan — page containing credential-shaped material or `.trials/` references is denied for every role, with a test documenting that evasion (token in prose) is *not* caught and that the structural default, not the scan, carries the guarantee.
5. Handler authz RED/GREEN: child read of a private page fails when enforcement is on and *succeeds* when the check is stubbed out — pinning that the check is what blocks.
6. Real-Chat integration (`internal/agent`, rename-invariant): (a) parent asks a wiki-backed question → answer contains citation + `tool_ok` receipt; (b) child asks about a private page → policy message, zero content tokens; (c) wiki disabled → tool absent from manifest and answer states unavailability; (d) failed read + confident claim → `UnverifiedResultNote` present.
7. Config default-off: without `wiki.enabled`, no wiki tool in `builtinTools`, nothing in prompts (snapshot test).
8. MCP-rename invariance (only if Option B chosen): no core behavior keyed on the tool's display name.

## 10. Captain decision points

- **D1. Placement**: builtin tools (Option A) vs MCP skill server (Option B). Recommendation: A (first-party local memory, familystate/usermemory precedent); B if you want core untouched.
- **D2. Child access in slice 1**: deny-all (recommended — smallest surface), curated `family` subset from day one, or reuse the existing 5-page public export allowlist as the family subset.
- **D3. Child private-page mode**: hard `block` (recommended for slice 1) vs `request_approval` one-click flow.
- **D4. Source of truth**: canonical directory (`index.json` + `wiki/*.md`, recommended) vs the read-only exported site. Canonical keeps retrieval current; exported site adds a staleness layer.
- **D5. Persistence**: may wiki content be written into `remember_user_memory` on request (per-user, provenance-labeled)? Automatic writes into `familystate` should stay forbidden.
- **D6. Config surface**: confirm `wiki.enabled` / `wiki.dir` / (later) `wiki.family_pages` naming before implementation.
- **D7. Deployment**: when a build with this lands is deployed to Butler, and whether live-inference verification (a real chat query) gets a GO — per wiki practice, live inference needs explicit captain authorization.

## 11. Effort estimates

| Slice | Content | Estimate |
|---|---|---|
| 1 | Option A, parents-only: config gate, catalog search, gated read, rego rules, tests §9.1–5,7 | 2–3 dev-days |
| 2 | Family subset for children (frontmatter `audience`, catalog filtering), real-Chat tests §9.6, docs/README | 2–3 dev-days |
| 2' | (Alternative to slice 2) Option B MCP packaging | +1–2 dev-days over slice 1 |
| 3 | Optional: parent-only catalog prompt hints (Option D, gated), approval flow for child private queries | 2+ dev-days, deferred |

Deployment and live verification are captain-gated and estimated separately (rollout precedent: v0.16.1 update receipt).

## 12. Pages read + findings (memory-contract report)

Pages read (canonical wiki, `~/Workspace/knowledge/llm-wiki/` on the maintainer host):

- `wiki/agent-memory-contract.md` — retrieval mandate; explicitly states Butler gains no retrieval from the model endpoint; application-side integration is a separate unimplemented item.
- `wiki/llm-wiki-pattern.md` — pattern provenance (Karpathy gist); no deployment reliability claims.
- `wiki/butler-observed-empty-answers.md` — full incident history (Nov 18 OAuth fabrication, Dec 8 failed-tool, Dec 10 Trello false-zeros), #462/#463/#464 semantics, v0.16.1 live on Butler since 2026-12-10 23:34 UTC, "wiki instructions do not give Butler retrieval automatically."
- `wiki/mcp-integration-boundaries.md` — provider-neutral recovery, no-replay after recorded outcomes, PR-Agent review discipline; relevant to Option B and to keeping routing semantics out of core.
- `infrastructure-project-inventory.md`, `all-project-status.md` (Butler/wiki lines) — "Butler automatic wiki retrieval is not implemented/proven"; wiki app on the host loopback (`127.0.0.1:3737`); public export on a separate LAN port (5 pages).
- `HOW-TO-USE.md` / `INDEX.md` (wiki repo root) — export allowlist mechanics, app topology, no-credentials rule.

Source grounding: `cmd/famclaw/main.go` (builtin tool registration, web_search config pattern), `internal/policy/evaluator.go` + `policies/family/tool_policy.rego` (tool gate, default-deny, effective_age_group), `internal/policy/types.go` (ToolCallInput), `internal/receipt/receipt.go` (#463 note/ledger), `internal/prompt/components.go` (#462 unavailable-manifest wording), `internal/usermemory/tools.go` + convmem (per-user scoping precedent), `internal/sandboxpath` (containment precedent), `docs/ANSWER_RELIABILITY.md` (product requirement this design serves).

Durable findings: none new beyond this document — the design itself is the deliverable; no runtime, wiki, service, or config changes were made. Next owner/action: captain reviews §10 decision points; on decisions, slice 1 can be dispatched as an implementation task.
