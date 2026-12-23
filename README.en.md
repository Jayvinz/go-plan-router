# go-plan-router

[简体中文](README.md) · **English**

> **Why this project exists**: to bring OpenCode Go, CommandCode Gota, OpenDesign Go
> and similar plans together behind one local gateway — pooling keys, network egress
> and protocols so separate plan quotas add up to **plenty of low-cost DeepSeek tokens**.

A local LLM router: OpenAI chat, OpenAI Responses, Anthropic Messages and Google
Gemini native v1beta are routed **verbatim** to their own native upstream
endpoints — no protocol translation, no body rewriting, only the headers a client
form has no field for. Ships a local dashboard for tokens, latency and prompt-cache
hit rate with miss attribution.

Works against any OpenAI / Anthropic compatible upstream. **OpenCode/Command
get dedicated support for custom session headers** — see below.

**Single Go binary · zero runtime dependencies · one directory per instance**

```
your client ──▶ /v1/chat/completions ─┐
            ──▶ /v1/responses        ─┼──▶ upstream (OpenCode Go or any compatible gateway)
            ──▶ /v1/messages         ─┤
            ──▶ /v1beta/...          ─┘
                        │
                        ├─ dashboard  http://127.0.0.1:45104/
                        └─ metrics    metrics.db (SQLite, survives restarts)
```

---

## What it is good at

| | What it does | Why it deserves its own line |
|---|---|---|
| **Four protocols, forwarded verbatim** | chat / responses / messages / Google v1beta each hit their own native endpoint; bodies go through byte for byte | no translator means no field gets lost in translation; whatever the upstream supports is what the client gets. Gemini models that only speak the native API (such as `gemini-4-argon`) work too |
| **Dedicated OpenCode support (custom session header)** | auto-detects opencode.ai and adds `x-opencode-session`, with four session-key derivation modes | client forms have no field for that header; without it you cannot connect, and without a stable key the prompt cache hit rate drops to zero and cost goes up 5–25× |
| **Dedicated Command Code support (custom session header)** | auto-detects `commandcode.ai` (including subdomains) and adds `CommandCode-Session-Id` (same derived sid as `x-opencode-session`) | starting 2026-12-23 23:59 UTC requests without it fail with `400 session_id_required` (not charged, but unusable) |
| **Switchable client identity** | 14 built-in presets (Claude Code / Codex / Cursor / Trae / Qoder / Antigravity …), one flag to switch | upstreams gate on the client fingerprint; changing it needs no code change, and a version bump is a single flag |
| **Built for weak networks** | separate connect / first-byte / inter-chunk idle timeouts, per-host circuit breaker, in-stream watchdog, key-pool retry | one 600 s ceiling cannot tell "upstream is dead" from "the link hiccuped"; three stages name the one that stalled |
| **Connection reuse** | keep-alive pool plus a TLS session-ticket cache | on a bad link the handshake is often the expensive part (measured 0.5–5.9 s handshake vs 0.6 s TTFB on the same gateway); reuse skips the whole round trip |
| **Upstream proxy** | HTTP CONNECT and SOCKS5 (with auth), opt-in | when direct connections jitter, route through a local proxy and swap an unstable cross-border path for a stable local egress |
| **Local dashboard** | tokens, latency, cache hit rate, miss attribution, persisted in SQLite | when hit rate falls from 90% to 40%, it says whether that was a first turn, a fork, a rewind or idle expiry |

---

## Why this exists

This started from a dead end: pointing WorkBuddy at OpenCode Go through its
"custom provider" form.

That form has three fields — base URL, API key, model name — and nowhere to add a
request header. OpenCode Go requires `x-opencode-session`, so it simply cannot be
reached. The body was never the problem: both sides speak HTTP + JSON, and the
body can be forwarded byte for byte (each protocol has a native endpoint on the
upstream side, so nothing needs translating). What is missing lives strictly in
the headers.

That header does two different jobs:

| | Decides | Without it |
|---|---|---|
| **Admission** | whether the upstream serves the request at all | nothing works |
| **Billing** | whether consecutive turns share one cached prefix | 0% hit rate ≈ **5–25×** the necessary spend |

> The 5–25× figure holds for chat / responses only — their upstream cache is
> keyed by session. `messages` is keyed by the bytes at `cache_control`
> breakpoints, so changing the session does not lose the cache. See
> [the protocol comparison](docs/protocols.en.md).

