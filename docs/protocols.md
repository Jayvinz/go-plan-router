# The four protocols, side by side

**English** · [简体中文](protocols.zh-CN.md)

One page for the differences between `chat/completions`, `responses`, `messages`
and Google Gemini native `v1beta`, plus which behaviours are **measured** and
which are upstream limits. Every number below comes from the real upstream (not a
mock), measured on 2026-12-12 against `opencode.ai/inference/go`.

---

## 1. Endpoints and targets

| Downstream | Upstream | Protocol name (in `requests.protocol`) |
|---|---|---|
| `POST /v1/chat/completions` | `.../openai/v1/chat/completions` | `chat` |
| `POST /v1/responses` | `.../openai/v1/responses` | `responses` |
| `POST /v1/messages` | `.../anthropic/v1/messages` | `messages` |
| `POST /v1/messages/count_tokens` | `.../anthropic/v1/messages/count_tokens` | not recorded |
| `POST /v1beta/models/{model}:generateContent` | `.../google/v1beta/models/{model}:generateContent` | `google` |
| `POST /v1beta/models/{model}:streamGenerateContent?alt=sse` | same path (SSE) | `google` |
| `POST /v1beta/interactions` | `.../google/v1beta/interactions` | `google` |
| other `POST /v1beta/...` methods (`countTokens`, ...) | same path | not recorded |

Forwarding is **same-protocol only**; nothing is translated. `/google/v1beta/...` is
an alias mirroring the upstream shape. Targets are composed from
`UPSTREAM_BASE_URL` using the provider's template and can be overridden per
protocol with `UPSTREAM_CHAT_URL` / `UPSTREAM_RESPONSES_URL` /
`UPSTREAM_MESSAGES_URL` / `UPSTREAM_GOOGLE_URL` (the v1beta root) /
`UPSTREAM_MODELS_URL` (explicit URLs win; the older `UPSTREAM_URL` /
`OPENCODE_UPSTREAM*` names still work). The same host shares one connection pool,
and `UPSTREAM_PROXY` controls proxying for all of them. Google query parameters
are preserved (`alt=sse` is never dropped); only the client's auth `key` parameter
is stripped.

## 2. What happens to the request body

Except for the two items below, the body is forwarded byte for byte (the
tests in `internal/server/server_test.go` assert whole-body equality):

- `session` / `session_id` is consumed as a session override and stripped (a
  proxy extension)
- `stream_options.include_usage` is injected **only** into chat; the other two
  protocols reject it

When neither rewrite applies, the original request-body bytes are sent
**verbatim**; when a rewrite is needed, numbers are parsed as `json.Number` so
integers above 2^53 (e.g. `seed`) survive unchanged instead of going through
float64.

Responses come back untouched, including SSE `event:` names and framing.

Every POST entry point (the four generation protocols, `count_tokens`,
`/api/*`) also requires `Content-Type: application/json`, and if `Origin` is
present it must match the request's `Host` (otherwise `415` / `403`) — this
stops a random page from spending quota cross-site with a `text/plain` simple
request.

### 2.1 Request headers: only four pass through

The upstream headers are assembled by the proxy (`Authorization` uses the key from
the pool — for the Google protocol against `*.googleapis.com` it is sent as
`x-goog-api-key` instead; `Accept` depends on streaming, `Accept-Encoding:
identity` keeps compression from disturbing SSE framing). Beyond that, **only**
these four are forwarded from the client:

| Header | Why it must pass through |
|---|---|
| `anthropic-version` | Required by the Messages API. Without it, a strict upstream returns 400 — measured on `amr-link`, which made `/v1/messages` completely unusable |
| `anthropic-beta` | Feature flags. Dropping it raises no error, it just silently disables new features — harder to diagnose |
| `openai-beta` | Same, for Responses API beta features |
| `x-goog-api-client` | Google SDK client identifier, diagnostic only |

