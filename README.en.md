# opencode-go-proxy

[简体中文](README.md) · **English**

Forward OpenCode Go's three protocols as they are — OpenAI chat, OpenAI
Responses, Anthropic Messages, each to its own native endpoint, with nothing
translated between them — adding the `x-opencode-session` header no client form
can send, plus a local dashboard for tokens, cost, latency and cache hit rate.

Zero dependencies · one file · Python 3.8+

```
Your client ──▶ /v1/chat/completions ─┐
            ──▶ /v1/responses        ─┼──▶ opencode.ai
            ──▶ /v1/messages         ─┘
                        │
                        ├─ dashboard  http://127.0.0.1:45104/
                        └─ metrics    metrics.db (SQLite, survives restarts)
```

---

## Why this exists

The project started from one dead end: connecting WorkBuddy to OpenCode Go
through its "custom provider" form.

That form offers three fields — base URL, API key, model id — and nowhere to put
a request header. OpenCode Go requires one: `x-opencode-session`. So the
connection cannot be made at all. The payload was never the problem: both sides
speak HTTP + JSON, so a body can be forwarded byte-for-byte — each of the three
protocols has its own native endpoint upstream, and nobody has to translate into
anyone else's shape. What is missing lives strictly in the headers.

The header does two separate jobs, and it is worth keeping them apart:

| | What it decides | If it is missing or unstable |
|---|---|---|
| **Admission** | whether the upstream serves the request | nothing works — you cannot connect at all |
| **Cost** | whether consecutive turns share a cached prefix | 0% cache hit, roughly **5–25×** the necessary spend |

