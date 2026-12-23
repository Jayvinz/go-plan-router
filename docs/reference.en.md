# Reference

[简体中文](reference.md) · **English**

Details moved out of the [README](../README.en.md) to keep it readable: the full
key-pool and deployment rules, how the prefix cache works and how to read its
log, the long troubleshooting notes, performance numbers, security notes, the
complete CLI, and how the test suite is built.

The short version — install it, connect a client, read the dashboard — is in the
[README](../README.en.md).

## Contents

- [The four protocols, side by side](protocols.en.md) — chat / responses / messages / Google v1beta differences
- [How the header is attached](#how-the-header-is-attached)
- [Upstream API keys](#upstream-api-keys)
- [Deployment: port, bind, access](#deployment-port-bind-access)
- [Prompt caching](#prompt-caching)
- [Logs and reports](#logs-and-reports)
- [Troubleshooting](#troubleshooting)
- [Performance](#performance)
- [Security](#security)
- [Limitations](#limitations)
- [Where the effort went](#where-the-effort-went)
- [CLI and environment](#cli-and-environment)
- [Development and testing](#development-and-testing)
- [Contributing](#contributing)

---

## Where the effort went

Three-protocol passthrough and the dashboard are table stakes and are not
repeated here. These four are where the work actually went, and what separates
this from "any reverse proxy":

| Capability | In one line | Details |
|---|---|---|
| **Dedicated OpenCode/Command session-header support** | four derivation modes for `x-opencode-session` / `CommandCode-Session-Id`; the same session is still recognised after a restart | [How the header is attached](#how-the-header-is-attached) |
| **Weak-network first** | separate connect / first-byte / inter-chunk idle timeouts, per-host breaker, in-stream watchdog | [Timeouts split by stage](#timeouts-are-split-by-phase) |
| **Connection reuse** | keep-alive pool plus TLS session tickets, so a reconnect skips the full handshake | [Connection keepalive and the pool](#connection-keepalive-and-the-pool) |
| **Upstream proxy** | HTTP CONNECT / SOCKS5 (with auth) when a direct path jitters | [How the proxy is used](#how-the-proxy-is-applied) |

None of these come for free from a config switch: the session key must survive a
restart, the timeouts must name the stage that stalled, reuse must not
double-bill a retry, and the proxy has to carry the TLS handshake inside the
tunnel too.

---

## How the header is attached

Every outgoing header is assembled from scratch, and the session id is derived
locally:

```go
h := map[string]string{
    "Authorization":   "Bearer " + key,
    "Content-Type":    "application/json",
    "Accept":          accept,          // stream: "text/event-stream, application/json"
    "Accept-Encoding": "identity",
}
for k, v := range opts.ClientHeaders {  // default: the OpenCode CLI fingerprint
    h[k] = v
}
if opts.SendSessionHeader {
    h[opts.SessionHeaderName] = sid  // opencode: x-opencode-session; commandcode: CommandCode-Session-Id
}
```

(For the Google native protocol against Google's own API (`*.googleapis.com`) the
auth header is `x-goog-api-key: <key>` rather than `Authorization: Bearer` —
Google treats Bearer as an OAuth token and returns 401 for an API key; the
OpenCode gateway and generic relays still get Bearer.)

Three things make that work:

1. **The id is derived, not invented.** A prefix-chain fingerprint over the
   message list produces one id per conversation, held stable across turns and
   across model switches. This is the part that is easy to get wrong: a fresh
   `uuid4()` per request looks perfectly reasonable in a log and still hits 0%,
   because it tells the upstream that every turn is a new conversation.
2. **It is set on the retry path too.** When a dead key hands the same request to
   the next one, the headers are rebuilt with the same `sid` — a key rotation
   must not look like a new conversation, or it would throw away the prefix it
   was supposed to preserve.
3. **The header set replaces, never merges.** Nothing from the incoming request
   is copied through. Merging the client's `Accept-Encoding: gzip` would silently
   undo `identity` (deltas arrive in blocks instead of as they are written);
   merging its `Authorization` would put the access password on the wire to the
   upstream. The incoming request is read for four things only: `Authorization`
   for the gate, `Content-Type` and `Origin` for the cross-site guard,
   `Content-Length` to validate and read the body.

The remaining headers are fixed rather than forwarded — `Accept` states SSE
explicitly so the upstream does not answer with a buffered JSON body that has to
be drained first, and `User-Agent` is pinned so the upstream sees one stable
client identity no matter which SDK is in use.


### Client identity: OpenCode by default

Upstreams decide whether to serve you by looking at the client fingerprint, so the
outgoing identity is not a detail. By default it is the OpenCode CLI shape — the
one client opencode.ai accepts unconditionally, and the reason this proxy exists.

`--client-identity` switches it (`PROXY_CLIENT_IDENTITY` is equivalent):

| Preset | User-Agent | Extra fingerprint headers | Basis |
|---|---|---|---|
| `opencode` (default) | `opencode/latest/2.1.4/cli` | `x-opencode-client: cli`, `x-opencode-project: global` | captured from the wire |
| `claude-code` | `claude-cli/2.1.327 (external, cli)` | `x-app: cli`, `anthropic-dangerous-direct-browser-access: true` | capture / public RE notes |
| `codex` | `codex_cli_rs/0.177.4` | `originator: codex_cli_rs`, `version: 0.177.4`, `openai-beta: responses=experimental` | official constants + capture |
| `cursor` | `Cursor/1.0.3` | — | community-verified token |
| `cline` | `Cline/3.0.74` | — | community-verified token |
| `roo-code` | `Roo-Code/3.0.0` | — | community-verified token |
| `kilo-code` | `kilo-code/7.8.27` | — | community-verified token |
| `pi` | `pi/1.5.2 (darwin; node; arm64)` | — | community-verified token |
| `omp` | `omp/18.22.2` | — | community-verified token |
| `trae` | `Trae/1.0.0` | — | token confirmed, version is a placeholder |
| `qoder` | `Qoder/1.0.0` | — | same |
| `codebuddy` | `CodeBuddy/1.0.0` | — | same |
| `workbuddy` | `WorkBuddy/1.0.0` | — | same |
| `antigravity` | `Antigravity/1.0.0` | — | same (alias `agy`) |

Three values are not presets: `generic` (report this program's own UA), `custom`
(only what you configure) and `auto` (`opencode` when `provider=opencode`,
otherwise `generic`). Aliases: `cc` / `claude` → `claude-code`, `roo` → `roo-code`,
`agy` → `antigravity`.

Bumping a version is the common case — the preset's fingerprint headers stay, only
the UA changes:

```bash
# local claude was upgraded, change the version only
--client-identity claude-code --client-ua "claude-cli/2.2.0 (external, cli)"

# add your own marker on top of a preset (the gateway may reject unknown headers)
--client-identity trae --client-header "x-org: acme"
```

**Two hard rules**, enforced in code:

- `Authorization` / `x-api-key` / `api-key` cannot be part of the identity. The
  upstream key always comes from the server-side pool — otherwise a client could
  hand over a password and bypass key eviction.
- `Host` / `Content-Length` / `Transfer-Encoding` / `Accept-Encoding` /
  `Content-Type` cannot be changed either. The connection and the body decide them;
  hardcoding them only produces 400s or a compressed SSE stream.

**Whether to impersonate at all** is your call: it puts quota, risk scoring and
rate limits on a client you do not own. Do it only against upstreams you are
entitled to use. Where the upstream explicitly asks clients to identify themselves
(OpenCode Go's own docs say so), `--client-identity generic` is the honest choice.

### What it costs

This is not a transparent pass-through, and it should not be described as one. A
header a client might legitimately want to send — a trace id, an organisation id,
a custom `OpenAI-Beta` flag — does not survive the hop. If you need one to reach
the upstream, it has to be added to the dict above.

---

## Upstream API keys

### One key

```bash
OPENCODE_API_KEY=oc_sk_xxxx
```

### Several keys

One key is fine until it runs out mid-day. The proxy can hold several and
rotate them, with either of two policies (`--key-mode` / `OPENCODE_KEY_MODE`):

| Mode | Behaviour | Use when |
|---|---|---|
| `serial` (default) | always use the first available key in config order; move to the next only when one is exhausted | each key has a monthly allowance you want to burn down one at a time |
| `balance` | hash the **session id** onto a key (rendezvous hashing) | you want throughput from several accounts without hurting the cache |

`balance` is deliberately **not** round-robin. Upstream caching is a *prefix*
cache, so a conversation that switches keys mid-way loses the entire prefix and
pays 5–25× more for that turn. Rendezvous hashing pins a session to one key, and
when a key drops out only the sessions that were on it move; every other
conversation stays where it was.

Configure in `.env` (comma separated, `label=key` optional, no limit on count):

```bash
OPENCODE_API_KEYS=main=oc_sk_aaaa, backup=oc_sk_bbbb, spare=oc_sk_cccc
OPENCODE_KEY_MODE=serial
```

`.env` is parsed one line per variable, so the whole list has to stay on a single
line — wrapping it turns the second line into an unrelated variable and those
keys are dropped without a warning. A literal newline is accepted only when the
variable is set from a shell or CI (`_split_key_specs` splits on commas *and*
newlines for that reason).

The label is what the dashboard shows; it must be 1–32 characters of letters,
digits, `_`, `.` or `-`. Keys can themselves contain `=` (base64 padding), so the
`label=key` split is conservative — it only triggers when the prefix looks like a
label, what follows is long enough to be a key, and does not itself start with
`=`. Otherwise the whole string is the key.

Or on the command line, repeatable:

```bash
simple-llm-router --api-keys main=oc_sk_aaaa --api-keys backup=oc_sk_bbbb \
                 --api-keys spare=oc_sk_cccc
```

`OPENCODE_API_KEY` still works and is treated as a one-key pool, so existing
setups are unaffected.

### Eviction is decided by the upstream, not guessed

| Upstream says | State | What happens |
|---|---|---|
| `402`, or `429` whose body mentions quota / balance / credit | `exhausted` | long cooldown: 15 min, doubling to 6 h |
| `429` without those words | `cooling` | short cooldown: 20 s, doubling to 10 min |
| `401`, or `403` without quota wording | `invalid` | 6 h cooldown |
| anything else (`5xx`, timeouts, disconnects) | unchanged | the upstream is having a bad day, not the key |

An expired cooldown is not instantly "healthy": the key becomes *pending*, gets
one trial request, and returns to `active` only if that request succeeds. A
second failure earns a longer cooldown. State is persisted in `metrics.db`, so
restarting the proxy does not resurrect a key the upstream already rejected.

A request that lands on a dead key is retried on the next one **within the same
request**. That is safe here because `401/402/403/429` all happen before the
upstream generates anything — no tokens are billed twice. Attempts are capped at
`min(3, pool size)`, so a fully dead pool fails fast instead of hammering the
upstream. With more than three keys configured, one request walks at most three
of them; the rest are reached by later requests.

### The key never comes from the client

This rule is absolute: `X-Upstream-Key` and similar headers are ignored
outright, and `Authorization` is not an upstream key in any mode. Every outgoing
header is built from scratch — see
[How the header is attached](#how-the-header-is-attached) — so there is no path
by which a client value could become one.

Why so strict — once a client can bring its own key, `Authorization` means two
different things depending on configuration. The failure modes are ugly: the
access password gets forwarded upstream (leaking it), or the key pool silently
goes unused. One meaning is worth more than the flexibility.

Rules, in order:

1. Every request is served by a key from the server pool.
2. If the pool is empty the request gets `503` with a clear message. That is a
   server misconfiguration, not a client problem, and the status code says so.
3. If access gating is on, a valid password is required first; wrong or missing
   gets `401`.

**The key format is never validated.** The upstream may be a different vendor,
and the key format is defined by *that* service. A
bad key reveals itself as the upstream's own `401`, passed through verbatim.

> **Upgrading:** if clients were configured with their own `oc_sk_...` key (or
> an `X-Upstream-Key` header), those values are now ignored rather than used.
> Move the key into `.env`. An empty pool answers `503` instead of quietly
> looking healthy.

### In the dashboard

A **Upstream Key** table shows each key's masked form, state, cooldown
countdown, request / token / allowance totals, last used time and last error,
with enable/disable buttons. The request table gains a `Key` column, and the
toolbar filter narrows records — and the CSV export — to a single key.

Each row of the request table also ends with a **copy button**. One click puts
that request's essentials on the clipboard — timestamp, session id, prompt and
cached tokens, hit rate, cost, latency, error text, plus a `grep` command that
lands on the matching line in `cache.log` — ready to paste into an agent when
you want to know why that turn missed the cache. Copying prefers the async
clipboard API and falls back to the legacy one when the dashboard is served
over plain `http://` on a LAN address, so no HTTPS and no extra permission is
required.

**The request table is paginated**: 50 rows per page by default, with
prev/next buttons and a "page x / y · N total" label next to the heading. All
four toolbar filters — time range, model, status, key — apply to both the rows
and the total (`hours` / `offset` on `/api/requests`; the total rides in the
`X-Total-Count` header, so the body stays an array and older scripts keep
working).

This is not cosmetic: earlier versions pinned `limit=200` and ignored the time
range entirely, so once traffic grew, older requests fell out of the window.
One model's 19 records once sat entirely beyond the most recent 200 rows and
the dashboard looked as if that model had never been called.

### The Agent column: splitting a misleading bill

The `Agent` column comes from the client's `X-Agent-Type` and tells you **who
sent this turn**. The four shapes differ by an order of magnitude, and averaged
together they only produce "the hit rate is unstable":

| Tag | Meaning | Typical cost |
|---|---|---|
| `main` | main conversation, normal append | steady 98–99% cached |
| `subagent` | subagent, starts with 2 messages | ~25k cold, about $0.002 |
| `team` | teammate, first turn replays the shared transcript | 340k+ cold, about $0.03 |
| `compacting` | compaction, reads the full history to summarise it | 388k, about $0.04 |

Three more badges sit in the same column, and all mean **"looks like a miss,
isn't one"**:

- **`首` (first)** — this is the conversation's first request. Upstream cache is
  namespaced per session, so a new conversation has no prefix to reuse and
  `cached=0` is physics, not damage.
- **`回退` (rollback)** — this turn's history is *shorter* than the previous turn
  of the same conversation. The absolute `cached` count necessarily drops, but
  the prefix is intact, so the turn still hits and must not be counted as a miss.
- **`压缩` (in-place compaction)** — the client rewrote its own context in the
  same conversation: tens of thousands of tokens replaced by one
  `<system-reminder data-role="compact-summary">` block inserted after the system
  prompt, with the session id unchanged. The prefix inside one cache namespace is
  therefore edited, and upstream can only serve the part before the cut (usually
  that big system prompt). Measured twice: 33,536 cached of ~223k prompt, i.e.
  15% — the cache is not broken, and no key can fix it.

All three flags are decided on the server, not in the browser: `首` comes from
whether the metrics database already has a row for that sid (so a restart does
not relabel live conversations as new), while `回退` and `压缩` come from the
cache diagnostic's prefix comparison (compaction is recognised by the
`compact-summary` marker on the diverging message). The CSV export carries
`Agent` / first / rollback / compacted / idle-minutes columns, and the copied
text carries a single `来源` (source) line.

A fourth badge, **`闲 45m` (idle)**, marks a turn that came back after a long
pause — content and key unchanged, the upstream simply dropped the blocks. Three
things must hold: the gap is **at least 30 minutes**, not a single message in the
prefix changed, and the hit count collapsed by more than 90%. `idle_min` is only
written to the request row when that verdict actually holds; a normal cache hit
after a restart is no longer labelled "expired" on the dashboard, in the CSV or
by `analyze-cache`. The gap comes from one of two places:

- **the in-memory baseline is alive** (no restart): `_last_meta` remembers when
  the previous turn was compared, so it is a plain subtraction;
- **the baseline is gone** (restart or LRU eviction): the previous turn is looked
  up in the metrics database.

Both paths are needed. Without the second, the first turn after a restart is
always labelled `首` — a live conversation with 485 turns reported as brand new.
Without the first, a long session that idles for an hour on an un-restarted
process is filed as `cached 下降 → 前缀部分失效`, i.e. a normal TTL expiry gets
investigated as a bug.

---

---

## Deployment: port, bind, access

### Port and bind address

Both are configurable. Precedence is command line > environment > default:

```bash
simple-llm-router --port 45104 --host 127.0.0.1     # flags
PORT=45104 HOST=127.0.0.1 simple-llm-router         # environment (or .env)
```

| `--host` | Who can reach it | When to use |
|---|---|---|
| `127.0.0.1` (default) | this machine only | safest; single-machine use |
| `0.0.0.0` | every interface, LAN included | sharing with a phone or another box |
| `192.168.5.13` | that one NIC | pinning a specific adapter |

The default port is **45104**, chosen to be obscure on purpose. `8000`, `8080`,
`8787` and `3000` are permanent default-port tenants on most developer machines,
and colliding with one produces nothing but "address already in use" — with no
hint that some unrelated tool is holding it. 45104 also avoids the 49152+
ephemeral range, which the OS hands out at random and is therefore more likely to
be taken. If it is occupied, pass a different `--port`; no code change needed.
[What happens then](#the-port-is-already-taken).

When bound to a non-loopback address the banner prints the actual LAN address,
so you can copy it straight into a client:

```
[proxy] 监听     http://192.168.5.13:45104   (v1.4.0 / sqlite)
[proxy] 绑定     0.0.0.0:45104 (对外可访问)
[proxy] 实例     work · /home/me/simple-llm-router
```

### Multiple instances: one directory each

The same binary can run many times from different directories, each with its own
`.env`, its own `metrics.db` and its own port. That is how you keep a production
account and a staging account (or two upstreams) on one machine without any of
them seeing each other's data.

The unit of identity is the **directory**, not the process and not the port:

| Thing | Location | Why |
|---|---|---|
| `.env` | `<dir>/.env` | each instance may point at a different upstream with different keys |
| metrics | `<dir>/metrics.db` | request rows and session digests live here; sharing them mixes the books |
| instance record | `<dir>/.instance.json` | pid / port / start time, used to detect a second instance in the same dir |
| log | whatever `--log-file` says | keep it in the instance directory too |

**Two instances in one directory are refused.** SQLite would accept two writers
(it simply queues them), but the result is two processes interleaving rows in one
table, session ids colliding, and no way to tell whose request is whose — "it runs
but the books are ruined" is far worse than a failed start. So start-up reads
`.instance.json`: if a live instance owns this directory, exit with code 1 and say
which pid and port. `--force` overrides when you really do want a shared database.

```bash
# instance A: production account, port 45104
cd ~/svc/opencode-proxy && simple-llm-router --name prod

# instance B: another directory, another key set, another port
cd ~/svc/opencode-proxy-test && simple-llm-router --name test --port 45204

# or point at a directory without cd-ing
simple-llm-router --dir ~/svc/opencode-proxy-test --port 45204
```

Dashboards cannot be confused: `/health` carries an `instance` object,
`/api/summary` carries an `instance` block, the dashboard header shows an
`instance <name>:<port>` chip, and the port-conflict report names the instance and
its directory.

> The directory defaults to the **current working directory**, not the directory
> holding the binary. That is deliberate: put one binary on `PATH` and every
> instance still gets its own state. Prefixing with the executable's location
> would make all of them fight over one `metrics.db`.

### Automatic port selection

A busy port is a hard failure by default (with an owner report). To let it walk
upward instead:

```bash
simple-llm-router --auto-port                    # from --port upward
simple-llm-router --auto-port --auto-port-span 50
```

The actual port is written to `.instance.json` and printed in the banner
(`端口 45104 被占用 (in use), 自动改用 45105`). Client configuration has to follow,
so this suits "just get it running"; a fixed port is better for long-lived
deployments.

`--port 0` is a different thing: it asks the OS for any free port instead of
walking upward. Useful for a trial run or a one-shot integration test — read the
port from `.instance.json` or the banner.

### Access control

Because every request spends *your* credit, anyone who can reach the port is
spending it. If the proxy listens on anything other than localhost
(`--host 0.0.0.0`), turn on the gate:

```bash
simple-llm-router --access-key my-secret-token
# or, equivalently:
PROXY_ACCESS_KEYS=my-secret-token simple-llm-router
```

Now every client must send `Authorization: Bearer my-secret-token`. Multiple
tokens are allowed — comma or newline separated, `--access-key` may be repeated.
A wrong or missing token gets `401`, and the message says which.

**For any public deployment, keep downstream and dashboard credentials apart.**
The downstream key should only call `/v1/*`; the dashboard API exposes usage
details, sessions and upstream key state, and `POST /api/keys` can disable an
upstream key. Use a separate random secret as the admin key:

```bash
PROXY_ADMIN_KEYS=$(openssl rand -hex 32) simple-llm-router --access-key <key for clients>
```

- `/v1/*` only accepts `PROXY_ACCESS_KEYS` (`--access-key`); the admin key is
  not accepted there.
- `/api/*` only accepts `PROXY_ADMIN_KEYS` (`--admin-key`); a downstream key
  gets `401`.
- If `PROXY_ADMIN_KEYS` is unset the dashboard falls back to the downstream key
  (backward compatible); the startup banner warns about separating them.

The password is compared locally in constant time (`subtle.ConstantTimeCompare`)
and is **never forwarded upstream**. That is precisely why it must not double
as an upstream key: a header with two meanings eventually gets sent to the wrong
place.

Which surfaces are protected:

| Path | Gated |
|---|---|
| `/v1/chat/completions` | yes |
| `/v1/responses` | yes — one gate, all four protocols |
| `/v1/messages` | yes |
| `/v1/messages/count_tokens` | yes |
| `/v1beta/...` (and `/google/v1beta/...` alias) | yes (the Google entry also accepts `x-goog-api-key` and `?key=`) |
| `/v1/models` | yes — otherwise the cached model list leaks |
| `/api/*` (dashboard data) | yes — admin key `PROXY_ADMIN_KEYS` only (falls back to downstream key if unset) |
| `/` (dashboard page) | no — static HTML, and the browser needs to load it before it can prompt for a password |
| `/health` | no — anonymous probes get only `{"ok":true,"app":"simple-llm-router"}`; paths/PID/pool details require the admin key (`app` is the public identifier used to recognise another instance during port conflicts) |

The four generation endpoints (`chat/completions`, `responses`, `messages`,
`/v1beta/...`) each forward only to their **own** protocol upstream; the proxy
never translates between protocols, and `count_tokens` follows the messages target. Switching
protocol is the client's job — see "Same-protocol forwarding only" in the README.

Open the dashboard once with the key in the fragment:
`http://127.0.0.1:45104/#key=<admin-key>` — fragments are never sent to the
server or written to proxy/CDN access logs; the page stores it in
`localStorage` and clears the address bar. The legacy `?key=` form still works
but query strings may end up in access logs.

Other public-hardening defaults:

- **Request body limit** `PROXY_MAX_REQUEST_MB` (default 64, `--max-request-mb`);
  larger bodies get `413 request body too large`. Configure the same limit at
  the reverse proxy as well. Body reads also carry a 120 s deadline so a slow
  upload cannot pin a connection indefinitely.
- **Cross-site simple-request guard**: every POST entry point (`/v1/*`,
  `count_tokens`, `/v1beta/*`, `/api/*`) requires `Content-Type: application/json` (otherwise
  `415`) and rejects requests whose `Origin` does not match the request Host
  (`403`). A random web page can no longer spend quota or trigger an upstream
  sync with a `text/plain` no-cors POST; curl / SDK clients that send no
  `Origin` are unaffected.
- **Auth before parsing**: with an access password configured, `/v1/*` and
  `count_tokens` and `/v1beta/*` return 401 before reading the body, parsing JSON or computing
  session signatures — unauthenticated requests cause no memory/CPU/database work.
- **Error sanitisation**: 502/503/504 responses only carry a short reason
  (`upstream request failed`, `upstream ttft timeout`, ...); upstream hostnames,
  internal addresses and low-level errors stay in logs and the database.
- **Response headers**: every response gets `X-Content-Type-Options: nosniff`,
  `X-Frame-Options: DENY`, `Referrer-Policy: no-referrer`; the dashboard HTML
  also gets a CSP (self + inline only, `frame-ancestors 'none'`).

`--public` forces the gate off, overriding `PROXY_ACCESS_KEYS`. It exists so a
shared `.env` can carry a token for the deployment that needs it while you keep
running locally without one.

Default is off — right for a localhost tool, and it means upgrading changes
nothing. Bind to a non-loopback address without it and the startup banner says
so in four lines:

```
[proxy] !! 警告: 监听地址是 0.0.0.0, 且未启用下游访问鉴权
[proxy] !! 任何能访问此端口的人都会用你的默认 key 花你的额度
[proxy] !! 建议加 --access-key <口令> 或设置 PROXY_ACCESS_KEYS
[proxy] !! 只想本机用 -> 改回 --host 127.0.0.1
```

`simple-llm-router autostart install --host 0.0.0.0` goes further and **refuses to
install** unless `PROXY_ACCESS_KEYS` is in `.env` — it will not leave behind a
service that only becomes exposed at the next logon. When `--host` / `--name` /
`--port` are not passed explicitly, the installer inherits `HOST` / `PROXY_NAME`
/ `PORT` from `.env` just like a manual start; on Windows the `.vbs` is written
as UTF-16LE with BOM so non-ASCII directories or instance names do not garble.

> The firewall is a separate layer. On Windows the first listen on a new port
> raises an "allow network access" prompt; declining it leaves the port
> loopback-only. That is the OS, not this proxy.

#### Per-caller accounting

With the gate on, the proxy hashes each access password into a short caller id,
so several people sharing one proxy can still be told apart. No plaintext ever
reaches the database; with gating off every request is `default`.

```bash
curl http://127.0.0.1:45104/api/callers?hours=24
```

```json
[{"caller": "caller_ffaceef9", "total": 42, "prompt_tokens": 318204,
  "cached_tokens": 297152, "cache_rate": 0.9337, "allowance_usd": 0.0041,
  "sessions": 7, "models": 2, "last_ts": 1765365000.2}]
```

`caller` is `sha256(token)[:8]`.

---

---

## Prompt caching

Upstream caching is a **prefix cache**: it matches your request against previously
seen text from the very beginning, block by block. One consequence drives
everything:

> **Volatile text at the START of your prompt destroys the entire cache.
> The same text at the END costs almost nothing.**

Measured on this proxy with a real upstream:

| Layout | Cache hit | Cost per turn |
|---|---|---|
| `[19:16]` timestamp at the **start** of the system prompt | **0%** | `$2.1771e-04` |
| identical timestamp at the **end** of the last user message | **96%** | `$1.459e-05` |

That is a **15× difference** from moving one string.

Other measured facts:

- Cache granularity is roughly **1k tokens**. Shorter prompts never cache.
- `cached_tokens` clusters around multiples of 1152, but the block size is not
  perfectly stable (384 / 896 / 1280 also occur), so don't hardcode it.
- A healthy long conversation sits at **94–99%** hit rate. Each turn only pays
  for the newly appended tokens (typically 500–3000).
- The first turn of any conversation is always a full-price miss. That's
  unavoidable.
- **The upstream cache has a TTL measured in minutes.** Leave a conversation
  idle for a while and the cache is gone — same content, same key, but the
  upstream dropped the blocks. Over 5078 requests on 2026-12-12 the cliff was
  sharp:

  | Idle time | Next turn's hit rate |
  |---|---|
  | ≤ 32 min | 95%–99.8% (31.8 min and 32.3 min were still 95.9% / 95.7%) |
  | ≥ 45 min | 0.7%–7.7% (45 min 0.7%, 82 min 0%, 86 min 7.7%) |

  The 45-minute case: `prompt 255,662 / cached 1,664`, list price `$0.0383`
  against `$0.00092` for a normal turn in the same conversation — **41× more
  expensive**. The very next turn, 22 seconds later, was back at 99.8%: that
  one full prefill had re-warmed the cache.

  Keepalive is not worth it: holding a 255k prefix alive means sending a cache
  read every 10 minutes, billed at the cached rate forever, which costs more
  than the occasional full-price turn — and the TTL lives upstream anyway.

### What this proxy does about it

It **does not rewrite your prompts.** Content normalization would corrupt
meaning — replacing a date with a placeholder produces `"Today is \x00, please
help"`, and forwarding that is worse than a cache miss.

What it does instead:

1. **Stable session ids.** A prefix-chain fingerprint keeps the session id
   constant across turns and across model switches, so the upstream sees one
   continuous conversation.
2. **Diagnosis.** Every request is compared against the most similar previous
   request, and the first diverging message is reported.

### Reading the log

```
[CACHE] ok    rid=a1b2c3d4e5 sid=ses_872fed9467bc hit= 98.7% prompt=41373 cached=40832 msgs=4(2)  | cached grew -> prefix reused
[CACHE] idle  rid=0f1e2d3c4b sid=ses_d26edaaa4700 hit=  0.7% prompt=255662 cached=1664 msgs=485(-) | idle 45.0 min -> upstream cache expired (prev hit 249216, now 1664)
[CACHE] back  rid=9a8b7c6d5e sid=ses_d26edaaa4700 hit= 57.8% prompt=66183 cached=38272 msgs=3(359) | conversation rewound (359->3)
[CACHE] MISS! rid=1234567890 sid=ses_91c60860bc02 hit=  0.0% prompt=1476  cached=0     msgs=2(2)
               diverged@0 role=system 'Current time 20:15:33 ...' [sid changed] | cache went from N to 0 -> prefix broken
[CACHE] !!!! rid=1234567890 first message diverged: the entire prefix is void, this is the worst case
```

| Tag | Meaning |
|---|---|
| `init` | first turn or prompt ≤ 1k tokens — a miss is expected physics, not a bug |
| `ok` | cache reused |
| `back` | conversation rewound / history truncated: this turn is a **complete prefix** of the previous one, just shorter. The absolute cached count necessarily drops, but the prefix is intact, so it is not a miss — `analyze-cache` counts it separately |
| `compact` | client-side in-place compaction: the diverging message is a `compact-summary` block, so the history was replaced while the session id stayed the same. Bytes before the cut still hit (33.5k in both measured cases), the rest is recomputed. The content genuinely changed, so no key can help and it is not a bug — `analyze-cache` counts it separately |
| `idle` | idle expiry: the previous turn was tens of minutes ago (30-minute threshold), content and key are unchanged, no message in the prefix was edited, and the upstream simply dropped the cache. The gap comes from the live in-memory baseline when there is one, otherwise from looking the previous turn up in the database — without this class the turn gets filed as "first turn" or "prefix broken", drowning the real problems. Shown as `闲 45m` on the dashboard, `空闲min` in the CSV; `audit_cache_miss.py` counts it separately |
| `MISS!` | cache dropped or was broken — this is a real problem, with the culprit message |

---

---

## Logs and reports

### Two log modes: prod and debug

The default is **prod** — only the distilled conclusions: one `[CACHE]` line per
turn, plus warnings and errors. A week of uptime is still one file of a few
thousand lines, and `grep MISS!` tells you which turns went wrong.

Switch to **debug** when you need to know *which stage* is slow:

```bash
simple-llm-router --log-mode debug --log-file app.log
```

```
[REQ ] e1b3247918 gpt-x stream=1 msgs=2 chars=9734 mod=text sid=ses_650b327985cc63 match=0 caller=default prep=0.7ms
[UP  ] e1b3247918 status=200 hdr=1.7ms acq=0.0ms conn=reuse
[TIME] e1b3247918 prep=0.7 acq=0.0 hdr=1.7 ttft=1.8 gen=812.4 total=815.0ms | in=6410 cached=5760 out=142 decode=174.8tok/s
```

`[TIME]` splits a request into five stages, because "it took 8 seconds" cannot
be acted on:

| Stage | Meaning | What a large value implies |
|---|---|---|
| `prep` | read body, parse JSON, identify session, compare cache, serialize | serializing images/long text, or fingerprint comparison degrading |
| `acq` | take a connection from the pool | `conn=new` plus a large number = a TLS handshake on every request |
| `hdr` | handed to upstream → response headers arrive | upstream queuing or prefill — not your problem |
| `ttft` | → first token with content | a wide gap after `hdr` means upstream is dribbling |
| `gen` | `ttft` → end of stream | pure decode time, used to compute `decode` throughput |

When a connect-stage retry happened, `hdr` / `acq` on the `[UP ]` and `[TIME]`
lines are from the **last successful attempt** (timed from when that attempt
started), while `ttft` / `total` are timed from when the downstream request
arrived and **include retry time**. With one retry, `ttft` is larger than
`hdr + acq` by one failed attempt plus backoff/retry — `tries=N` tells you why.

A leading `~` on `decode` marks a **non-streaming** request: there is no real
first-token instant to measure, so the total duration is used as an
approximation and the number reads low (it includes upstream queuing). It does
not mean decoding stalled.

When the upstream fails before response headers (connect failure, header
timeout, connection reset), prod also leaves one `[ERR ]` line; a downstream
cancellation adds `[CANCEL]` in debug (recorded as `499`, not counted by the
breaker):

```
[ERR ] e1b3247918 upstream request failed conn=reuse acq=0.2ms total=252.0ms err=EOF
```

`conn=reuse` means an idle pooled connection was reused — an EOF while waiting
for headers usually means the gateway/peer silently closed that idle connection,
a completely different case from "the upstream process is down"; `conn=new`
means a fresh connection failed after being established; `conn=none` means no
connection was obtained at all (DNS / dial / TLS / proxy handshake), followed
by `stage=...`: `dial` direct TCP dial failed, `proxy_dial` cannot reach the
local proxy, `proxy_connect` the proxy CONNECT handshake failed, `proxy_socks`
SOCKS5 handshake failed, `tls` the TLS handshake to the target failed or was
dropped, `quic` the HTTP/3 (QUIC) handshake failed. When connect-stage retries
were exhausted the line also carries `tries=N` (`total=` is then the cumulative
time including retries).

The `[REQ ]` line can carry a trailing **session lineage** segment, but only
when the client actually sends those headers:

```
[REQ ] c4d553d66c gpt-x ... prep=0.1ms conv=8be26b2a par=aaaaaaaa agent=subagent cmp=1
```

| Field | Source | Meaning |
|---|---|---|
| `conv` | first 8 chars of `X-Conversation-ID` | the client's own conversation id |
| `par` | first 8 chars of `X-Parent-Conversation-ID` | only on subagent requests; points at the parent |
| `agent` | `X-Agent-Type` | agent type as labelled by the client |
| `cmp` | `1` when `X-Compaction` / `X-Context-Compacted` is present | this turn follows a compaction; the prefix is probably rewritten |

A native opencode client sends none of these, and then the line is
byte-identical to the old format. The fields are **read-only**: they never feed
session identification and are never forwarded upstream — they exist purely to
give "why did this turn miss the cache" one more hard signal.

### Rotation

```bash
simple-llm-router --log-file app.log --log-max-mb 8 --log-backups 3
```

At `8MB`, `app.log` becomes `app.log.1`, the old `.1` becomes `.2`, and the
oldest beyond that is deleted — total footprint around `8MB × 4`. This is a
long-lived process; without a ceiling the file grows until the disk is full, and
a full disk also blocks SQLite, which takes the whole proxy down.

- `--log-max-mb 0` disables the ceiling (not recommended for long runs)
- `--log-backups 0` keeps no archive and truncates the current file instead

Rotation and writes happen under the same lock, so concurrent streaming requests
never produce half-lines. The file is opened in append mode on startup — a
restart does **not** truncate it, because the pre-restart context is the most
valuable part.

### Offline report

```bash
simple-llm-router analyze-cache --hours 24
```

```
cache attribution · ./metrics.db · last 24h · 60 successful requests

  bucket                     turns    input tok    cached tok     hit
  first turn (normal)           21       38,412             0    0.0%
  hit                           33      902,110       900,320   99.8%
  prompt too short (normal)      4        1,205             0    0.0%
  cache broken (investigate)     2       70,570             0    0.0%
  total                         60    1,012,297       920,320   90.9%

  needs investigation:
    cache broken 2 turns, 70,570 tokens recomputed — the prefix was rewritten
      grep 'MISS!' cache.log — the line names the message where it diverged
```

`--csv out.csv` exports the per-turn detail.

`analyze-cache` reads only the database and answers "how bad, and in which
bucket". For "why", read the verdict line in the log — `[CACHE] MISS! ...
分叉@3 role=assistant '...'` points at the first message that no longer matches:

```bash
grep 'MISS!' cache.log | tail -20
```

Measured over 2026-12-10..12 (6,600 turns): misses are **1.7%** of the turns but
**21%** of the spend. By tokens it is 1.2% — a cache read costs about 1/25 of
list price, and misses cluster on large contexts (152k on average), so a 98% hit
rate does not mean the cost is already minimal.

The causes are lopsided too: the client rewriting images and reminders in the
middle of the history is over half, the upstream evicting its own cache a third,
and genuine "retry rebuilt the history" under 10%.

---

## Troubleshooting

Work down this table first; each row links to the detail below.

| Symptom | Likely cause | Fix |
|---|---|---|
| startup exits with code 1, `端口 ... 无法绑定` | port taken by another instance or program | [see below](#the-port-is-already-taken) |
| every request `401` | gate is on, password missing or wrong | send `Authorization: Bearer <password>` |
| every request `503`, mentions no key | pool is empty | set `UPSTREAM_API_KEY` (or `OPENCODE_API_KEY`) in `.env` |
| `503`, per-key reasons | every key is cooling, exhausted or invalid | read the reason; wait or add a key |
| cache hit rate stuck at 0% | volatile text at the start of the prompt | [Prompt caching](#prompt-caching) |
| dashboard loads intermittently | two instances on one port (fixed in this version) | stop one instance |
| LAN client cannot connect | OS firewall prompt was declined | allow the port in the firewall |
| models list empty | startup sync skipped or upstream unreachable | check `--no-sync`, `UPSTREAM_BASE_URL` / `UPSTREAM_PROXY` |
| generic upstream returns 400 about an unknown header | `x-opencode-session` still sent | set `UPSTREAM_PROVIDER=generic` |
| upstream times out while local networking is fine | upstream needs a proxy | set `UPSTREAM_PROXY`, or use `--no-upstream-proxy` to check whether the proxy is the problem |

### The port is already taken

Startup probes the port with an exclusive socket first. If it is occupied the
process **exits immediately (code 1)** and writes the holder's identity to both
the console and the log file — not a bare `address already in use` for you to
decode:

```
[proxy] 启动失败: 端口 127.0.0.1:45104 无法绑定 (...)
[proxy] 端口 45104 上已经有一个本程序的实例在运行
[proxy]   数据库 /home/me/simple-llm-router/metrics.db
[proxy]   会话数 1
[proxy]   PID      28820
[proxy]   实例名   prod
[proxy]   实例目录 /home/me/svc/opencode-proxy
[proxy]   数据库   /home/me/svc/opencode-proxy/metrics.db
[proxy]   PID      28820
[proxy]   进程     simple-llm-router
[proxy]   路径     /home/me/bin/simple-llm-router
[proxy]   启动于   2026-12-10 21:25:11
[proxy]   命令行   simple-llm-router --dir /home/me/svc/opencode-proxy --port 45104
[proxy]   结束它   kill -9 28820
[proxy] 处理: 先结束上面那个实例再启动; 或在另一个目录用另一个端口起一个新实例
```

Deliberate choices here:

- **It tells its own apart from strangers.** If `/health` answers and looks like
  this proxy, the report says so and shows the database and session count that
  instance is using. The right move then is to stop the old instance —
  switching ports would leave two instances writing two different databases, and
  the dashboard would look like it lost half its history.
- **It prints a command, not a bare PID.** Knowing `28820` still leaves you to
  run `tasklist | findstr` to learn what it is. So process name, executable
  path, start time and command line all come out at once, followed by a command
  you can paste.
- **Failures are logged too.** A service started at logon has no console; the
  log file is the only place to confirm what happened. The failure block lands
  on disk headed by `===== 启动失败 port=45104 =====`.
- **Two instances may not share a port.** The proxy explicitly disables
  `allow_reuse_address`. On Windows `SO_REUSEADDR` means the opposite of what it
  means on Linux: it lets **two processes bind the same port**, with connections
  handed out at random. That produced a dashboard that loaded intermittently and
  was very hard to attribute. Now the conflict surfaces at startup.

---

---

## Performance

Start with the conclusion: **the proxy is not the bottleneck, and does not need
to be.** On a real workload (48 requests, 1.14M prompt tokens) the upstream TTFT
p50 was **1812 ms** while the proxy's own per-request overhead was **0.03 ms** —
99.97% of its life is spent waiting on the network.

The proxy's own overhead is in microseconds. The real cost is the shape of the
thing, and that shape is a deliberate choice:

| Dimension | What this version does | What it buys |
|---|---|---|
| Distribution | one executable | no runtime to install, no virtualenv, no dependency conflicts |
| Startup | ~15 ms | cheap enough to autostart and restart freely |
| Concurrency | goroutines | signature hashing never blocks forwarding; concurrent requests don't queue |
| Failure surface | statically linked, no runtime | won't break because something in the environment got upgraded |
| Cross-platform artifacts | binaries for three platforms (see release) | download and run |

The optimizations that actually mattered are all here:

| Problem | Fix |
|---|---|
| 370 ms TLS handshake per request | connection reuse (`http.Transport`, keyed by `host:port`) |
| dashboard polling cut write throughput by 81% | split reads and writes: SQLite WAL + dedicated read-only connections |
| signature rebuild (100 msgs / 458 KB) took 19 ms | incremental cache + bucketing, now sub-millisecond |
| two commits per request | WAL + `synchronous=NORMAL` (no per-commit fsync); ~2.6k insert+finish pairs per second measured |

Benchmarks are native Go benchmarks:

```bash
go test -bench . -benchmem ./internal/store ./internal/session
```

For end-to-end load, start the fake upstream and point any HTTP load tool at the
proxy — it costs nothing:

```bash
simple-llm-router mock --addr 127.0.0.1:45999 &
simple-llm-router --dir ./bench --port 45104 --no-sync &
hey -n 200 -c 20 -m POST -T application/json \
  -d '{"model":"m","messages":[{"role":"user","content":"hi"}]}' \
  http://127.0.0.1:45104/v1/chat/completions
```

---

---

## Security

- **Upstream keys never leave the server side.** They are read from the
  environment (`.env`) and sent only to the upstream. Clients cannot supply one,
  and nothing the client sends is ever forwarded as an upstream key.
- **Keys are never stored.** Only `sha256(key)[:8]` reaches the database, for
  per-caller grouping and for the key state table. Even a leaked `metrics.db`
  exposes no credentials — the dashboard only ever sees a masked form
  (`oc_sk_…a1b2`).
- **`.env` is git-ignored.** So are `*.db` and `*.log`. Do not commit them.
- **Binds to `127.0.0.1` by default.** Nothing on your network can reach it. If
  you change `--host` to `0.0.0.0`, you are exposing an endpoint that spends
  money — set `--access-key` (or `PROXY_ACCESS_KEYS`) first. The proxy warns at
  startup when a key pool is configured, the bind address is not loopback, and
  the gate is off.
- **Access gating is off by default.** Intentional for a localhost tool, and it
  means upgrading does not change behaviour. When the gate is on, the password
  is compared locally with `hmac.compare_digest` and is never forwarded upstream.
- **The gate is not a full auth system.** It is a shared-secret whitelist, not
  per-user accounts: no expiry, no rate limiting, no lockout, and plaintext
  comparison against a list you maintain by hand. For a public deployment, put a
  real authenticating reverse proxy in front and keep this on loopback.
- If a key ever leaks, revoke it at OpenCode. Treat any key in git history as
  compromised even after deletion.

---

---

## Limitations

- **Same-protocol forwarding only.** The proxy handles three endpoint protocols:
  OpenAI Chat Completions, OpenAI Responses and Anthropic Messages.
  `UPSTREAM_BASE_URL` and each `*_URL` can point at any upstream providing the
  matching endpoint, but bodies are not rewritten and protocols are not converted.
  `x-opencode-session` is decided by `auto`, see
  [Upstream providers and network proxy](#upstream-providers-and-network-proxy).
  The model catalog and cost accounting still follow OpenCode's shape — other
  vendors may not return the same `usage` breakdown.
- **Streaming is assumed.** Non-streaming works, but `usage` may be absent from
  some upstream responses; the proxy injects `stream_options.include_usage` for
  streaming requests so token counts are always available.
- **No tool-call rewriting.** Messages are forwarded byte-for-byte. If a model
  doesn't support a feature, the proxy won't fake it.
- **Single process.** No clustering. It handles dozens of concurrent streams
  comfortably; it is not built for hundreds of clients.
- **Cost figures are estimates.** They come from upstream `usage` fields. Use
  your OpenCode billing page as the source of truth.

---

---

## Upstream providers and network proxy

### Generic and legacy names

`UPSTREAM_*` is the recommended spelling; `OPENCODE_*` names remain as aliases
for existing setups. When both are set, **the generic name wins**. Set only the
old names and behaviour is exactly as before the upgrade.

| Purpose | Generic name | Legacy name |
|---|---|---|
| Main base URL | `UPSTREAM_BASE_URL` | — |
| Chat full URL | `UPSTREAM_CHAT_URL` | `UPSTREAM_URL` (previous name), `OPENCODE_UPSTREAM` |
| Model catalog | `UPSTREAM_MODELS_URL` | `OPENCODE_UPSTREAM_MODELS` |
| Responses endpoint | `UPSTREAM_RESPONSES_URL` | `OPENCODE_UPSTREAM_RESPONSES` |
| Messages endpoint | `UPSTREAM_MESSAGES_URL` | `OPENCODE_UPSTREAM_MESSAGES` |
| Google v1beta root | `UPSTREAM_GOOGLE_URL` | `OPENCODE_UPSTREAM_GOOGLE` |
| Single key | `UPSTREAM_API_KEY` | `OPENCODE_API_KEY` |
| Multiple keys | `UPSTREAM_API_KEYS` | `OPENCODE_API_KEYS` |
| Rotation mode | `UPSTREAM_KEY_MODE` | `OPENCODE_KEY_MODE` |

One `UPSTREAM_BASE_URL` is enough: the program composes all five endpoints from
a provider-specific template. A full URL for one protocol wins over composition;
the two styles can be mixed and only the written protocol is overridden. Include
the version segment (such as `/v1`) in the base:

| Endpoint | `provider=generic` | `provider=opencode` |
|---|---|---|
| chat | `<base>/chat/completions` | `<base>/openai/v1/chat/completions` |
| responses | `<base>/responses` | `<base>/openai/v1/responses` |
| messages | `<base>/messages` | `<base>/anthropic/v1/messages` |
| google | `<base>` (write base up to `/v1beta`; `/v1` becomes `/v1beta`) | `<base>/google/v1beta` |
| models | `<base>/models` | `<base>/v1/models` |

The default base is `https://opencode.ai/inference/go`, which composes exactly
the previous URLs. `auto` picks the OpenCode template for host `opencode.ai` or
a path containing `/inference/go` (trailing slash optional); host `commandcode.ai`
(or a subdomain) selects `commandcode` (same templates as `generic`; write the
base up to `/provider/v1`, e.g. `https://api.commandcode.ai/provider/v1`). Detection
is host-only — `/provider/v1` is not unique to Command Code; custom relays must
set `UPSTREAM_PROVIDER=commandcode`. `--upstream-provider` overrides both the
template and the session-header policy. Use `UPSTREAM_CHAT_URL`,
`UPSTREAM_RESPONSES_URL`, `UPSTREAM_MESSAGES_URL`, `UPSTREAM_GOOGLE_URL` (the
v1beta root such as `.../google/v1beta`) or `UPSTREAM_MODELS_URL` when an endpoint
lives on a different host (and don't point that protocol's clients at it if none
exists). `UPSTREAM_CHAT_URL` also works without a base, in which case the
siblings follow the legacy derivation. Priority: **explicit `*_URL` > base
composition**; for one protocol, a generic name beats a legacy one.

The aliases `UPSTREAM_URL` and `OPENCODE_UPSTREAM` still mean a **full chat URL**
and keep their old derivation rules — their paths are never rewritten. Feeding a
full chat URL into `UPSTREAM_BASE_URL` strips the endpoint part and prints a
notice in the startup banner.

### When the session header is sent

The header name and its on/off switch both follow the provider. The value is
always the same locally derived, per-conversation stable sid (unchanged across
turns and across key-retry attempts):

| provider | Session header | Notes |
|---|---|---|
| `opencode` | `x-opencode-session` | decides both whether OpenCode serves the request and how the cache prefix is named; required |
| `commandcode` | `CommandCode-Session-Id` | Command Code Provider API (`/v1/chat/completions`, `/v1/responses`, `/v1/messages`); starting 2026-12-23 23:59 UTC, GOAT / Pro / Max requests without it fail with `400 session_id_required` (not charged) |
| `generic` | none | most services ignore it, stricter ones reject unknown headers with a 400 |

`UPSTREAM_PROVIDER` (default `auto`) and `UPSTREAM_SEND_SESSION_HEADER`
(default `auto`) combine like this:

| Configuration | Result |
|---|---|
| `auto` and host is `opencode.ai` or path has `/inference/go` | `provider=opencode`, sends `x-opencode-session` |
| `auto` and host is `commandcode.ai` (or a subdomain) | `provider=commandcode`, sends `CommandCode-Session-Id` |
| `auto` and only the legacy `OPENCODE_UPSTREAM` is set | `provider=opencode`, header sent (upgrade compatibility) |
| `auto` with any other address | `provider=generic`, header skipped |
| `UPSTREAM_PROVIDER=opencode/commandcode/generic` | overrides detection |
| `UPSTREAM_SEND_SESSION_HEADER=1/0` | final say at the environment level |

CLI `--session-header` / `--no-session-header` beat the environment and apply to
the active provider's session header (for `generic`, forcing it still sends
`x-opencode-session` for backwards compatibility). Note that with `generic`,
upstream caching is no longer keyed by session — hit rates drop unless that
upstream caches by content (the Messages protocol already does, via
`cache_control` breakpoints).

### How the proxy is applied

`UPSTREAM_PROXY` affects only HTTP requests sent upstream: chat, responses,
messages, count_tokens and model-catalog sync. The local listener, `/health`
and the port-occupancy probe never go through it.

```
UPSTREAM_PROXY=http://127.0.0.1:7890          # HTTP CONNECT
UPSTREAM_PROXY=https://proxy.example:443      # HTTPS proxy (TLS to the proxy first)
UPSTREAM_PROXY=socks5://127.0.0.1:7890        # SOCKS5, remote DNS
UPSTREAM_PROXY=http://user:pass@host:port     # with credentials
UPSTREAM_PROXY_ENABLED=0                      # temporarily off, URL kept
```

A bare `127.0.0.1:7890` / `localhost:7890` gets `http://` prepended
automatically; values that still cannot be parsed, schemes outside
`http/https/socks5/socks5h`, or ports outside 1~65535 now produce a startup
warning and are treated as "not configured" instead of silently falling back.

- HTTP proxies use `CONNECT` first, with `Host` and TLS SNI still pointing at
  the real target, so virtual-host routing stays correct; HTTPS proxies perform
  a TLS handshake with the proxy itself before sending `CONNECT`.
- SOCKS5 uses a minimal built-in RFC 1928 implementation (no-auth / user-pass,
  ATYP 1/3/4). No PySocks — the project stays dependency-free. Both `socks5://`
  and `socks5h://` resolve domains remotely.
- Connection pooling still works; a tunnel survives connection reuse.
- System `HTTP_PROXY` / `HTTPS_PROXY` are deliberately **not** inherited — CI
  runners and sandboxes often set their own, and silently routing upstream
  traffic there is worse than failing loudly.
- `--upstream-proxy` overrides the environment; `--no-upstream-proxy` forces a
  direct connection.

The startup banner prints the effective provider, proxy and stability settings:

```
[proxy] 提供商   generic  会话头=不发
[proxy] 上游     https://api.example.com/v1/chat/completions
[proxy] 上游代理 http://127.0.0.1:7890
[proxy] 超时     建连 15s / 首字 65s / 流内 35s
[proxy] 连接     池空闲 90s · TCP keepalive 开 · 建连重试 2 次 · 上游协议 HTTP/2 关 (HTTP/1.1 连接池)
[proxy] 熔断     5 次连续失败 -> 快速失败 15s
```

### Timeouts are split by phase

There used to be one 600-second socket timeout, which on a weak link means
"stuck means wait ten minutes". It is now three stages, each configurable:

| Phase | Variable | Default | From → to |
|---|---|---|---|
| connect | `UPSTREAM_TIMEOUT_CONNECT` | 15s | connect: DNS + TCP + proxy handshake + TLS |
| ttft | `UPSTREAM_TIMEOUT_TTFT` | 65s | body sent → response headers (includes upload time) |
| idle | `UPSTREAM_TIMEOUT_IDLE` | 35s | gap between two streamed chunks |

- `idle` relies on the socket's per-`recv` timeout: it means "no new bytes for
  this long", not "the whole stream took too long" — an upstream that keeps
  emitting will never trip it.
- A timeout returns `504` with `upstream <phase> timeout` in the body, and the
  metrics count `connect / ttft / idle / body` separately.
- A non-streaming body timeout is counted as `body`, and the connection is
  **not returned to the pool** — a half-read connection cannot be safely reused.
- Model catalog requests (`GET /v1/models` and the startup sync) use these two
  stages too: `connect` for establishing, `ttft` for waiting on the response.
  This used to be a hard-coded 30 seconds, so a DNS stall blocked the request
  for the full 30s before falling back to the cache.

### Connection keepalive and the pool

- Connections enable `SO_KEEPALIVE`: Linux uses `TCP_KEEPIDLE` / `TCP_KEEPINTVL`
  / `TCP_KEEPCNT`, macOS uses `TCP_KEEPALIVE`, Windows uses
  `SIO_KEEPALIVE_VALS` (60s idle, 10s interval, 3 probes by default). Disable
  with `UPSTREAM_TCP_KEEPALIVE=0`.
- Idle pool connections are dropped after `UPSTREAM_POOL_IDLE_SECONDS`
  (default 90); at most `UPSTREAM_POOL_MAX_IDLE` (default 64) are kept.
- Keepalive only covers "a middlebox silently dropped the connection". A peer
  that closed cleanly is still handled by the one-shot retry on a fresh
  connection after a send failure.
- Connections are reused, but **handshakes are not free**. `net/http.Transport`
  ships with no client session cache, so every new connection performs a full
  handshake (two round trips on TLS 1.3). This sets
  `tls.NewLRUClientSessionCache`: 1.3 resumes via PSK, 1.2 via session tickets,
  so even the first connection after the pool empties costs one round trip.
  Measured on the same gateway: full handshake 0.5–5.9 s against a 0.6 s TTFB —
  on a bad link the handshake is the part worth saving.

### Connect-stage retry (request not yet sent)

When a request fails before a usable connection is obtained (`conn=none`:
cannot reach the local proxy, the proxy CONNECT handshake failed, or the TLS
handshake to the target was dropped), not a single request byte has left this
host. The client then retries on a fresh connection — the upstream never saw
the request, so nothing can be generated or billed twice.

- Default: 2 retries (up to 3 connection attempts). Configure with
  `UPSTREAM_CONN_RETRIES` (`0` disables) or `--conn-retries`.
- **Only** `conn=none` failures that are neither timeouts nor downstream
  cancellations are retried. Anything failing after a connection was obtained
  (`conn=new` / `conn=reuse` EOF while waiting for headers, `ttft` timeouts,
  ...) is never retried — the request may already have been processed upstream.
- Timeouts are not retried: a whole timeout budget has already elapsed, and
  another round would only keep the client waiting longer.
- A successful retry looks like a normal success to the caller and does not
  count against the breaker; the `[UP ]` line gains a trailing `tries=N`, and
  the pool metric `retries` is incremented. If retries are exhausted the
  `[ERR ]` line carries `tries=N` and the cumulative elapsed time.
- A downstream-imposed deadline expiring on the request context (not an
  upstream timeout) is treated like a downstream cancellation: no retry, no
  timeout counter, no failure, `stage=canceled`.
- **Metric definitions** (easy to mix up):
  - `requests` counts **attempts** (every retry included), `retries` is the
    number of retries, so logical requests = `requests - retries`.
  - `failures` is counted per **request**: only a request that fails after all
    retries are exhausted adds 1; a retry that succeeds is not a failure (it
    shows up only in `retries`). Downstream cancellation / deadline expiry is
    not counted.
  - `failure_rate = failures / (requests - retries)` — final failed requests
    over logical requests, matching the ratio on the dashboard.
  - The breaker counts **per request**: a request that exhausts its retries
    adds one breaker failure, same as the pool's `failures`, while `requests`
    gains the retry attempts. Do not compare `breaker.fails` against
    `requests` directly.

### HTTP/2 (off by default)

By default the gateway only speaks HTTP/1.1: one request per connection at a
time, with the connection pool carrying concurrency. Setting `UPSTREAM_HTTP2=1`
or `--http2` negotiates `h2` with the upstream (or its CDN edge) via ALPN, so
concurrent requests to the same upstream **share one TLS connection**
(multiplexing; when in-flight streams exceed the upstream's
`MAX_CONCURRENT_STREAMS` limit, Transport opens an extra connection by itself).

- **Still works behind a proxy layer.** Clash 7890's `HTTP CONNECT` (and SOCKS5
  tunnels) only relays TCP bytes and does not terminate TLS; the TLS handshake,
  ALPN and HTTP/2 frames are negotiated end-to-end between the gateway and the
  upstream. Covered by `TestHTTP2ThroughHTTPConnectProxy` and live probes.
- **HTTP/3 (QUIC) is not usable.** It runs over UDP and cannot traverse a
  `CONNECT` tunnel; Go's standard library does not support h3 either. An
  upstream `alt-svc: h3` advertisement is ignored.
- **Weak-network trade-off: head-of-line blocking concentrates.** h2 puts all
  concurrent streams to one host on a single TCP connection; packet loss or
  jitter anywhere along that path (including proxy node to upstream) stalls
  every stream sharing it. HTTP/1.1 gives each request its own connection, so a
  slow request does not hurt others. With a flaky proxy node multiplexing is
  not necessarily faster than the pool — hence an opt-in switch that stays off
  by default.
- **Large requests bypass to a dedicated HTTP/1.1 pool.** With h2 on, requests
  whose **body reaches the threshold** are routed to a separate HTTP/1.1
  connection pool instead of sharing the h2 connection: this avoids both
  shared-TCP head-of-line blocking and a huge upload exhausting the
  connection-level flow-control window and stalling concurrent small requests.
  Other small requests keep using h2 multiplexing. Image-bearing requests are
  judged by the same total body size — they no longer bypass unconditionally
  (small image requests stay on h2). Threshold:
  `UPSTREAM_HTTP2_LARGE_MB` (default 3.5MB, `--http2-large-mb`; `0` disables
  size-based bypass, everything stays on h2). The h1 transport uses its own TLS session
  cache so it never resumes a session negotiated with h2 ALPN. Covered by
  `TestHTTP2HeavyRequestsUseDedicatedH1` /
  `TestHTTP2LargeThresholdZeroDisablesSizeBypass`.
- **Reconnects after the connection is cut.** Node switches or idle tunnel
  reclaim kill the current h2 connection; the next request dials a fresh one
  (`TestHTTP2ReconnectsAfterConnectionLost`). Note that a stream whose request
  bytes were already sent and that is waiting for a response is not retried
  (same as HTTP/1.1, to avoid duplicate generation/billing); h2 only retries
  replayable requests at the stream level.
- **Timeout and watchdog semantics are unchanged.** `ResponseHeaderTimeout`
  (TTFT) is forwarded by `Transport` to the bundled h2 implementation; timeouts
  still classify as `ttft`, stage `response`. The idle watchdog applies per h2
  stream; downstream cancellation still records `stage=canceled` and counts
  neither failure nor timeout (`TestHTTP2ResponseHeaderTimeoutEnforced` /
  `TestHTTP2StreamIdleTimeoutEnforced` / `TestHTTP2DownstreamCancelNotCounted`).
- **Pool metric definitions.** `created` / `reused` are per request ("first
  request to use a given h2 connection" vs "not"): only one request per new
  connection is `created`; every later stream on it is `reused`, so one expects
  `reuse_rate` to rise noticeably.
- **Connect-stage retries still apply.** A failure before a usable h2
  connection exists (proxy CONNECT handshake / TLS failure) is still retried on
  a fresh connection per `UPSTREAM_CONN_RETRIES`
  (`TestHTTP2RetriesConnStageFailure`).
- **Idle keepalive ping and write timeout (optional, off by default).**
  Interactive sessions often pause for minutes between turns; once the idle
  pool reaper fires (default 90s) the connection is closed and the first request
  after the pause has to redo the proxy CONNECT + TLS handshake (0.5-5.9s on a
  weak link, longer than TTFB).
  - `UPSTREAM_HTTP2_PING_SECONDS=40` (`--http2-ping`): when an h2 connection has
    received no frame for 40s, the h2 implementation sends a PING frame — a
    protocol frame, not an HTTP request, so it consumes no quota;
    `UPSTREAM_HTTP2_PING_TIMEOUT_SECONDS` (default 15, `--http2-ping-timeout`)
    closes the connection if no ACK arrives in time, and the next request dials
    a fresh one. Pair it with a longer `UPSTREAM_POOL_IDLE_SECONDS` (e.g.
    300-600) to keep one tunnel across thinking pauses and to notice a silently
    dead tunnel early (instead of hitting TTFT timeout on the next request).
    0 = off (default).
  - `UPSTREAM_HTTP2_WRITE_TIMEOUT_SECONDS=30` (`--http2-write-timeout`): closes
    the connection when no bytes can be written for 30s, bounding half-dead
    tunnels during request body upload. 0 = off (default).
  - Both apply only to HTTP/2 and require `UPSTREAM_HTTP2=1`; the startup
    banner shows `HTTP/2 开 (多路复用 · ≥3.5MB 走独立 h1 · ping 40s/15s · 写超时 30s)`.
  - Note the upstream/CDN edge (Cloudflare) may GOAWAY idle connections first;
    the actual useful lifetime is environment-specific. Either way, dead
    connections are detected by the ping or rebuilt on the next request without
    affecting correctness.

> Suggested rollout: enable the switch on one machine first and compare
> (concurrency, TTFB percentiles, failure rate, behaviour when the proxy node
> flaps); only consider making it the default if it clearly wins.

### HTTP/3 (QUIC, off by default, direct connections only)

Setting `UPSTREAM_HTTP3=1` or `--http3` makes the gateway talk HTTP/3 (QUIC,
UDP 443) to the upstream via [quic-go](https://github.com/quic-go/quic-go)'s
`http3.Transport`. When HTTP/3 is in effect the HTTP/2 switch and tuning
options are ignored; connection reuse, TTFT timeout, stream idle watchdog and
downstream-cancel accounting carry over unchanged (`http3_test.go` covers
them).

- **Direct connections only; ignored when an upstream proxy is configured.**
  QUIC runs over UDP while Clash / HTTP CONNECT / SOCKS5 tunnels only carry
  TCP. If `UPSTREAM_HTTP3=1` and an upstream proxy is enabled, startup logs a
  warning and ignores HTTP/3, staying on HTTP/2 or HTTP/1.1 (the service still
  starts). Use `--no-upstream-proxy` or leave `UPSTREAM_PROXY` unset, as in the
  cloud-host direct deployment.
- **Upstream endpoints must be `https://`.** QUIC only carries HTTPS; if any
  endpoint (chat / responses / messages / models) uses `http://`, startup logs
  a warning and ignores HTTP/3, falling back to HTTP/2 or HTTP/1.1 instead of
  failing every request later with an unsupported-scheme error.
- **Confirm UDP 443 works before enabling.** If a firewall drops QUIC, every
  request fails in the connect stage with `stage=quic`; probe first or validate
  on a temporary instance before switching production.
- **Why it helps.** Concurrent streams to the same upstream share one QUIC
  connection; QUIC loss recovery is per stream, so there is no single-TCP
  head-of-line blocking as with HTTP/2 over TCP. The QUIC layer sends a PING
  every 10s to keep the connection alive (protocol level, no upstream quota),
  so thinking pauses do not force a new handshake.
- **No automatic fallback.** With `UPSTREAM_HTTP3=1` and no proxy, all upstream
  requests use h3; if QUIC is unavailable there is no fallback to h2/h1 — set
  `UPSTREAM_HTTP3` back to `0` (or remove it) and restart to roll back.
- **Same pool metric definitions as HTTP/2.** The first request records
  `created`, later streams on the same QUIC connection record `reused`; `acq`
  is the time from starting the request until a usable QUIC connection exists.
  A cold-start burst also records exactly one `created`: the other requests
  that waited on the same handshake are counted as `reused` (decided by
  whether the request actually started the QUIC dial).
- **Timeouts and retries.**
  - The connect (QUIC handshake) timeout uses `UPSTREAM_TIMEOUT_CONNECT`
    (`quic.Config.HandshakeIdleTimeout`); failures classify as `connect`, stage
    `quic`, and timeouts are not retried (same as h1/h2).
  - The response-header timeout uses `UPSTREAM_TIMEOUT_TTFT` via a wrapper, and
    its timer **starts only after the QUIC connection is obtained** (handshake
    done), matching h1/h2 `ResponseHeaderTimeout` so a slow handshake does not
    eat into the TTFT budget: on timeout the stream is cancelled and classified
    as `ttft`, stage `response`; the timer stops as soon as headers arrive, so
    streaming reads are not affected.
  - Stream idle watchdog and downstream-cancel accounting behave exactly as in
    h1/h2.
- **HTTP/2-only options do not apply.** `UPSTREAM_HTTP2_PING_*` and
  `UPSTREAM_HTTP2_WRITE_TIMEOUT_SECONDS` configure only the h2 transport; h3
  relies on QUIC's own keepalive and flow control.
- **No 0-RTT.** To avoid replaying non-idempotent chat requests, QUIC 0-RTT is
  left disabled; every fresh handshake is a full 1-RTT.

### Upstream circuit breaker

One breaker per upstream `host:port`: the protocols share one when they
land on the same gateway, and the model catalog endpoint joins in too — same
`host:port` as chat means the same breaker, a different host gets its own.

```
closed --N consecutive failures--> open --cooldown M seconds--> half_open
        ^                                                        |
        +------------------ probe succeeds -----------------------+
                              (probe fails -> open again)
```

- Counted as failure: connect/read errors, timeouts, upstream `502 / 503 / 504`.
- Not counted: `401 / 402 / 403 / 429` — those belong to keys, and the key pool
  handles them. One rate-limited key does not mean the upstream is down.
- Also not counted: **downstream cancellation / disconnect** (client abort,
  recorded as `499`) — the upstream never answered, so there is no evidence it
  is down. If the cancelled request was the half-open probe, only the probe slot
  is released; neither success nor failure is recorded.
- While open, requests are **not sent at all**: the proxy answers `503` with
  `Retry-After` and records a 503 row, visible in the panel.
- The model catalog answers **straight from the local cache** while open
  (`200` with the cached list, no 503 row) — listing is free and the cache is
  already there; an empty cache yields an empty list rather than an error.
- `UPSTREAM_BREAKER_THRESHOLD=0` disables the breaker.

### Pool metrics

`/api/summary`'s `pool` field (also a chip in the panel header) and `/health`:

| Field | Meaning |
|---|---|
| `requests` | upstream requests sent (retries included) |
| `reused` / `created` | reused vs. new connections |
| `reuse_rate` | `reused / requests`; far below 1 means pooling is not helping |
| `failures` / `failure_rate` | upstream requests that ultimately failed (per request; a successful retry is not a failure) and their ratio `failures/(requests-retries)` |
| `retries` | how many retries happened (`requests` includes retries; logical requests = `requests - retries`) |
| `timeouts` | `{connect, ttft, idle, body}` counters |
| `breaker` | `{state, fails, open_left, opened}` |

Diagnose a weak link in this order: `reuse_rate` (is every request doing a TLS
handshake?), then which `timeouts` bucket grows (slow to connect vs. upstream
silent), then `breaker`.

---

## CLI and environment

```
simple-llm-router [options]
simple-llm-router autostart install|status|uninstall [options]
simple-llm-router analyze-cache [--hours N] [--csv out.csv]
simple-llm-router mock [--addr 127.0.0.1:45999]
simple-llm-router version

  --dir PATH            instance directory (.env / metrics.db / .instance.json)
                                                  (default: cwd, env PROXY_DIR)
  --name NAME           instance name shown in the banner and dashboard
                                                  (default: directory name, env PROXY_NAME)
  --port N              listen port               (default 45104, env PORT)
  --auto-port           walk upward when the port is busy
  --auto-port-span N    how many ports to try     (default 20)
  --force               skip the "another instance owns this dir" check
  --host ADDR           bind address              (default 127.0.0.1, env HOST;
                                                  0.0.0.0 = reachable on the LAN)
  --db PATH             SQLite path               (default <dir>/metrics.db)
  --log-file PATH       cache diagnostics log     (default: console only)
  --session-mode MODE   conv | prefix | first-user | off
                                                  (default conv, env PROXY_SESSION_MODE)
                        how the cache namespace is keyed: conv = the client's
                        X-Conversation-ID (pure function: restarts and content
                        rewrites keep the key, falls back to prefix without the
                        header); prefix = longest message-fingerprint prefix
                        (legacy); first-user = first three messages; off = new
                        key every request
  --max-sessions N      fingerprint ring size     (default 1024)
  --no-strip            do not normalize volatile text in fingerprints
  --no-sync             skip the model catalogue at startup
  --api-keys KEY        server-side upstream key, repeatable; "[LABEL=]KEY[|WEIGHT]"
                        (WEIGHT is the balance weight, |0 disables; overrides UPSTREAM_API_KEYS)
  --key-mode MODE       serial | balance          (default serial, env UPSTREAM_KEY_MODE;
                        balance = session stickiness + weighted sharing)
  --upstream-provider   auto | opencode | commandcode | generic (default auto)
                        auto infers from the address; also picks the path
                        template and the session header name
                        (opencode: x-opencode-session; commandcode: CommandCode-Session-Id)
  --session-header      always send the active provider's session header
  --no-session-header   never send a session header
  --upstream-proxy URL  http://host:port or socks5://host:port
                        (overrides UPSTREAM_PROXY; upstream traffic only)
  --no-upstream-proxy   disable the upstream proxy
  --timeout-connect SEC connect timeout (default 15, incl. DNS/TCP/proxy/TLS)
  --timeout-ttft SEC    request sent -> response headers (default 65)
  --timeout-idle SEC    max gap between two streamed chunks (default 35)
  --pool-idle SEC       idle connection reaping (default 90)
  --no-keepalive        disable TCP keepalive on upstream connections
  --breaker-threshold N consecutive failures before tripping (default 5; 0 = off)
  --breaker-open SEC    fast-fail duration once tripped (default 15)
  --conn-retries N      retries on connect-stage failures (request not sent) (default 2; 0 = off)
  --http2               enable HTTP/2 multiplexing to the upstream (default off; concurrent requests share one TLS connection)
  --http2-ping SEC      send a PING when an HTTP/2 connection is idle this many seconds (default 0 = off)
  --http2-ping-timeout SEC  timeout waiting for the PING ACK (default 15; closes the connection)
  --http2-write-timeout SEC timeout when no bytes can be written to an HTTP/2 connection (default 0 = off)
  --http2-large-mb MB   bodies >= MB use a dedicated HTTP/1.1 connection (default 3.5; 0 = off)
  --http3               use HTTP/3 (QUIC) to the upstream (direct connections only; ignored when a proxy is set; overrides --http2)
  --access-key KEY      enable downstream access control (repeatable)
  --admin-key KEY       dashboard /api/* admin key, keep it separate (repeatable)
  --max-request-mb N    max request body size in MB (default 64)
  --retention-days N    request-row retention in days (default 90; 0 = keep forever)
  --public              force access control off, overriding PROXY_ACCESS_KEYS
  --log-mode MODE       prod | debug             (default prod)
  --log-max-mb N        per-file log size limit in MB (default 8, 0 = unlimited)
  --log-backups N       rotation depth           (default 3, 0 = truncate)
  --debug               same as --log-mode debug
  --version             print the version

Go's `flag` package accepts both `-port` and `--port`.
```

| Variable | Meaning |
|---|---|
| `OPENCODE_API_KEY` | single upstream key |
| `OPENCODE_API_KEYS` | multi-key list, `label=key` optional |
| `OPENCODE_KEY_MODE` | `serial` / `balance` |
| `PROXY_ACCESS_KEYS` | downstream `/v1/*` access passwords, comma or newline separated |
| `PROXY_ADMIN_KEYS` | dashboard `/api/*` admin passwords (falls back to access keys if unset) |
| `PROXY_MAX_REQUEST_MB` | max request body size in MB, default 64, range 1..1024 |
| `PROXY_RETENTION_DAYS` | request-row retention in days, default 90, `0` = keep forever |
| `PORT`, `HOST` | listen port and bind address |
| `PROXY_DIR`, `PROXY_NAME` | instance directory and name (same as `--dir` / `--name`) |
| `PROXY_AUTO_PORT`, `PROXY_AUTO_PORT_SPAN` | same as `--auto-port` / `--auto-port-span` |
| `PROXY_NO_DOTENV` | when set, `.env` is not read (test isolation) |
| `METRICS_DB` | SQLite path |
| `PROXY_LOG`, `PROXY_LOG_MODE` | log file and `prod` / `debug` |
| `PROXY_SESSION_MODE` | same as `--session-mode`, default `conv` |
| `UPSTREAM_BASE_URL` | generic upstream base (recommended); endpoints are composed |
| `UPSTREAM_CHAT_URL` | explicit chat URL, wins over base composition |
| `UPSTREAM_MODELS_URL` | override the model catalog address |
| `UPSTREAM_RESPONSES_URL`, `UPSTREAM_MESSAGES_URL` | generic Responses / Messages targets |
| `UPSTREAM_PROVIDER` | `auto` / `opencode` / `generic`, default `auto` |
| `UPSTREAM_SEND_SESSION_HEADER` | `auto` / `1` / `0`, default `auto` |
| `UPSTREAM_PROXY` | upstream proxy URL, `http://` or `socks5://` |
| `UPSTREAM_PROXY_ENABLED` | `0` disables the proxy without deleting its URL |
| `UPSTREAM_API_KEY`, `UPSTREAM_API_KEYS`, `UPSTREAM_KEY_MODE` | generic key configuration |
| `UPSTREAM_TIMEOUT_CONNECT` / `UPSTREAM_TIMEOUT_TTFT` / `UPSTREAM_TIMEOUT_IDLE` | three timeouts in seconds, default 15 / 65 / 35 |
| `UPSTREAM_POOL_IDLE_SECONDS`, `UPSTREAM_POOL_MAX_IDLE` | idle recycle time and idle capacity |
| `UPSTREAM_TCP_KEEPALIVE` | `0` disables TCP keepalive, on by default |
| `UPSTREAM_BREAKER_THRESHOLD`, `UPSTREAM_BREAKER_OPEN_SECONDS` | breaker threshold and cooldown; `0` disables |
| `UPSTREAM_CONN_RETRIES` | retries on connect-stage failures (request not sent), default 2, `0` disables |
| `UPSTREAM_HTTP2` | enable HTTP/2 multiplexing to the upstream, off by default (HTTP/1.1 only); `1` enables, same as `--http2` |
| `UPSTREAM_HTTP2_PING_SECONDS` | send a PING when an HTTP/2 connection is idle this many seconds, default 0 (off); needs `UPSTREAM_HTTP2=1` |
| `UPSTREAM_HTTP2_PING_TIMEOUT_SECONDS` | seconds to wait for the PING ACK, default 15; closes the connection on timeout |
| `UPSTREAM_HTTP2_WRITE_TIMEOUT_SECONDS` | seconds without write progress before closing an HTTP/2 connection, default 0 (off); needs `UPSTREAM_HTTP2=1` |
| `UPSTREAM_HTTP2_LARGE_MB` | requests whose body (images included, judged by total size) reaches this MB go over a dedicated HTTP/1.1 connection instead of the shared h2 connection; default 3.5, `0` = off; needs `UPSTREAM_HTTP2=1` |
| `UPSTREAM_HTTP3` | use HTTP/3 (QUIC) to the upstream, off by default; direct connections only and endpoints must be `https://` (warns and ignores when an upstream proxy is set or an endpoint uses `http://`); overrides HTTP2 options; same as `--http3` |
| `UPSTREAM_URL` | previous full-chat-URL alias; ignored when `UPSTREAM_BASE_URL` is set |
| `OPENCODE_UPSTREAM`, `OPENCODE_UPSTREAM_MODELS`, other `OPENCODE_*` | legacy names, still honoured; generic names win on conflict |

At least one upstream key is required for `/v1` to work — clients cannot supply
one.

---

---

## Development and testing

### Test without spending quota

Ships a fake upstream: native endpoints for all four protocols, streaming and
non-streaming, with injectable delays and failures.

```bash
# fake upstream (900 cached tokens, 7 output tokens)
simple-llm-router mock --addr 127.0.0.1:45999

# slow first byte / slow chunks / upstream-wide 503
simple-llm-router mock --ttft-delay 2s
simple-llm-router mock --chunk-delay 300ms
simple-llm-router mock --status 503

# point the proxy at it (costs nothing)
UPSTREAM_BASE_URL=http://127.0.0.1:45999/v1 \
UPSTREAM_PROVIDER=generic UPSTREAM_API_KEY=dummy \
simple-llm-router --dir ./dev --port 8792 --no-sync --log-file dev.log
```

The fake upstream also records every request it receives (path, model, stream
flag, `Authorization`, `x-opencode-session`), so "what headers does the proxy
actually send" is an assertion in the test suite rather than a packet capture.

### The tests are Go tests, not shell scripts

```bash
go test ./...                 # everything, including end-to-end (runs the real binary)
go test -short ./...          # skip end-to-end
go test -race ./internal/...  # race detector (needs cgo and a C compiler)
go vet ./...
gofmt -l .                    # must print nothing
```

| Package | What it asserts |
|---|---|
| `internal/config` | endpoint derivation (base templates / explicit overrides / legacy variables), provider inference, session-header switch, `.env` parsing (`export`, quotes, `#` inside values), token splitting, proxy URL parsing, timeout floors |
| `internal/keypool` | serial order, rendezvous stickiness and minimal disruption when a key disappears, eviction state machine (`402`/`429`/`401`/5xx), backoff that cannot overflow, state persistence, no plaintext leakage |
| `internal/session` | signature stability and discrimination, volatile-text normalization, prefix mode reusing a session on append and switching on rewrite, conv mode as a pure function of the header, **recovering a session after a restart from stored digests**, projecting all four protocols into chat shape (tool loops included), compaction detection |
| `internal/cachediag` | the five verdicts — first turn, append, divergence point, rewind, client compaction, idle expiry — plus "a short gap with hits collapsing must alert rather than blame the TTL" |
| `internal/usage` | usage mapping for all four protocols (Anthropic's `input+read+creation`, Gemini's `usageMetadata` / interactions), first-content detection (`response.created` is not first content), tail usage scan, error extraction, request shape |
| `internal/store` | begin/finish accounting, `in_flight` cleanup, first-turn labelled once, both throughput figures, pagination and filters, CSV with BOM, whole-table key-state writes, prefix digest round-trip, `mark_stale` |
| `internal/upstream` | **SOCKS5 and HTTP CONNECT handshakes** (auth included, plus rejection paths), direct fallback, stream idle timeout, breaker lifecycle (closed→open→half_open→closed), connection-reuse metrics |
| `internal/server` | all four protocols, chunk-by-chunk streaming, `stream_options.include_usage` injection, count_tokens never recorded, Google v1beta (`x-goog-api-key` / `?key=` auth, `alt=sse`, interactions, path-traversal guard, transparent-endpoint auth, upstream auth header by host), the auth matrix (a token is never sent upstream), key retry with reassigned ownership, breaker fast-fail, idle timeout as `504`, **client disconnect as `499`**, catalogue fallback, `X-Total-Count` |
| `e2e` | builds the real binary: **two directories, two ports, two independent databases, refusing a second instance in one directory, `--auto-port` walking upward** |

The end-to-end test builds its own binary, starts processes on random ports,
polls `/health` (never a fixed sleep), and kills them in cleanup — nothing is left
behind on CI.

> Why these tests earn their keep: most of them encode a real incident. "A client
> disconnect must be recorded as 499" is one — on Windows the error arrives as a
> connection abort, and without an explicit branch it is filed as the upstream's
> 200, so "the user cancelled" counts as a success and corrupts the success rate,
> token counts and cost. Another is "parse `/proc/<pid>/stat` from after the last
> `)`" — a space inside the comm field shifts every subsequent field by one.

## Contributing

Issues and PRs welcome. If you're changing the cache logic, please include a
benchmark or a log excerpt showing before/after — this codebase has a habit of
"obvious optimizations" that turn out to be wrong.

### What CI does, and what it publishes

**`ci.yml` — tests only, publishes nothing.** Runs on every push and PR:

| Step | Checks |
|---|---|
| `gofmt -l .` | formatting is uniform (output must be empty) |
| `go vet ./...` | static analysis |
| `go test ./...` | the whole suite, end-to-end included |
| `go test -race ./internal/...` | race detector, Linux leg only (Windows needs extra toolchain for it) |
| cross-compile | `windows/amd64`, `linux/amd64`, `linux/arm64`, `darwin/amd64`, `darwin/arm64` all build |

The matrix covers Ubuntu and Windows. There is deliberately **no macOS test
runner**: hosted macOS minutes are billed at 10× and the queue frequently fails to
allocate one, producing a red X that says nothing about the code. The macOS
*binaries* are still produced by cross-compilation — if a platform-specific code
path ended up in the wrong file, that build fails.

**`release.yml` — publishes, on tags only.** Push `v1.2.3` and it re-runs the
tests, then attaches **compiled binaries** to a GitHub Release:

```
simple-llm-router-v1.2.3-windows-amd64.zip
simple-llm-router-v1.2.3-linux-amd64.tar.gz
simple-llm-router-v1.2.3-linux-arm64.tar.gz
simple-llm-router-v1.2.3-darwin-amd64.tar.gz
simple-llm-router-v1.2.3-darwin-arm64.tar.gz
SHA256SUMS.txt
```

**The build artifact is the product**: `CGO_ENABLED=0`, SQLite implemented in
pure Go, no runtime dependency — no extra packer, no signing chain, no
per-platform build matrix. Each archive carries the binary,
the README, `.env.example` and the start scripts.

---

