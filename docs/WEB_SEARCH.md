# Web search (`web_search`) — operator reference

Configuration summary, provider trade-offs, host gate, and failure behavior for the
`web_search` builtin tool. For the quick-start config see the README "Web search"
section; for the security model see [SECURITY_MODEL.md](SECURITY_MODEL.md).

## Providers

**Option A — SearXNG (default, private, $0).** A self-hosted JSON relay; keep it as the
default. One honest caveat: SearXNG fans out to upstream engines, and engines that
bot-block relay traffic (429/CAPTCHA) shrink its pool — a live audit of a typical home
instance in October 2026 found 5 of 7 engines blocked (brave 429, DuckDuckGo CAPTCHA,
Mojeek/Mwmbl/Qwant access-denied), with only Bing, Wikipedia, and Wiby surviving. A
correctly configured SearXNG is therefore a **best-effort private floor** (100% on-LAN,
zero vendors), not a reliability guarantee — results can be sparse depending on your
instance.

**Option B — Tavily (hosted, `provider: tavily`).** A hosted search API — one signup, no
card, 1,000 free credits/month, and the same key later covers hosted extraction. No
`endpoint` and no allowlist entry: the request goes to a fixed vendor endpoint constant
(`api.tavily.com/search`), which is deliberately *not* an `url_allowlist` host — that gate
covers user-supplied `web_fetch` targets, and adding the vendor host there would conflate
the two. **Data-flow disclosure:** enabling a hosted provider sends the user's query text
to that provider's API. The key comes from the `FAMCLAW_WEB_SEARCH_API_KEY` environment
variable (preferred) or `tools.web_search.tavily_api_key` in YAML (env wins; a YAML-set
key is logged as a warning, not an error).

**Options C/D — Exa / Brave (planned).** The same provider interface is designed for
these second hosted indexes with the identical config shape (`provider` + API key); the
adapters have not landed yet. An unimplemented (or unknown) `provider` value is a config
error listing what is supported, so a typo never silently falls back to a different
backend.

**Hosted extraction (e.g. Firecrawl)** is a later *extraction* strengthening, not a
`web_search` provider: it would send fetched page content to a hosted API only when the
local fetch and the browser fallback both fail. It is not part of the search config today.

## Host gate

`web_search` is not independent — the default SearXNG provider requires
`tools.web_fetch.enabled=true` and reuses web_fetch's mode-aware host gate. In allowlist
mode the search endpoint host (e.g. `localhost`) must be allowlisted. When
`url_allowlist` is empty (the resolved denylist default), the endpoint host is not
blanket-denied — it goes through the full gate: the bundled baseline and parent deny
entries apply, and a public-IP-literal endpoint (e.g. a VPS-hosted SearXNG) is routed to
a one-time parent approval (`ask_parent`) before the first search succeeds. A hosted
provider (`tavily`) has no operator-supplied endpoint, so neither
`tools.web_fetch.enabled` nor a `url_allowlist` entry applies — the host gate covers
user-supplied `web_fetch` targets, not the vendor's own API.

## Dependency

A running SearXNG instance (or any OpenSearch-compatible JSON search endpoint) for the
default provider — install SearXNG via Docker or run it locally and point `endpoint` at
its `search` JSON URL. For `provider: tavily`, no endpoint at all — just the
`FAMCLAW_WEB_SEARCH_API_KEY` env var.

## Failure behavior — class-specific, honest, and visible

`web_search` never returns an empty result set when the backend is down, and it never
invents results: the LLM is instructed to relay the failure honestly ("I could not search
right now"). The details:

- **Bounded retry.** Transient failures (HTTP 429, 5xx, timeout) are retried — up to 3
  attempts total — honoring the provider's `Retry-After` when present and bounded by the
  request timeout. Non-transient classes (401/403, malformed payload, connection refused)
  are not retried.
- **Class-specific markers.** Each failure class maps to a short neutral marker the LLM
  can relay in the user's language: "rate limited", "search backend error" (5xx), "search
  timed out", "search backend unreachable" (connection), "search backend auth or config
  error" (401/403), "invalid search backend response" (malformed), with a generic
  "unavailable" fallback. Config problems surface distinctly too: an unknown/unsupported
  `provider` value or a hosted provider without a key is a "provider not configured"
  error, and a non-allowlisted endpoint host is a "host not permitted" error. No internal
  endpoint detail is ever echoed into chat (the logs carry the sanitized endpoint; a
  Tavily key is never logged).
- **Zero hits are normal.** A 200 with no hits is a legitimate "no results" outcome,
  distinct from an unavailable backend.
- **Bounded reconsideration is provider-neutral.** When a model answer claims it could not
  check or access something and *no tool was attempted that turn*, FamClaw runs one
  re-prompt that points at the tools actually offered this turn — it no longer forces a
  public web search for an arbitrary request; the model may still choose `web_search` when
  it is offered. After any recorded execution outcome (success, error, uncertain
  mutation, skipped, pending, or denied) the outcome is preserved and no automatic second
  pipeline run occurs; external MCP tools are treated opaquely, with no name allowlists
  or domain semantics in core. Read-only hints and tool results never certify truth or
  authority.

## Startup probe

At boot, FamClaw issues an actual `format=json` search request (a recognizable marker
query, greppable in your SearXNG logs) and verifies the response is a usable JSON payload
with a `results` field — not merely any HTTP status. Failures log a `WARNING` with an
actionable, class-specific message: a 200 that is not JSON means the endpoint answers but
JSON is disabled ("is `format=json` enabled on SearXNG?"), 401/403 is auth/config, 429
means upstream engine bot-blocking (see the SearXNG caveat above), 5xx is a provider
server error, and a timeout says "slow, not necessarily down" — distinct from a connection
failure. The probe is best-effort and never blocks startup; a hosted provider has no local
endpoint to probe, so it is skipped with a note.