> That 5–25× applies to chat and responses, whose upstream cache is keyed by
> session. `messages` caches per `cache_control` breakpoint, so a new session
> costs nothing there — see the
> [protocol comparison](docs/protocols.en.md#4-where-the-cache-actually-lives-the-least-intuitive-part).

So a process has to sit in the middle: receive the request, attach the header,
issue it upstream, stream the answer back. That is the whole project — the exact
header set and how the session id is derived are in the
[reference](docs/reference.en.md#how-the-header-is-attached). The dashboard, the
accounting and the cache diagnosis grew on top of it — once a request passes
through your own process, you may as well count it.

> This is not a quirk of one client. A custom-provider form is almost always URL
> + key + model; any upstream that expects a bespoke header is unreachable from
> it. The general fix is to terminate the request somewhere you control.

---

## Quick start

### 1. Get a key

Create an API key at OpenCode. It looks like `oc_sk_...`.

Upstream keys stay **server-side**; clients never bring their own. One key is
enough to start — several can be rotated later
([reference](docs/reference.en.md#upstream-api-keys)).

### 2. Configure

```bash
git clone https://github.com/Jayvinz/opencode-go-proxy.git
cd opencode-go-proxy

cp .env.example .env      # Windows: copy .env.example .env
# then edit .env and set OPENCODE_API_KEY
```

### 3. Run

**macOS / Linux**

```bash
chmod +x scripts/start.sh
./scripts/start.sh
```

**Windows**

```bat
scripts\start.bat
```

Or directly, on any OS:

```bash
python3 proxy.py --port 45104 --log-file cache.log
```

You should see (the console output is Chinese; the structure is the point):

```
[proxy] 监听     http://127.0.0.1:45104   (v5 / sqlite)
[proxy] 面板     http://127.0.0.1:45104/
[proxy] 数据库   ./metrics.db
[proxy] 会话     mode=conv max=1024
[proxy] 提供商   opencode  会话头=发送
[proxy] 上游     https://opencode.ai/inference/go/openai/v1/chat/completions
[proxy] 上游代理 未配置
[proxy] 上游key  n=1 mode=serial available=1
[proxy] 缓存诊断 已开启 -> cache.log
```

### 4. Point a client at it

```bash
curl http://127.0.0.1:45104/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer unused" \
  -d '{"model":"deepseek-v4.1-flash",
       "messages":[{"role":"user","content":"hello"}],
       "stream":true}'
```

`Authorization` carries the **access password**, and only when you turned the
gate on — replace `unused` in that case. The upstream key is never sent by the
client.

### 5. Optional: start at login

```bash
python scripts/autostart.py install     # register
python scripts/autostart.py status      # registered / running?
python scripts/autostart.py uninstall   # remove
```

No admin rights, nothing to compile. Port and bind address are frozen into the
service, so a manual run and the service cannot end up on different ports.
Per-platform mechanics (systemd user unit / launchd agent / Windows `.vbs`) are
in the [reference](docs/reference.en.md#deployment-port-bind-access).

---

## Clients

<details>
<summary><b>WorkBuddy / CodeBuddy</b></summary>

Settings → Models → add a custom model:

| Field | Value |
|---|---|
| Provider | Custom |
| URL | `http://127.0.0.1:45104/v1/chat/completions` |
| API Key | the access password if gating is on; otherwise any placeholder (`unused`) |
| Model | any id the proxy supports, e.g. `deepseek-v4.1-flash` |
| **Custom protocol** | **must be ON** |
| Tool calls | on |
| Reasoning | on, efforts `low/high/max` |
| Max input / output | `1000000` / `384000` |

**Custom protocol** is required: it tells the client to use your URL verbatim
instead of rewriting it to `/chat/completions`.

Note what this form does not offer — a field for request headers. That is exactly
why pointing it straight at OpenCode Go fails, and why the proxy exists.
</details>

<details>
<summary><b>OpenAI Python SDK</b></summary>

```python
from openai import OpenAI

client = OpenAI(base_url="http://127.0.0.1:45104/v1", api_key="unused")

r = client.chat.completions.create(
    model="deepseek-v4.1-flash",
    messages=[{"role": "user", "content": "hello"}],
)
print(r.choices[0].message.content)
```
</details>

<details>
<summary><b>Any OpenAI-compatible tool</b></summary>

Base URL `http://127.0.0.1:45104/v1`; the access password as the API key if
gating is on, otherwise any placeholder. Works with Cline, Continue, LiteLLM and
most editors.
</details>

---

## Using it

Open <http://127.0.0.1:45104/> while the proxy runs.

- Token and cost totals per model, over a selectable window, plus today / month
  cards with deltas
- Per-request table: TTFT, duration, decode t/s and end-to-end t/s, cache hit
  rate, status — filter by model, status or upstream key, export to CSV
- Upstream key table: state, cooldown countdown, per-key usage, enable/disable
- Concurrency gauge; model catalog synced from upstream at startup
- Everything lands in `metrics.db` and survives restarts. Nothing is uploaded.

Two throughput figures are shown **side by side**, never mixed:

| Column | Formula | Meaning |
|---|---|---|
| **decode t/s** | output ÷ generation time | first-token wait excluded — model's token rate |
| **end-to-end t/s** | output ÷ total duration | includes that wait — what you actually waited |

On measured traffic the first token took 48% of the wall clock, so the two differ
by ~1.9×. The card shows decode as the main number with end-to-end underneath,
and both tables carry one column each — so "slow to start" and "slow to stream"
stay distinguishable.

### Endpoints

| Endpoint | Purpose |
|---|---|
| `GET /` | dashboard |
| `GET /health` | liveness probe, does not touch upstream |
| `GET /api/summary?hours=24` | totals |
| `GET /api/requests?limit=50&offset=0&hours=24&model=&status=&key=` | per-request rows (paginated; total in the `X-Total-Count` header) |
| `GET /api/keys?hours=24` | upstream key states + per-key usage |
| `GET /api/breakdown?hours=24` | per-model aggregation |
| `GET /api/callers?hours=24` | per-caller usage |
| `GET /api/export.csv?hours=24&key=` | CSV export |
| `POST /v1/chat/completions` | the actual proxy (chat protocol) |
| `POST /v1/responses` | same forwarding, OpenAI Responses protocol |
| `POST /v1/messages` | same forwarding, Anthropic Messages protocol |
| `POST /v1/messages/count_tokens` | context counting, forwarded, not accounted |
| `GET /v1/models` | fetches the upstream model list and refreshes the cache; falls back to the local cache when upstream is down or the breaker is open |

### Same-protocol forwarding only — no protocol translation

Each endpoint forwards **within its own protocol**; the three do not convert
into one another:

| Downstream | Upstream |
|---|---|
| `POST /v1/chat/completions` | `.../openai/v1/chat/completions` |
| `POST /v1/responses` | `.../openai/v1/responses` |
| `POST /v1/messages` (and `count_tokens`) | `.../anthropic/v1/messages` |

The body goes out as-is and the response comes back as-is: no rewriting chat
`messages` into `input[]`, no turning Anthropic content blocks into OpenAI
shapes, and no falling back from one path to another.

Changing protocol is therefore **the client's job**: sending
`/v1/chat/completions` to a model the upstream implements on the Responses
protocol still hits the upstream translation bug (next section) — the way
around it is for the client to speak Responses. Likewise `/v1/messages` will
not translate an Anthropic request into a chat request to suit another model.

Why not translate: a layer we write becomes a new source of bugs, and once it
stacks on top of the upstream's own translation, a failure no longer tells you
which layer mangled the request. One less layer, one less thing to diagnose.

### The Responses endpoint

Some models are implemented on the Responses protocol upstream (the
`subq-savant` family, for example). Their `chat/completions` is produced by a
gateway-side translation, and that translation breaks **tool results**: the
first turn — with `tools` declared — is fine and the model really does return
`tool_calls`, but the second turn, the one that sends the result back, always
fails with

```
400 Upstream request failed: [validation_error] Validation failed:
    input/6/output: must be string; input/6/output: must be array;
    input/6/output: must match a schema in anyOf
```

`input/N/output` is where `function_call_output.output` sits in the Responses
schema — not message number N, but item N of the translated array. Requests like
that only work natively: `POST /v1/responses` hands the body to the gateway's
own `/v1/responses` untouched, so the tool result never passes through the
broken translation.

```bash
curl http://127.0.0.1:45104/v1/responses \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer public" \
  -d '{"model":"subq-savant-1.4-free","input":"say hi"}'
```

Session headers, key pool and accounting are identical to the chat endpoint (the
dashboard row gets a `resp` marker), and `requests.protocol` records which
protocol was used. The target is composed from `UPSTREAM_BASE_URL` using the
provider's path template (`<base>/responses` for generic upstreams) — same host
means a shared connection pool; override with `UPSTREAM_RESPONSES_URL=<url>`.

### The Anthropic Messages endpoint

Claude-family clients (Claude Code, the Anthropic SDKs) speak the Messages
protocol. The same gateway implements it natively, so `POST /v1/messages`
forwards the body to `.../anthropic/v1/messages` untouched: `system`, `tools`
with `input_schema`, `thinking`, `tool_use` / `tool_result` are never
translated.

```bash
curl http://127.0.0.1:45104/v1/messages \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer public" \
  -d '{"model":"claude-haiku-5-5","max_tokens":32,
       "messages":[{"role":"user","content":"say ok"}]}'
```

Accounting has to follow Anthropic's convention: `usage.input_tokens` is only
the **uncached remainder**, so total input is
`input_tokens + cache_read_input_tokens + cache_creation_input_tokens`
(`cache_creation` is a cache *write*, not a hit). The dashboard's "input" and
hit rate use that sum — a measured cached request reports `input=13 /
cache_read=5411`, i.e. a 99.8% hit rate; storing `input_tokens` as the prompt
size would print 41623%.

The target is composed from `UPSTREAM_BASE_URL` using the provider's template:
OpenCode's base is `.../inference/go` and yields `.../anthropic/v1/messages`;
a generic base carries `/v1` and yields `<base>/messages`. Override with
`UPSTREAM_MESSAGES_URL`. Same host means a shared connection pool.

`POST /v1/messages/count_tokens` is forwarded too — Claude Code asks for the
context size every turn. It produces no tokens and costs nothing, so it stays
**out of the metrics table**; recording it would fill the dashboard with
`prompt=0` rows and distort the speed and hit-rate figures.

**The three protocols cache differently (measured).** `chat/completions` and
`responses` cache per session — the same sid still hits on the next call
(96–99%), while a different sid misses even with byte-identical content. `messages` caches per
`cache_control` breakpoint, so a new sid still hits. Changing session therefore
only costs anything on the first two. Endpoints, usage mapping and every
measured number are in the [protocol comparison](docs/protocols.en.md).

---

## Configuration

### Port and bind address

Flags beat environment, environment beats defaults:

```bash
python3 proxy.py --port 45104 --host 127.0.0.1
PORT=45104 HOST=127.0.0.1 python3 proxy.py
```

| `--host` | Who can reach it |
|---|---|
| `127.0.0.1` (default) | this machine only |
| `0.0.0.0` | every interface, LAN included |
| `192.168.5.13` | that one NIC |

The default port **45104** is obscure on purpose — `8000` / `8080` / `3000` are
taken by something on most machines. If it is occupied, pass another `--port`;
startup exits with code 1 and names the process holding it
([sample output](docs/reference.en.md#the-port-is-already-taken)).

### Access control

Every request spends *your* credit, so anyone who can reach the port is spending
it. Before binding beyond localhost, turn the gate on:

```bash
python3 proxy.py --access-key my-secret-token
```

Clients then send `Authorization: Bearer my-secret-token`. Everything except `/`
(the page itself) and `/health` is gated. Off by default; `--public` forces it
off. It is a shared-secret whitelist, not an auth system — for public exposure
put a real reverse proxy in front
([reference](docs/reference.en.md#deployment-port-bind-access)).

### Several keys

```bash
# one line, comma separated — as many as you like
OPENCODE_API_KEYS=main=oc_sk_aaaa, backup=oc_sk_bbbb, spare=oc_sk_cccc
OPENCODE_KEY_MODE=serial          # or balance
```

`serial` burns one key down before touching the next; `balance` pins a session to
a key so a mid-conversation switch never breaks the prefix cache. Labels are
optional and only change how keys are named in the dashboard.

Keep the list on **one line**: `.env` is read line by line, so wrapping it would
turn the second line into a separate variable and silently drop those keys.
Eviction is decided by the upstream (`402` / `429` / `401`) with doubling
cooldowns, and state survives restarts —
[full rules](docs/reference.en.md#upstream-api-keys).

### Other upstream providers

The project started with OpenCode Go, but it forwards three endpoint protocols
verbatim: OpenAI Chat Completions (`/v1/chat/completions`), OpenAI Responses
(`/v1/responses`) and Anthropic Messages (`/v1/messages`). Bodies are never
rewritten and protocols are never translated. Both styles can be mixed: give a
base URL and the program composes all four endpoints, or write a full URL for a
single protocol — **an explicit URL wins over composition**. New config uses
the generic `UPSTREAM_*` names; the old `OPENCODE_*` variables still work. When
both are set, the generic name wins.

```bash
UPSTREAM_BASE_URL=https://api.example.com/v1
UPSTREAM_API_KEY=sk-xxx
UPSTREAM_PROVIDER=auto          # auto / opencode / generic; default auto
```

Endpoint templates (include the version segment such as `/v1` in the base):

| Endpoint | `provider=generic` | `provider=opencode` |
|---|---|---|
| chat | `<base>/chat/completions` | `<base>/openai/v1/chat/completions` |
| responses | `<base>/responses` | `<base>/openai/v1/responses` |
| messages | `<base>/messages` | `<base>/anthropic/v1/messages` |
| models | `<base>/models` | `<base>/v1/models` |

The default base is `https://opencode.ai/inference/go`, which composes exactly
the same URLs as before. `auto` picks the OpenCode template when the host is
`opencode.ai` or the path contains `/inference/go` (with or without a trailing
slash), and the generic template
otherwise. `UPSTREAM_CHAT_URL`, `UPSTREAM_RESPONSES_URL`,
`UPSTREAM_MESSAGES_URL` and `UPSTREAM_MODELS_URL` each override one result;
the others still come from the base. `UPSTREAM_CHAT_URL` also works alone,
in which case the siblings follow the legacy derivation. Priority is
**explicit `*_URL` > base composition**; for the same protocol, a generic name
beats a legacy one.

> `UPSTREAM_URL` is the previous name and is still accepted as a **full chat
> URL** alias, as is `OPENCODE_UPSTREAM`; their paths are kept verbatim.
> If `UPSTREAM_BASE_URL` accidentally contains a chat URL, the endpoint part is
> stripped and the startup banner says so.

**The session header follows the provider.** `x-opencode-session` names the
upstream cache prefix, so OpenCode needs it. Generic services usually ignore
it, but some reject unknown headers with a 400. `auto` (the default) sends it
when the host is `opencode.ai` or the path contains `/inference/go`, and
skips it otherwise. Override with `UPSTREAM_PROVIDER=opencode|generic` or
`UPSTREAM_SEND_SESSION_HEADER=1|0`; the CLI equivalents are `--session-header`
and `--no-session-header`.

> A legacy setup that only sets `OPENCODE_UPSTREAM` to a self-hosted gateway
> is still treated as OpenCode, so upgrading never silently drops the header.

| Purpose | Generic name | Legacy name (still supported) |
|---|---|---|
| Main base URL | `UPSTREAM_BASE_URL` | — |
| Chat full URL | `UPSTREAM_CHAT_URL` | `UPSTREAM_URL` (old alias) / `OPENCODE_UPSTREAM` |
| Model catalog | `UPSTREAM_MODELS_URL` | `OPENCODE_UPSTREAM_MODELS` |
| Responses / Messages | `UPSTREAM_RESPONSES_URL` / `UPSTREAM_MESSAGES_URL` | `OPENCODE_UPSTREAM_RESPONSES` / `OPENCODE_UPSTREAM_MESSAGES` |
| Keys | `UPSTREAM_API_KEY` / `UPSTREAM_API_KEYS` | `OPENCODE_API_KEY` / `OPENCODE_API_KEYS` |
| Key rotation | `UPSTREAM_KEY_MODE` | `OPENCODE_KEY_MODE` |

### Upstream network proxy

For upstreams only reachable through Clash or another proxy, set
`UPSTREAM_PROXY`. It applies **only to upstream traffic** — the local listener
and its health check are never proxied.

```bash
UPSTREAM_PROXY=http://127.0.0.1:7890        # or socks5://127.0.0.1:7890
UPSTREAM_PROXY_ENABLED=1                    # set 0 to disable without deleting the URL
```

Both `http://` and `socks5://` are supported (with remote DNS resolution);
credentials go in the URL as `http://user:pass@host:port`. Clash Verge's mixed
port speaks both protocols, so either form works. Chat, Responses, Messages
and the model-catalog sync all share this one configuration, and connection
pooling still applies. Use `--upstream-proxy` to override on the command line
and `--no-upstream-proxy` to turn it off temporarily.

System `HTTP_PROXY` / `HTTPS_PROXY` are deliberately **not** inherited — that
would route upstream traffic through whatever the host happens to be using.
Set `UPSTREAM_PROXY` explicitly when you want a proxy.

### Weak networks and upstream stability

Four layers, all configurable.

**Timeouts are split by phase.** There is no single 600-second cap anymore:

| Phase | Variable | Default | Covers |
|---|---|---|---|
| connect | `UPSTREAM_TIMEOUT_CONNECT` | 15s | DNS + TCP + proxy handshake + TLS |
| ttft | `UPSTREAM_TIMEOUT_TTFT` | 65s | request sent → response headers (also covers uploading a large body) |
| idle | `UPSTREAM_TIMEOUT_IDLE` | 35s | gap between two streamed chunks |

A timeout returns `504` and names the phase (`connect` / `ttft` / `idle` /
`body`). Command line: `--timeout-connect`, `--timeout-ttft`, `--timeout-idle`.

Model catalog requests (`GET /v1/models` and the startup sync) use the same
timeouts: a dead upstream no longer costs a flat 30-second wait, and the proxy
falls back to the locally cached catalog.

**Connection keepalive.** Connections enable `SO_KEEPALIVE` (with per-OS probe
settings), so NAT or a firewall will not silently drop an idle connection.
Disable with `UPSTREAM_TCP_KEEPALIVE=0` or `--no-keepalive`. Idle pool
connections are recycled after 90s (`UPSTREAM_POOL_IDLE_SECONDS`, `--pool-idle`).

**Upstream circuit breaker.** After 5 consecutive network errors / `502` /
`503` / `504`, the breaker opens and returns `503` + `Retry-After` immediately
for 15s without touching the upstream; it then admits a single probe and closes
on success. `401/402/403/429` belong to keys and are handled by the key pool —
they never trip the breaker, because one rate-limited key does not mean the
whole upstream is down. Tune with `UPSTREAM_BREAKER_THRESHOLD` (0 disables) /
`UPSTREAM_BREAKER_OPEN_SECONDS`, or `--breaker-threshold` / `--breaker-open`.

When the model catalog lives on the same `host:port` as chat, they **share one
breaker**: if the upstream is down, chat fails fast and the model list stops
hammering it too — during an open breaker the list is served straight from the
local cache. Point the catalog at a different host and it gets its own breaker.

**Pool metrics.** The panel header, `/api/summary`'s `pool` field and `/health`
expose reuse rate, failure rate, the four timeout counters and the breaker
state. When diagnosing a weak link, look here first: it separates "slow to
connect" from "slow to stream".

---

## Troubleshooting

| Symptom | Likely cause | Fix |
|---|---|---|
| startup exits with code 1, `端口 ... 无法绑定` | port taken | [stop the other instance or change the port](docs/reference.en.md#the-port-is-already-taken) |
| every request `401` | gate is on, password missing or wrong | send `Authorization: Bearer <password>` |
| every request `503`, mentions no key | pool is empty | set `OPENCODE_API_KEY` in `.env` |
| `503`, per-key reasons | all keys cooling / exhausted / invalid | read the reason, wait or add a key |
| cache hit rate stuck at 0% | volatile text at the start of the prompt | [cache notes](docs/reference.en.md#prompt-caching) |
| generic upstream returns 400 about an unknown header | `x-opencode-session` is still being sent | set `UPSTREAM_PROVIDER=generic` |
| upstream times out while local networking is fine | upstream needs a proxy | set `UPSTREAM_PROXY=http://127.0.0.1:7890` |
| stream breaks mid-way, recorded as `504` | upstream went quiet past the idle timeout | raise `UPSTREAM_TIMEOUT_IDLE` |
| every request `503` with `circuit open` | upstream failed repeatedly and tripped the breaker | wait `Retry-After`; investigate if it persists |
| LAN client cannot connect | firewall prompt was declined | allow the port in the firewall |

---

## More

- **[Reference](docs/reference.en.md)** — how the prefix cache works and how to read
  its log, the full CLI and environment variables, key-pool rules, security
  notes, performance numbers, limitations, tests
- **[Protocol comparison](docs/protocols.en.md)** — where each of chat / responses /
  messages is forwarded, how usage maps, where the cache lives, and the upstream
  limits, on one page with measured numbers
- **`python3 scripts/ci_upstream_proxy.py`** — offline check of generic upstream
  config, HTTP/SOCKS5 proxying and the session-header switch (built-in fake
  upstream and fake proxies, no quota spent)
- **`python3 scripts/ci_upstream_resilience.py`** — offline check of split
  timeouts, TCP keepalive, the circuit breaker and pool metrics, including the
  model catalog's timeout and breaker fallback (fake upstream can switch to
  slow-headers / stalled-stream / slow-GET / always-503)
- **`python3 scripts/audit_cache_miss.py`** — why the cache missed: wasted
  tokens and spend by cause (reads `cache.log` and the metrics database)
- **`python3 bench.py`** / **`bench_live.py`** — component and end-to-end
  benchmarks
- **`mock_upstream.py`** / **`mock_cache_upstream.py`** — develop without
  spending quota

## License

MIT — see [LICENSE](LICENSE).