On the Google entry the access key is also accepted via the `x-goog-api-key`
header or the `?key=` query parameter (the defaults of `@ai-sdk/google` and curl);
they are compared locally and never forwarded. Upstream auth uses the key from the
server-side pool: the OpenCode gateway and generic relays get
`Authorization: Bearer`; when the upstream host is Google's own API
(`*.googleapis.com`) the key is sent as `x-goog-api-key` instead — Google treats
Bearer as an OAuth token and returns 401 for an API key.

If the client omits `anthropic-version`, `/v1/messages` and
`/v1/messages/count_tokens` fill in the protocol default `2023-06-01` (the value
is a fixed protocol constant, so this changes no semantics — it turns a
guaranteed 400 into a working request).

Everything else is deliberately not forwarded: `Authorization` / `x-api-key`
belong to the server, and `Content-Type` / `Content-Length` / `User-Agent` /
`Accept` are decided by the proxy.


## 3. Usage and cost fields

| Internal field | chat | responses | messages (Anthropic) | google (Gemini) |
|---|---|---|---|---|
| `prompt_tokens` | `prompt_tokens` | `input_tokens` | `input + cache_read + cache_creation` | `promptTokenCount` / `total_input_tokens` |
| `cached_tokens` | `prompt_tokens_details.cached_tokens` | `input_tokens_details.cached_tokens` | `cache_read_input_tokens` | `cachedContentTokenCount` / `total_cached_tokens` |
| `output_tokens` | `completion_tokens` | `output_tokens` | `output_tokens` | `candidatesTokenCount + thoughtsTokenCount` / `total_output_tokens + total_thought_tokens` |
| `reasoning_tokens` | `completion_tokens_details.reasoning_tokens` | `output_tokens_details.reasoning_tokens` | `output_tokens_details.thinking_tokens` | `thoughtsTokenCount` / `total_thought_tokens` |
| Cost | `cost` / `opencode.{list_cost,allowance,billing_source}` | same | same | `usageMetadata.cost` / `usageMetadata.opencode.*` (or under `usage` for interactions) |

**The Anthropic trap**: `input_tokens` is only the *uncached remainder*. One
measured cached request reports `input=13 / cache_read=5411`; treating
`input_tokens` as the prompt size yields a **41623%** hit rate, while the sum
gives 5424 / 5411 = 99.8%.

Streaming usage also lives in different places: chat in a data frame carrying
`usage`, responses in `response.completed` → `response.usage`, messages in
`message_delta.usage` (`message_start.message.usage` has tokens but no cost
block), Google generateContent in the last chunk's `usageMetadata`, interactions
in the `interaction.completed` event's `interaction.usage`.

## 4. Where the cache actually lives (the least intuitive part)

Same body, only the `session` override changed:

| Protocol | Second call, same sid | Different sid, identical content |
|---|---|---|
| `chat/completions` (prompt=3235) | `cached=3200` | **`cached=0`** |
| `responses` (input=3705) | `cached=3584` | **`cached=0`** |
| `messages` (with `cache_control`) | `cache_read=2503` | **`cache_read=2503`** |

- **chat / responses cache per session**: change the sid and identical content misses.
- **messages caches per `cache_control` breakpoint**: a new sid still hits.

Consequences:

- `x-opencode-session` is required for **admission and routing** (omit it and you
  get `400 MissingSessionID`, "cannot be routed efficiently") — it is not the
  cache key itself.
- Only chat / responses ever lose a turn's cache to a session change; messages
  never does.
- A changed tool-call id does fork the session (the history diverges at item 2),
  but the cost is just the new tail: after changing the id, the 2503 tokens
  before the breakpoint still hit (`cache_read=2503`).

## 5. How a session id is derived

`input[]` (responses), `content[]` (messages) and Gemini `contents[]` are projected into chat-shaped
messages, then run through one prefix fingerprint:

- `reasoning` (responses) and `thinking` / `redacted_thinking` (messages) are
  **skipped** — they carry per-turn ciphertext and would make every turn look new
- `tool_use` / `tool_result` map to `tool_calls` / tool messages, so a tool
  round-trip stays visible in the fingerprint
