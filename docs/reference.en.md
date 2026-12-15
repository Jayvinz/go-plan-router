# Reference

[简体中文](reference.md) · **English**

Details moved out of the [README](../README.en.md) to keep it readable: the full
key-pool and deployment rules, how the prefix cache works and how to read its
log, the long troubleshooting notes, performance numbers, security notes, the
complete CLI, and how the test suite is built.

The short version — install it, connect a client, read the dashboard — is in the
[README](../README.en.md).

## Contents

- [The three protocols, side by side](protocols.en.md) — chat / responses / messages differences
- [How the header is attached](#how-the-header-is-attached)
- [Upstream API keys](#upstream-api-keys)
- [Deployment: port, bind, access](#deployment-port-bind-access)
- [Prompt caching](#prompt-caching)
- [Logs and reports](#logs-and-reports)
- [Troubleshooting](#troubleshooting)
- [Performance](#performance)
- [Security](#security)
- [Limitations](#limitations)
- [CLI and environment](#cli-and-environment)
- [Development and testing](#development-and-testing)
- [Contributing](#contributing)

---

## How the header is attached

Every outgoing header is assembled from scratch, and the session id is derived
locally:

```python
headers = {
    "Authorization": f"Bearer {up_key}",
    "Content-Type": "application/json",
    "Accept": ("text/event-stream, application/json"
               if stream else "application/json"),
    "Accept-Encoding": "identity",
    "User-Agent": "workbuddy-local-bridge/4.1",
    "x-opencode-session": sid,
}
```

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
   upstream. The incoming request is read for three things only: `Authorization`
   for the gate, `Content-Type` and `Content-Length` to validate and read the
   body.

The remaining headers are fixed rather than forwarded — `Accept` states SSE
explicitly so the upstream does not answer with a buffered JSON body that has to
be drained first, and `User-Agent` is pinned so the upstream sees one stable
client identity no matter which SDK is in use.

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
python3 proxy.py --api-keys main=oc_sk_aaaa --api-keys backup=oc_sk_bbbb \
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
prefix changed, and the hit count collapsed by more than 90%. The gap comes from
one of two places:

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
python3 proxy.py --port 45104 --host 127.0.0.1     # flags
PORT=45104 HOST=127.0.0.1 python3 proxy.py         # environment (or .env)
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
[proxy] 监听     http://192.168.5.13:45104   (v5 / sqlite)
[proxy] 绑定     0.0.0.0:45104 (对外可访问)
```

### Access control

Because every request spends *your* credit, anyone who can reach the port is
spending it. If the proxy listens on anything other than localhost
(`--host 0.0.0.0`), turn on the gate:

```bash
python3 proxy.py --access-key my-secret-token
# or, equivalently:
PROXY_ACCESS_KEYS=my-secret-token python3 proxy.py
```

Now every client must send `Authorization: Bearer my-secret-token`. Multiple
tokens are allowed — comma or newline separated, `--access-key` may be repeated.
A wrong or missing token gets `401`, and the message says which.

The password is compared locally with `hmac.compare_digest` and is **never
forwarded upstream**. That is precisely why it must not double as an upstream
key: a header with two meanings eventually gets sent to the wrong place.

Which surfaces are protected:

| Path | Gated |
|---|---|
| `/v1/chat/completions` | yes |
| `/v1/responses` | yes — one gate, all three protocols |
| `/v1/messages` | yes |
| `/v1/messages/count_tokens` | yes |
| `/v1/models` | yes — otherwise the cached model list leaks |
| `/api/*` (dashboard data) | yes |
| `/` (dashboard page) | no — static HTML, and the browser needs to load it before it can prompt for a password |
| `/health` | no — liveness probe for reverse proxies and monitors |

The three generation endpoints (`chat/completions`, `responses`, `messages`)
each forward only to their **own** protocol upstream; the proxy never translates
between protocols, and `count_tokens` follows the messages target. Switching
protocol is the client's job — see "Same-protocol forwarding only" in the README.

Open the dashboard once as `http://127.0.0.1:45104/?key=my-secret-token`; it
stores the token in `localStorage` and strips it from the address bar.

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

`scripts/autostart.py install --host 0.0.0.0` goes further and **refuses to
install** unless `PROXY_ACCESS_KEYS` is in `.env` — it will not leave behind a
service that only becomes exposed at the next logon.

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
[CACHE] ok    sid=ses_872fed9467bc hit= 98.7% prompt=41373 cached=40832 msgs=4(2)  | cached grew -> prefix reused
[CACHE] idle  sid=ses_d26edaaa4700 hit=  0.7% prompt=255662 cached=1664 msgs=485(-) | idle 45.0 min -> upstream cache expired (prev hit 249216, now 1664)
[CACHE] back  sid=ses_d26edaaa4700 hit= 57.8% prompt=66183 cached=38272 msgs=3(359) | conversation rewound (359->3)
[CACHE] MISS! sid=ses_91c60860bc02 hit=  0.0% prompt=1476  cached=0     msgs=2(2)
               diverged@0 role=system 'Current time 20:15:33 ...' [sid changed] | cache went from N to 0 -> prefix broken
[CACHE] !!!! first message diverged: the entire prefix is void, this is the worst case
```

| Tag | Meaning |
|---|---|
| `init` | first turn or prompt ≤ 1k tokens — a miss is expected physics, not a bug |
| `ok` | cache reused |
| `back` | conversation rewound / history truncated: this turn is a **complete prefix** of the previous one, just shorter. The absolute cached count necessarily drops, but the prefix is intact, so it is not a miss — `audit_cache_miss.py` counts it separately |
| `compact` | client-side in-place compaction: the diverging message is a `compact-summary` block, so the history was replaced while the session id stayed the same. Bytes before the cut still hit (33.5k in both measured cases), the rest is recomputed. The content genuinely changed, so no key can help and it is not a bug — `audit_cache_miss.py` counts it separately |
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
python3 proxy.py --log-mode debug --log-file app.log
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

A leading `~` on `decode` marks a **non-streaming** request: there is no real
first-token instant to measure, so the total duration is used as an
approximation and the number reads low (it includes upstream queuing). It does
not mean decoding stalled.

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
python3 proxy.py --log-file app.log --log-max-mb 8 --log-backups 3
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
python3 analyze_cache.py --hours 24
```

```
window: last 24h    samples: 60 requests
prompt total 1,012,297   cached 920,320   hit rate 90.9%

Go spend $0.012852
without cache would be $0.066786  saved $0.053934 (81%)

[REAL ISSUE] cache broken (previous turn had hits, this turn zero):
  times  turns  hit   prompt  sid
  1      3      26%   4,428   ses_91c60860bc02481e547a
  look for: time/random id/username in the system prompt, or middleware
            rewriting history between turns.
```

`--csv out.csv` exports the details.

`analyze_cache.py` reads only the database and answers "how bad". For "why" you
need the verdict line from the log — `audit_cache_miss.py` joins both and ranks
the wasted tokens and spend by cause:

```bash
python3 scripts/audit_cache_miss.py --days 2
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
[proxy]   数据库 /home/me/opencode-go-proxy/metrics.db
[proxy]   会话数 1
[proxy]   PID      28820
[proxy]   进程     python.exe
[proxy]   路径     C:\Users\me\miniforge3\python.exe
[proxy]   启动于   2026-12-10 21:25:11
[proxy]   命令行   "python.exe" proxy.py --port 45104 --log-file cache.log
[proxy]   结束它   taskkill /PID 28820 /F
[proxy] 处理: 先结束上面那个实例再启动; 或换端口 --port 45105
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

This is a single-threaded-ish `ThreadingHTTPServer` in pure Python, and that is
deliberate — it is not the bottleneck. Measured on a real workload (48 requests,
1.14M prompt tokens):

| Metric | Value |
|---|---|
| Proxy CPU time over 10.6 min | 1.91 s (~0.3%) |
| Proxy overhead per request | **0.03 ms** |
| Upstream TTFT (p50) | 1812 ms |
| Memory | 48 MB |

The proxy spends 99.97% of its life waiting on the network. Rewriting it in Go
or Rust would change 1812 ms into 1811.97 ms.

What *was* worth optimizing, and was:

| Problem | Before | After |
|---|---|---|
| commit-per-request (fsync) | 5,318 op/s | 32,948 op/s |
| dashboard polling impact on writes | **−81%** | **−0.1%** |
| signature rebuild (100 msgs / 458 KB) | 19 ms | 0.23 ms |
| TLS handshake | 370 ms/req | 0 (connection pool) |

Run `python3 bench.py` for component benchmarks, `bench_live.py` for
end-to-end. Both are self-contained.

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
| Single key | `UPSTREAM_API_KEY` | `OPENCODE_API_KEY` |
| Multiple keys | `UPSTREAM_API_KEYS` | `OPENCODE_API_KEYS` |
| Rotation mode | `UPSTREAM_KEY_MODE` | `OPENCODE_KEY_MODE` |

One `UPSTREAM_BASE_URL` is enough: the program composes all four endpoints from
a provider-specific template. A full URL for one protocol wins over composition;
the two styles can be mixed and only the written protocol is overridden. Include
the version segment (such as `/v1`) in the base:

| Endpoint | `provider=generic` | `provider=opencode` |
|---|---|---|
| chat | `<base>/chat/completions` | `<base>/openai/v1/chat/completions` |
| responses | `<base>/responses` | `<base>/openai/v1/responses` |
| messages | `<base>/messages` | `<base>/anthropic/v1/messages` |
| models | `<base>/models` | `<base>/v1/models` |

The default base is `https://opencode.ai/inference/go`, which composes exactly
the previous URLs. `auto` picks the OpenCode template for host `opencode.ai` or
a path containing `/inference/go` (trailing slash optional); `--upstream-provider` overrides both the
template and the session-header policy. Use `UPSTREAM_CHAT_URL`,
`UPSTREAM_RESPONSES_URL`, `UPSTREAM_MESSAGES_URL` or `UPSTREAM_MODELS_URL` when
an endpoint lives on a different host (and don't point Messages clients at it
if none exists). `UPSTREAM_CHAT_URL` also works without a base, in which case the
siblings follow the legacy derivation. Priority: **explicit `*_URL` > base
composition**; for one protocol, a generic name beats a legacy one.

The aliases `UPSTREAM_URL` and `OPENCODE_UPSTREAM` still mean a **full chat URL**
and keep their old derivation rules — their paths are never rewritten. Feeding a
full chat URL into `UPSTREAM_BASE_URL` strips the endpoint part and prints a
notice in the startup banner.

### When the session header is sent

`x-opencode-session` decides both whether OpenCode serves the request and how
the cache prefix is named. OpenCode needs it; generic services either ignore
it or, in stricter implementations, reject it with a 400.

`UPSTREAM_PROVIDER` (default `auto`) and `UPSTREAM_SEND_SESSION_HEADER`
(default `auto`) combine like this:

| Configuration | Result |
|---|---|
| `auto` and host is `opencode.ai` or path has `/inference/go` | `provider=opencode`, header sent |
| `auto` and only the legacy `OPENCODE_UPSTREAM` is set | `provider=opencode`, header sent (upgrade compatibility) |
| `auto` with any other address | `provider=generic`, header skipped |
| `UPSTREAM_PROVIDER=opencode/generic` | overrides detection |
| `UPSTREAM_SEND_SESSION_HEADER=1/0` | final say at the environment level |

CLI `--session-header` / `--no-session-header` beat the environment. Note that
with `generic`, upstream caching is no longer keyed by session — hit rates drop
unless that upstream caches by content (the Messages protocol already does, via
`cache_control` breakpoints).

### How the proxy is applied

`UPSTREAM_PROXY` affects only HTTP requests sent upstream: chat, responses,
messages, count_tokens and model-catalog sync. The local listener, `/health`
and the port-occupancy probe never go through it.

```
UPSTREAM_PROXY=http://127.0.0.1:7890          # HTTP CONNECT
UPSTREAM_PROXY=socks5://127.0.0.1:7890        # SOCKS5, remote DNS
UPSTREAM_PROXY=http://user:pass@host:port     # with credentials
UPSTREAM_PROXY_ENABLED=0                      # temporarily off, URL kept
```

- HTTP proxies use the standard library's `set_tunnel()`: `CONNECT` first, with
  `Host` and TLS SNI still pointing at the real target, so virtual-host routing
  stays correct.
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
[proxy] 连接     池空闲 90s · TCP keepalive 开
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

### Upstream circuit breaker

One breaker per upstream `host:port`: the three protocols share one when they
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
| `failures` / `failure_rate` | upstream-layer failures (network / timeout / `502`-`504`) and their ratio |
| `retries` | how many retries happened |
| `timeouts` | `{connect, ttft, idle, body}` counters |
| `breaker` | `{state, fails, open_left, opened}` |

Diagnose a weak link in this order: `reuse_rate` (is every request doing a TLS
handshake?), then which `timeouts` bucket grows (slow to connect vs. upstream
silent), then `breaker`.

---

## CLI and environment

```
python proxy.py [options]

  --port N              listen port                    (default 45104, env PORT)
  --host ADDR           bind address                   (default 127.0.0.1,
                                                         env HOST; 0.0.0.0 = LAN)
  --db PATH             SQLite path                    (default ./metrics.db)
  --log-file PATH       cache diagnosis log            (default: console only)
  --session-mode MODE   conv | prefix | first-user | off  (default conv,
                                                         env PROXY_SESSION_MODE)
                        How the cache namespace is keyed: conv = the client's
                        X-Conversation-ID (a pure function, so restarts and
                        history edits keep the key; falls back to prefix when
                        the header is absent); prefix = longest message
                        fingerprint prefix (old behaviour); first-user = first
                        three messages; off = a new key every time
  --max-sessions N      fingerprint ring size          (default 1024)
  --no-strip            don't normalize volatile text in fingerprints
  --no-sync             skip model catalog sync at startup
  --api-keys KEY        server upstream key, repeatable; "[LABEL=]KEY"
                        (overrides UPSTREAM_API_KEYS)
  --key-mode MODE       serial | balance               (default serial,
                                                         env UPSTREAM_KEY_MODE)
  --upstream-provider   auto | opencode | generic       (default auto)
                        auto infers the provider; also selects the base URL
                        template and the session-header policy
  --session-header      force sending x-opencode-session
  --no-session-header   force skipping x-opencode-session
  --upstream-proxy URL  http://host:port or socks5://host:port
                        (overrides UPSTREAM_PROXY, upstream traffic only)
  --no-upstream-proxy   disable the upstream proxy
  --timeout-connect SEC connect timeout (default 15; DNS/TCP/proxy/TLS)
  --timeout-ttft SEC    request sent -> response headers (default 65)
  --timeout-idle SEC    max gap between streamed chunks (default 35)
  --pool-idle SEC       idle connection recycle time (default 90)
  --no-keepalive        disable TCP keepalive on upstream connections
  --breaker-threshold N consecutive failures before opening (default 5; 0 = off)
  --breaker-open SEC    how long the breaker stays open (default 15)
  --access-key KEY      gate the proxy behind an access password (repeatable)
  --public              force the access gate off, overriding PROXY_ACCESS_KEYS
  --log-mode MODE       prod | debug                   (default prod)
  --log-max-mb N        max size per log file, in MB   (default 8, 0 = no limit)
  --log-backups N       rotated copies to keep         (default 3, 0 = truncate)
  --debug               same as --log-mode debug
```

| Variable | Meaning |
|---|---|
| `OPENCODE_API_KEY` | single upstream key |
| `OPENCODE_API_KEYS` | multi-key list, `label=key` optional |
| `OPENCODE_KEY_MODE` | `serial` / `balance` |
| `PROXY_ACCESS_KEYS` | access passwords, comma or newline separated |
| `PORT`, `HOST` | listen port and bind address |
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
| `UPSTREAM_URL` | previous full-chat-URL alias; ignored when `UPSTREAM_BASE_URL` is set |
| `OPENCODE_UPSTREAM`, `OPENCODE_UPSTREAM_MODELS`, other `OPENCODE_*` | legacy names, still honoured; generic names win on conflict |

At least one upstream key is required for `/v1` to work — clients cannot supply
one.

---

---

## Development and testing

### Test without spending quota

Two mock upstreams are included:

```bash
# plain mock, echoes a fixed reply
python3 mock_upstream.py --port 8899

# cache-aware mock: simulates prefix-block cache semantics
python3 mock_cache_upstream.py --port 8899

# point the proxy at it
OPENCODE_API_KEY=dummy \
OPENCODE_UPSTREAM=http://127.0.0.1:8899/v1/chat/completions \
OPENCODE_UPSTREAM_MODELS=http://127.0.0.1:8899/v1/models \
python3 proxy.py --port 8792 --db ./test.db --no-sync --log-file test.log
```

Use this to verify the diagnosis logic, or to develop without touching your real
account.

### The CI checks, runnable locally

CI runs these on Linux and Windows. You can run any of them yourself — none need
a key or network access:

| Script | Asserts |
|---|---|
| `ci_stdlib_only.py` | no third-party import anywhere |
| `ci_e2e_cache.py` | starts both mocks, asserts the second call reports cached tokens |
| `ci_access_key.py` | gating matrix; the outgoing `Authorization` is the pool key, never a password |
| `ci_key_pool.py` | serial order, session-sticky balancing, eviction, persistence, filtering |
| `ci_logging.py` | log levels, rotation caps, line atomicity under concurrency |
| `ci_port_busy.py` | a second start exits 1 and names the process holding the port |
| `ci_cache_diag.py` | no false `MISS!` on a shared prefix; no inflated throughput from a near-zero `gen` |
| `ci_speed_metric.py` | decode and end-to-end definitions never get mixed |
| `ci_money_format.py` | fixed-point costs; a paid request never renders as `0` |
| `ci_autostart.py` | generated systemd unit / launchd plist / `.vbs` is well-formed |
| `ci_dotenv.py` | `.env` loading lives inside `proxy.py`, not only the shell scripts |
| `ci_upstream_proxy.py` | generic upstream config, HTTP/SOCKS5 proxy path, session-header switch (built-in fake upstream and proxies) |
| `ci_upstream_resilience.py` | split timeouts (ttft/idle), SO_KEEPALIVE, breaker opening and recovery, pool metric fields, model-catalog ttft timeout and breaker fallback, breaker wiring per `host:port`, py3.8 `socket.timeout` compatibility |
| `ci_pagination.py` | request-list pagination: no overlapping pages, `X-Total-Count` matches the filters, out-of-range offset, `hours` actually applies, pager controls present |
| `ci_gbk_stdout.py` | unencodable output on a GBK console does not kill the process (Windows only) |

`ci_e2e_cache.py` starts the mock and the proxy itself, waits for the health
endpoint instead of sleeping a fixed amount, and tears both down on the way out.
It exits non-zero if the second call doesn't report cached tokens.

> Python 3.8 support is load-bearing, not aspirational. Annotations like
> `dict[str, int]` raise `TypeError` at function-definition time on 3.8, so every
> file that uses them carries `from __future__ import annotations`. CI fails on a
> missing one rather than leaving it for a 3.8 user to discover. The 3.8 leg is
> pinned to `ubuntu-22.04`, since newer Ubuntu runners no longer ship that
> interpreter.

---

---

## Contributing

Issues and PRs welcome. If you're changing the cache logic, please include a
benchmark or a log excerpt showing before/after — this codebase has a habit of
"obvious optimizations" that turn out to be wrong.

### What CI does, and what it publishes

**`ci.yml` — tests only, publishes nothing.** Runs on every push and PR across
Linux (Ubuntu 22.04 + latest) and Windows, on Python 3.8 and 3.12:

| Step | Checks |
|---|---|
| Syntax | everything compiles |
| PEP 585 annotations | deferred via `from __future__ import annotations`, or 3.8 breaks at import |
| Test suite | the twelve scripts in [the table above](#the-ci-checks-runnable-locally) |
| Shell scripts | `bash -n scripts/start.sh` parses |

There is deliberately **no macOS runner**. Hosted macOS minutes are billed at
10× and the queue frequently fails to allocate one, so the job sits pending and
then gets cancelled — a red X that says nothing about the code. Nothing here is
macOS-specific enough to justify that: the Python is portable, and the shell
scripts are syntax-checked.

**`release.yml` — publishes, on tags only.** Push `v1.2.3` and it re-runs the
test suite, then attaches three archives to a GitHub Release:

```
opencode-go-proxy-v1.2.3-linux.tar.gz
opencode-go-proxy-v1.2.3-macos.tar.gz
opencode-go-proxy-v1.2.3-windows.zip
SHA256SUMS.txt
```

**These are source packages, not compiled binaries.** That is a deliberate
choice. The project has zero dependencies, so a PyInstaller/Nuitka build would
add a per-platform build matrix, a Windows code-signing requirement to avoid
SmartScreen warnings, and a slower download — to produce something that behaves
identically to `git clone`. The OS-specific archives exist only so you get the
right line endings (`start.sh` needs LF) and start script.

If you would rather have a single-file executable, `pyinstaller --onefile
proxy.py` works; it is just not what this repo ships.

---