So something has to sit in between: accept the request, add the header, send it
upstream, stream the answer back. The dashboard and the cache diagnostics grow on
top of that — once requests pass through your own process, recording them is free.

Two more motivations shaped the project beyond that first dead end:

- **Making OpenDesign Go usable on mainland China networks.** Its API is
  unreliable there: handshakes take a long time and first-token and token
  throughput suffer badly. Sending upstream requests through a local proxy
  (HTTP CONNECT / SOCKS5) makes the handshake and streaming noticeably steadier
  and restores normal speed. [Upstream network proxy](#upstream-network-proxy)
  is therefore not a bonus but a prerequisite for usable performance on a weak
  cross-border link.
- **Stacking entry-level plans into a high quota.** The cheapest plans from
  OpenDesign Go, OpenCode Go, CommandCode Gota and similar services are modest on
  their own; buying several and combining them is the most cost-effective route
  to a large DeepSeek quota. The project therefore supports multi-key rotation
  (`serial`) and weighted balancing (`balance`) natively, pinning a session to
  one key to preserve upstream prefix caching (see
  [Multiple upstream keys](#multiple-upstream-keys)).

---

## Quick start

### 1. Build

Requires **Go 1.26+** (as declared in `go.mod`; older toolchains download it
automatically since `GOTOOLCHAIN=auto` is the default). No cgo — SQLite is a
pure-Go implementation — so cross-compiling is one flag:

```bash
git clone https://github.com/Jayvinz/go-plan-router.git
cd go-plan-router

go build -o simple-llm-router ./cmd/simple-llm-router
# or
go install ./cmd/simple-llm-router
```

Prebuilt single files (Windows / Linux / macOS, amd64 and arm64) are on the
[releases page](https://github.com/Jayvinz/go-plan-router/releases).

### 2. Get an API key

Create one in OpenCode; it looks like `oc_sk_...`.

The upstream key stays on the **server** side; clients never carry it. One key is
enough to start; multiple keys are covered in the
[reference](docs/reference.en.md).

### 3. Configure

Create an instance directory wherever you want the data to live:

```bash
mkdir -p ~/svc/opencode-proxy && cd ~/svc/opencode-proxy
cp /path/to/repo/.env.example .env
# edit .env and fill in OPENCODE_API_KEY
```

The program reads `.env` from the **instance directory** itself — not through a
launcher script — so autostart, double-click and container runs all behave the
same way.

### 4. Run

```bash
./simple-llm-router            # the current directory is the instance
```

```
[proxy] 已配置 1 个上游 key
[proxy] 监听     http://127.0.0.1:45104   (v1.4.0 / sqlite)
[proxy] 实例     opencode-proxy · /home/me/svc/opencode-proxy
[proxy] 数据库   /home/me/svc/opencode-proxy/metrics.db
[proxy] 提供商   opencode  会话头=x-opencode-session
[proxy] 上游     https://opencode.ai/inference/go/openai/v1/chat/completions
[proxy] 上游key  n=1 mode=serial available=1
```

(The banner is Chinese; the fields are: listen address, instance name + dir,
database, session mode, provider, upstream URL, key pool.)

### 5. Point a client at it

```bash
curl http://127.0.0.1:45104/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer unused" \
  -d '{"model":"deepseek-v4.1-flash",
       "messages":[{"role":"user","content":"hi"}],
       "stream":true}'
```

`Authorization` carries the **access token**, and only when access control is
enabled — replace `unused` with the token in that case. The upstream key never
travels through the client.

### 6. Optional: start at boot

```bash
./simple-llm-router autostart install     # registers current dir + port
./simple-llm-router autostart status
./simple-llm-router autostart uninstall
```

No admin rights: a systemd user unit on Linux, a launchd agent on macOS, a `.vbs`
in the Startup folder on Windows. Port, directory and log path are baked into the
service definition, so "I ran it on port A but the service starts on port B"
cannot happen.

---

## Multiple instances

**One directory = one instance.** The same binary can run many times from
different directories, each with its own `.env`, its own `metrics.db` and its own
port.

```bash
# production account
cd ~/svc/opencode-proxy      && ./simple-llm-router --name prod
# second account / staging
cd ~/svc/opencode-proxy-test && ./simple-llm-router --name test --port 45204
```

| Concern | How it is handled |
|---|---|
| Mixed-up data | metrics default to `<dir>/metrics.db`, `.env` to `<dir>/.env` |
| Port collisions | `--port` / `PORT` / `.env`, with an owner report on failure |
| Busy port, no config edit | `--auto-port` walks upward and records the real port in `.instance.json` |
| Telling dashboards apart | an `instance <name>:<port>` chip in the header; identity in `/health` and `/api/summary` |
| Accidental second instance in one dir | start-up reads `.instance.json` and refuses (exit 1) |

```bash
./simple-llm-router --dir ~/svc/opencode-proxy-test --port 45204
```

> The directory defaults to the **current working directory**, not the binary's
> location — otherwise putting one binary on `PATH` would make every instance
> fight over one metrics database. Two instances in the same directory are
> refused for the same reason: SQLite would happily accept both, and you would
> never again be able to tell whose request was whose. `--force` overrides.

---

## What the proxy does and does not do

Four protocols, each forwarded within itself:

| Downstream | Upstream |
|---|---|
| `POST /v1/chat/completions` | `.../openai/v1/chat/completions` |
| `POST /v1/responses` | `.../openai/v1/responses` |
| `POST /v1/messages` (+ `count_tokens`) | `.../anthropic/v1/messages` |
| `POST /v1beta/...` (or `/google/v1beta/...`) | `.../google/v1beta/...` |

Request bodies go out verbatim and responses come back verbatim: no rewriting
`messages` into `input[]`, no translating Anthropic content blocks, and no
falling back from one protocol to another. A self-written conversion layer would
become a new bug source, and once stacked on top of the upstream's own translation
you can no longer tell which layer broke it. One less layer, one less thing to
debug.

### Google Gemini native v1beta

Gemini models such as `gemini-4-argon` are served by the upstream only through the
Google native protocol; calling them via chat / responses / messages returns
`400 ModelProtocolUnsupported`. `POST /v1beta/...` forwards verbatim to
`.../google/v1beta/...`:

| Downstream | Upstream |
|---|---|
| `POST /v1beta/models/{model}:generateContent` | `.../google/v1beta/models/{model}:generateContent` |
| `POST /v1beta/models/{model}:streamGenerateContent?alt=sse` | same path, SSE forwarded verbatim |
| `POST /v1beta/interactions` (`stream: true` uses SSE) | `.../google/v1beta/interactions` |
| other `POST /v1beta/...` methods (`countTokens`, `embedContent`, ...) | same path, transparent, not recorded |

`/google/v1beta/...` is an alias mirroring the upstream shape. Query parameters are
preserved (`alt=sse` is never dropped); only the client's auth `key` query
parameter is stripped before forwarding.

For native Gemini SDKs (`@ai-sdk/google`), set `baseURL` to the proxy's `/v1beta`
and `apiKey` to the proxy access key. The SDK sends the key as `x-goog-api-key`;
the Google entry accepts `x-goog-api-key`, `Authorization: Bearer` and `?key=`,
all compared locally, and always uses the server-side key pool upstream.

Upstream auth defaults to `Authorization: Bearer <pool key>`; when the upstream
host is Google's own API (`*.googleapis.com`, e.g.
`UPSTREAM_BASE_URL=https://generativelanguage.googleapis.com/v1beta`), the key is
sent as `x-goog-api-key` instead — Google treats Bearer as an OAuth token and
returns 401 for an API key.

```ts
import { createGoogleGenerativeAI } from '@ai-sdk/google'
const google = createGoogleGenerativeAI({
  baseURL: 'http://127.0.0.1:45104/v1beta',
  apiKey: process.env.PROXY_ACCESS_KEY, // proxy access key, not the upstream key
})
```

Accounting follows Gemini's `usageMetadata`: `promptTokenCount` is input
(`cachedContentTokenCount` is the cache hit), output is `candidatesTokenCount +
thoughtsTokenCount`, and `thoughtsTokenCount` is also recorded as
`reasoning_tokens`; cost comes from `usageMetadata.cost` and
`usageMetadata.opencode.*`. The Interactions API maps `usage.total_input_tokens /
total_output_tokens / total_thought_tokens / total_cached_tokens` to the same
fields.

### API

| Endpoint | Purpose |
|---|---|
| `GET /` | dashboard |
| `GET /health` | liveness probe, no upstream call; includes instance identity |
| `GET /api/summary?hours=24` | totals |
| `GET /api/requests?limit=50&offset=0&hours=24&model=&status=&key=` | per-request rows (paged; total in `X-Total-Count`). `status` accepts only `ok` / `err`; empty means no filter; anything else returns 400 |
| `GET /api/keys?hours=24` | upstream key state and usage |
| `GET /api/breakdown?hours=24` | per-model aggregate |
| `GET /api/callers?hours=24` | per-caller accounting |
| `GET /api/export.csv?hours=24&key=` | CSV export |
| `POST /v1/chat/completions` · `/v1/responses` · `/v1/messages` · `/v1beta/...` | the proxy entries (four protocols) |
| `POST /v1/messages/count_tokens` | forwarded transparently, never recorded |
| `POST /v1beta/models/{model}:generateContent` · `:streamGenerateContent` · `/v1beta/interactions` | Google Gemini native v1beta (`/google/v1beta/...` alias) |
| `GET /v1/models` | upstream catalogue with local fallback when upstream is down |

### Dashboard

Open <http://127.0.0.1:45104/>. Per-model tokens and cost with selectable time
windows, today/month cards with period-over-period deltas, per-request rows
(TTFT, total, decode t/s, end-to-end t/s, cache hit rate, status, key), an
upstream-key table with cooldowns and manual enable/disable, CSV export.
Light and dark themes follow the OS by default, with a one-click toggle in the
header that remembers your choice (`?theme=light|dark` pins it for screenshots).

Two throughput figures are shown side by side and never mixed:

| Column | Formula | Meaning |
|---|---|---|
| **decode t/s** | output ÷ generation time | model's token emission rate, excluding first-token wait |
| **end-to-end t/s** | output ÷ total time | what you actually waited for |

Generation time spans the first content-bearing SSE line to the last one — it excludes
first-token wait, the trailing `finish_reason`/`[DONE]`, and time spent blocked writing
to a slow client. When upstream buffers the whole answer and delivers it in one burst
(common for short replies), there is no emission window to measure: the decode column
shows `—` with a hover hint, while end-to-end is still reported.

---

## Configuration highlights

### Port and bind address

Flags > environment > `.env` > defaults:

```bash
./simple-llm-router --port 45104 --host 127.0.0.1
PORT=45104 HOST=127.0.0.1 ./simple-llm-router
```

Default port **45104** is deliberately obscure — `8000` / `8080` / `3000` are
taken by something on most machines. If it is busy the process exits with code 1
and reports who holds the port, or you can pass `--auto-port`.

### Access control

Every request spends **your** quota, so anyone who can reach the port is spending
your money. Before binding beyond `127.0.0.1`:

```bash
./simple-llm-router --access-key my-secret-token
```

Clients must then send `Authorization: Bearer my-secret-token`. Both `/v1/*`
and `/api/*` are protected (`/health` only returns `{"ok":true}` to anonymous
probes). Off by default; `--public` forces it off.

**For public deployments use a separate dashboard key**: `PROXY_ADMIN_KEYS` (or
`--admin-key`) guards `/api/*`, while the downstream key only reaches `/v1/*`;
if unset the dashboard falls back to the downstream key, so API consumers could
read the dashboard and toggle upstream keys. Request bodies default to a 64MB
limit (`PROXY_MAX_REQUEST_MB`, else 413). It is a shared-token whitelist, not an
authentication system — for real exposure put a proper reverse proxy in front.

### Multiple upstream keys

```bash
OPENCODE_API_KEYS=main=oc_sk_aaaa, backup=oc_sk_bbbb, spare=oc_sk_cccc
OPENCODE_KEY_MODE=serial          # or balance
```

`serial` exhausts one key before moving to the next; `balance` pins each session
to one key, because switching keys mid-conversation throws away the upstream
prefix cache. Eviction is decided by the upstream (`402` / `429` / `401`) with
doubling cooldowns that survive restarts.

Keys with different remaining balance can be given relative weights so they
share traffic proportionally instead of 50/50 (`|` suffix, percentages are fine
too, omitted = 1):

```bash
OPENCODE_API_KEYS=main=oc_sk_aaaa|40, backup=oc_sk_bbbb|100
OPENCODE_KEY_MODE=balance
```

40 vs 100 means `main` takes about 28.6% of sessions. Weighted rendezvous only
moves the sessions that have to move, and equal weights reproduce the previous
behaviour exactly. The key table shows weight plus expected share, with the
actual share on hover.

`key|0` disables that key (shown as disabled and skipped when picking; enabling
it from the panel gives it weight 1). Watch out when mixing styles: an entry
without a weight counts as 1, so an unweighted key next to 40/100 would take
only about 0.7% of traffic. Invalid weights (non-numeric, negative, above 1000)
are reported at startup and fall back to equal weight rather than being
silently swallowed.

**Keep it on one line**: `.env` is parsed line by line, so a wrapped value becomes
a different variable and those keys are silently dropped.

### Other upstream providers

```bash
UPSTREAM_BASE_URL=https://api.example.com/v1
UPSTREAM_API_KEY=sk-xxx
UPSTREAM_PROVIDER=auto          # auto / opencode / commandcode / generic
```

To use the Command Code Provider API, point the base at it (up to `/provider/v1`):

```bash
UPSTREAM_BASE_URL=https://api.commandcode.ai/provider/v1
UPSTREAM_API_KEY=<CMD_API_KEY>
UPSTREAM_PROVIDER=auto          # detected as commandcode
```

Endpoint templates (`/v1` belongs in the base):

| Endpoint | `provider=generic` | `provider=opencode` |
|---|---|---|
| chat | `<base>/chat/completions` | `<base>/openai/v1/chat/completions` |
| responses | `<base>/responses` | `<base>/openai/v1/responses` |
| messages | `<base>/messages` | `<base>/anthropic/v1/messages` |
| google | `<base>` (write base up to `/v1beta`; `/v1` becomes `/v1beta`) | `<base>/google/v1beta` |
| models | `<base>/models` | `<base>/v1/models` |

`auto` infers the provider from the host (`opencode.ai`) or path
(`/inference/go`). Explicit `*_URL` variables (including `UPSTREAM_GOOGLE_URL`,
the v1beta root such as `.../google/v1beta`) override the derived endpoints one by
one. Old `OPENCODE_*` names still work; generic names win when both are set.

`auto` also detects Command Code by host only: `commandcode.ai` (or a subdomain)
selects `commandcode`, which composes the same paths as `generic` (the base
already includes `/v1`). Custom relays must set `UPSTREAM_PROVIDER=commandcode`.

The session header name depends on the provider: `x-opencode-session` for
OpenCode and `CommandCode-Session-Id` for the Command Code Provider API
(`/v1/chat/completions`, `/v1/responses`, `/v1/messages`). Starting 2026-12-23
23:59 UTC, GOAT / Pro / Max requests without it fail with
`400 session_id_required` (not charged). Both use the same locally derived,
per-conversation stable sid. Generic upstreams by default get no session header
— strict upstreams reject unknown headers with a 400. Override with
`UPSTREAM_PROVIDER=opencode|commandcode|generic`, `UPSTREAM_SEND_SESSION_HEADER=1|0`,
or `--session-header` / `--no-session-header` (applies to the active provider's
session header).

### Upstream network proxy

```bash
UPSTREAM_PROXY=http://127.0.0.1:7890        # or socks5://127.0.0.1:7890
UPSTREAM_PROXY_ENABLED=0                    # temporarily disable, keep the URL
```

Upstream-only: it does not affect the local listener or the health check. Both
`http://` (CONNECT) and `socks5://` (remote DNS) are supported, with credentials
as `http://user:pass@host:port`. System `HTTP_PROXY` / `HTTPS_PROXY` are
deliberately **not** picked up.

### Weak networks

Timeouts are split by stage instead of one 600-second ceiling:

| Stage | Variable | Default |
|---|---|---|
| connect | `UPSTREAM_TIMEOUT_CONNECT` | 15s |
| first byte | `UPSTREAM_TIMEOUT_TTFT` | 65s |
| between chunks | `UPSTREAM_TIMEOUT_IDLE` | 35s |

Timeouts are recorded as `504` with the stage named (`connect` / `ttft` / `idle` /
`body`). A breaker trips after 5 consecutive network errors / `502`-`504` and
fast-fails with `Retry-After`; `401/402/403/429` are key problems and go to the
key pool instead — one throttled account does not mean the upstream is down.
Client-side aborts (recorded as `499`) are not counted either and do not trip
the breaker.

Connect-stage failures — the request never left this host: cannot reach the
local proxy, the proxy CONNECT handshake failed, or the TLS handshake to the
target was dropped — are retried on a fresh connection (default 2 retries).
That is safe because the upstream never saw a single byte, so nothing can be
generated or billed twice. Timeouts, downstream cancellations, and anything
failing after a connection was obtained are never retried.
`UPSTREAM_CONN_RETRIES` (`0` disables) or `--conn-retries`.
`/api/summary`'s `pool` object and `/health` expose reuse rate, failure rate,
per-stage timeout counts and breaker state.

**HTTP/2 multiplexing (opt-in, off by default).** The default is the HTTP/1.1
connection pool only. Setting `UPSTREAM_HTTP2=1` or `--http2` negotiates `h2`
via ALPN so concurrent requests to the same upstream share one TLS connection
(Transport opens an extra connection by itself when in-flight streams exceed
the upstream's `MAX_CONCURRENT_STREAMS` limit).
It works across Clash's `HTTP CONNECT` proxy layer as well — the proxy only
relays TCP bytes while TLS and ALPN are negotiated end-to-end; HTTP/3 (QUIC)
runs over UDP and is unusable. On weak links beware head-of-line blocking:
streams on one TCP connection stall together on a single packet loss, which is
why it stays off by default — enable it on one host and measure first. Once
enabled, `UPSTREAM_HTTP2_PING_SECONDS` (e.g. 40; a protocol PING frame, no
quota cost) plus a longer `UPSTREAM_POOL_IDLE_SECONDS` (e.g. 300-600) keeps
the connection across thinking pauses, and `UPSTREAM_HTTP2_WRITE_TIMEOUT_SECONDS`
(e.g. 30) bounds writes on half-dead tunnels; defaults are off / 15s. Once
enabled, **requests whose body reaches 3.5MB (image-bearing requests included,
judged by total body size) are routed to a separate HTTP/1.1 pool** instead of
sharing the h2 connection — uploading dozens of large images will not stall
concurrent small requests. Tune the threshold with
`UPSTREAM_HTTP2_LARGE_MB` / `--http2-large-mb` (default 3.5; `0` disables it).
There is also `UPSTREAM_HTTP3=1` / `--http3` to
switch to HTTP/3 (QUIC): direct
deployments without an upstream proxy and with `https://` endpoints only
(warns and ignores when a proxy is set or an endpoint uses `http://`),
overrides HTTP/2 options, and has no automatic fallback. See the HTTP/2 and
HTTP/3 sections in `docs/reference.en.md`.

---

## Troubleshooting

| Symptom | Likely cause | Fix |
|---|---|---|
| Exits with code 1, `端口 ... 无法绑定` | port taken | kill the old instance or change `--port` |
| Exits with code 1, `该目录下已有实例在运行` | two instances in one dir | use another dir, or stop the old one (`--force` overrides) |
| Every request `401` | access control on, token missing/wrong | send `Authorization: Bearer <token>` |
| Every request `503`, "no key" | empty pool | set `OPENCODE_API_KEY` in `.env` |
| `503` listing each key's reason | all keys cooling/exhausted/invalid | fix per key, wait, or add another |
| Cache hit rate stuck at 0% | volatile text at the start of the prompt | see the cache section in the reference |
| Generic upstream `400` about an unknown header | `x-opencode-session` still sent | set `UPSTREAM_PROVIDER=generic` |
| Upstream timeouts but local network is fine | upstream needs a proxy | set `UPSTREAM_PROXY` |
| Stream dies mid-way, recorded as `504` | upstream idle beyond the budget | raise `UPSTREAM_TIMEOUT_IDLE` |
| Every request `503`, `circuit open` | breaker tripped | wait `Retry-After`, then investigate |
| LAN clients cannot connect | firewall prompt was denied | allow the port |

---

## More

- **[Reference](docs/reference.en.md)** — prefix-cache mechanics and how to read
  the logs, full flag/env table, instance layout, key-pool rules, security notes,
  performance numbers, testing
- **[Protocol comparison](docs/protocols.en.md)** — endpoints, usage-field
  mapping, cache ownership per protocol, upstream quirks (measured numbers)
- **`simple-llm-router analyze-cache --hours 24`** — cache-miss attribution from
  the metrics database
- **`simple-llm-router mock`** — fake upstream for development and load testing,
  costs nothing
- **`go test ./...`** — full suite including end-to-end (builds the real binary,
  runs two instances from two directories on two ports);
  `go test -short ./...` skips end-to-end

## License

MIT, see [LICENSE](LICENSE).