- image blocks are normalised to `image_url` (`data:` URL), otherwise two
  different screenshots hash the same
- dates and times inside the system prompt are normalised: "a few minutes apart"
  and "a day apart" both keep the same session (measured)

Retries, stop-and-resend and regeneration all keep the prefix, so the sid stays;
only a changed `tool_call id` inside the history forks it.

### 5.1 The default key is now the client's `X-Conversation-ID`

The fingerprint scheme has a structural flaw: **the fingerprint is the key**.
Upstream partitions its cache by sid, so "the fingerprint changed" means "this
is a different conversation" and the whole prompt is billed again. The two
changes that hit most often have nothing to do with the conversation itself:

- **Restarts.** The prefix table lives only in memory (`_records`, 1024 entries).
  After a restart the first request of every active conversation mints a new
  key. Measured: one deploy restart cost **$0.0446** across three sessions.
- **History edits.** Re-encoding an image, rewriting a `system-reminder`,
  reordering tool output — any of them changes an early fingerprint, the prefix
  collapses to the fork point, and the key changes with it. On 2026-12-12, 77%
  of the 27 cold starts were this.

WorkBuddy sends `X-Conversation-ID` on every model request and it is constant
within a conversation, so `--session-mode conv` is the default:

```
sid = "ses_" + sha256("conv:" + X-Conversation-ID)[:32]
```

A pure function — a restart no longer forgets, and editing the middle of a
history no longer moves the namespace (the untouched prefix still hits).
Prefix matching still runs; it just no longer decides the sid, and `match_len`
is still reported.

Three boundaries, all of them important:

- Clients that do not send the header (native opencode, curl, any plain SDK) fall
  back to `prefix` — and they too **recover their session across a restart**: the
  database keeps a `session_prefix` table with one rolling prefix digest per
  conversation (`H(k) = sha(H(k-1)|msg_k)`, about 60 bytes each). After a restart
  the proxy recomputes that digest from the request and recognises which session
  the prefix belongs to. Without it, the first request after a restart hashes the
  whole history into a fresh sid and re-reads the entire context at full price.
  A single message (the system prompt) is not evidence — every conversation from
  the same client starts with one.
- **`X-Parent-Conversation-ID` is deliberately not used as the key.** Subagent,
  team and compaction requests carry it, but their first message is their own
  system prompt, so the parent's cache cannot serve them (measured: a subagent's
  first turn of 24,822 tokens matches 512). Pointing them at the parent would
  only evict the parent's warm cache.
- Subagent, team and compaction still start cold — the content is new, and no
  key can fix that. It is a design cost, not a keying bug.

## 6. Upstream limits (not ours, but you will meet them)

| Limit | Symptom |
|---|---|
| No response storage | `store: true` and `previous_response_id` are rejected with 400; resend full history each turn |
| Thinking cannot be disabled | `reasoning_effort: "none"` → 400 `Thinking cannot be disabled` |
| Output floor | `max_output_tokens` < 16 → 400 `must be >= 16` |
| Region | `beam-contributor`, `jev-1.14`, `muse-ember-1.1-free`, `muse-spark-1.2/1.3` → 403 `RegionError` |
| Protocol | `gemini-decision-1`, `gpt-6-luna-decision` → 400 `ModelProtocolUnsupported`; `gemini-4-argon` only speaks Google native v1beta (`generateContent` / `interactions`) and returns 400 on chat / responses / messages |
| chat translation breaks tool results | Responses-implemented models (`subq-savant` family) fail the second chat turn with `input/N/output: must be string...`; use `/v1/responses` |

## 7. Reproducing this

```bash
go test -run "Protocol" ./internal/server  # path / passthrough / usage / ttft / projection
                                          # plus count_tokens and the cache sum
```

The cache tables need the real upstream: send the same body twice through the
proxy with a different `body.session` on the second call and compare
`cached_tokens` / `cache_read_input_tokens` in the response.
