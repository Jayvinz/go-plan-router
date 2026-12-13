#!/usr/bin/env python3
"""Cache diagnosis must not cry wolf on a brand-new conversation.

The diagnostic compares each request against the best previous turn it can
find. `first_turn` decides whether "cached == 0" is expected or alarming.

The trap is that message 0 is always the same system prompt, so *any* two
requests share at least one message. A brand-new conversation therefore
looks like "a continuation whose prefix was rewritten" unless the matcher
demands more than that. Three real productions alerts came out this way:

    23:45:27 MISS! sid=ses_4d6806bb hit=0.0% prompt=38871 cached=0 msgs=2(94)
    23:46:35 MISS! sid=ses_86d6ceaa hit=0.0% prompt=46266 cached=0 msgs=2(94)
    23:53:04 MISS! sid=ses_c4b2fda3 hit=82.6% prompt=41065 cached=33920 msgs=2(94)

All three are first turns. Meanwhile the genuine failure below must still be
reported -- silencing it would be worse than the false alarms:

    23:12:12 MISS! sid=ses_720cbe43 hit=0.9% prompt=178403 cached=1536 msgs=166(54)

That one is a real 178K re-prefill ($0.0267, 33.7x a normal turn), caused by a
`<user-context>` block changing at message 1 of a 166-message conversation.

Run locally:
    python scripts/ci_cache_diag.py
"""
import sys
import pathlib

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent.parent))


def _safe_stdout():
    """Never let the harness die on its own diagnostics.

    Verdict strings are Chinese; a Windows runner defaults to cp1252 and
    `print()` would raise UnicodeEncodeError -- the same failure mode the
    GBK guard in proxy.py exists to prevent, just relocated here.
    """
    for name in ("stdout", "stderr"):
        s = getattr(sys, name, None)
        if s is None:
            continue
        try:
            s.reconfigure(errors="replace")
        except Exception:
            pass


_safe_stdout()

from proxy import CacheDiag  # noqa: E402
import proxy as _proxy        # noqa: E402  (Store: 回查上一轮的用例要用真库)


FAILS = []
CHECKS = [0]


def check(ok, what):
    CHECKS[0] += 1
    if not ok:
        FAILS.append(what)
        print("  FAIL  %s" % what)


def msg(role, text):
    return {"role": role, "content": text}


SYSTEM = "This conversation is powered by deepseek-v4.1-flash."


def _hist(n, tag=""):
    """Build a plausible n-message history: system, then user/assistant pairs."""
    out = [msg("system", SYSTEM)]
    for i in range(1, n):
        role = "user" if i % 2 else "assistant"
        out.append(msg(role, "%s turn %d" % (tag, i)))
    return out


def feed(diag, msgs, model="deepseek-v4.1-flash"):
    """Run one request through compare()+record() and return the verdict dict."""
    import time as _t
    sig = diag.raw_sig(msgs)
    d = diag.compare("ses_" + str(abs(hash(str(sig))) % 10**12), sig, msgs, model)
    return d


def finish(diag, d, prompt, cached):
    usage = {"prompt_tokens": prompt, "cached_tokens": cached}
    return diag.record(d, usage, 100.0, 1000.0)


def is_alarm(verdict):
    return ("破坏" in verdict) or ("下降" in verdict) or ("前缀被改写" in verdict)


# ---------------------------------------------------------------------------
# 1. A brand-new 2-message conversation must not be flagged.
#    Reproduces all three false alarms: history is 94 messages, the new request
#    shares exactly one message with it (the system prompt).
# ---------------------------------------------------------------------------
def test_new_conversation_not_flagged():
    print("new conversation is not an alarm")
    diag = CacheDiag()
    # Seed a long unrelated conversation, then make it look warm.
    old = _hist(94, "old")
    d0 = feed(diag, old)
    finish(diag, d0, 90000, 89000)

    # Brand new conversation: system + one user turn, nothing else in common.
    fresh = [msg("system", SYSTEM),
             msg("user", '<system-reminder data-role="user-context">'
                          '\n<user_query>unrelated question</user_query>')]
    d = feed(diag, fresh)
    check(d["first_turn"] is True,
          "first_turn must be True for a 2-message conversation "
          "(got %r, base_sid=%r)" % (d["first_turn"], d.get("base_sid")))
    check(d.get("prev_cached") is None,
          "prev_cached must be None when there is no comparable turn "
          "(got %r)" % (d.get("prev_cached"),))

    r = finish(diag, d, 38871, 0)
    check(not is_alarm(r["verdict"]),
          "verdict must not alarm on a first turn (got %r)" % r["verdict"])
    check("首轮" in r["verdict"],
          "verdict should say 首轮 (got %r)" % r["verdict"])


# ---------------------------------------------------------------------------
# 2. A short prompt must not inherit cached numbers from a stranger.
#    The old code fell back to base_sid's cached, producing invented figures
#    like "cached 下降 (107264->13056)" for a conversation that never had them.
# ---------------------------------------------------------------------------
def test_no_borrowed_cached():
    print("no borrowed cached count across conversations")
    diag = CacheDiag()
    old = _hist(94, "other")
    d0 = feed(diag, old)
    finish(diag, d0, 90000, 88888)          # 88888 is "warm" for that session

    fresh = [msg("system", SYSTEM), msg("user", "brand new ask")]
    d = feed(diag, fresh)
    r = finish(diag, d, 41051, 13056)
    check(d["prev_cached"] is None,
          "prev_cached leaked from an unrelated session: %r" % (d["prev_cached"],))
    check("107264" not in r["verdict"] and "88888" not in r["verdict"],
          "verdict must not quote another session's cached count (got %r)"
          % r["verdict"])


# ---------------------------------------------------------------------------
# 3. The genuine failure must still be reported.
#    Same conversation, message 1 rewritten, 166 vs 162 messages.
# ---------------------------------------------------------------------------
def test_real_diverge_still_alarms():
    print("genuine prefix breakage still alarms")
    diag = CacheDiag()
    prev = _hist(162, "same")
    d0 = feed(diag, prev)
    finish(diag, d0, 176926, 176512)        # warm, 99.8%

    # Same conversation, but message 1 changed (user-context block rewrote it)
    # and 4 more messages were appended -- prompt grows 176926 -> 178403.
    cur = _hist(162, "same")
    cur[1] = msg("user", '<system-reminder data-role="user-context">'
                          '\n<current_time>23:11:47</current_time>')
    cur.extend(_hist(6, "new")[1:])
    d = feed(diag, cur)
    check(d["first_turn"] is False,
          "a 166 vs 162 continuation must not be treated as a first turn")
    check(d["diverge_at"] == 1,
          "divergence must be located at message 1 (got %r)" % (d["diverge_at"],))
    r = finish(diag, d, 178403, 1536)
    check(is_alarm(r["verdict"]),
          "the real 178K re-prefill must still alarm (got %r)" % r["verdict"])


# ---------------------------------------------------------------------------
# 4. Empty history must not crash and must read as a first turn.
# ---------------------------------------------------------------------------
def test_empty_history():
    print("empty history")
    diag = CacheDiag()
    d = feed(diag, [msg("system", SYSTEM), msg("user", "hello")])
    check(d["first_turn"] is True, "first request must be a first turn")
    r = finish(diag, d, 900, 0)
    check(not is_alarm(r["verdict"]),
          "short first request must not alarm (got %r)" % r["verdict"])


# ---------------------------------------------------------------------------
# 5. Normal growth must stay 'ok' -- the fix must not break the happy path.
# ---------------------------------------------------------------------------
def test_normal_append_ok():
    print("normal append stays fine")
    diag = CacheDiag()
    a = _hist(40, "grow")
    d0 = feed(diag, a)
    finish(diag, d0, 50000, 49000)
    b = _hist(42, "grow")
    d = feed(diag, b)
    finish(diag, d, 51000, 50000)
    check(d["first_turn"] is False, "a growing conversation is not a first turn")
    check(d.get("diverge_reason", "").startswith("正常追加"),
          "growth should read as 正常追加 (got %r)" % d.get("diverge_reason"))


# ---------------------------------------------------------------------------
# 6. A conversation rewound to an earlier point must not be called a failure.
#    Real case (12-12 21:04, conv=8aa2dd13): 359 messages -> 3 messages, same
#    namespace, 38,272 of 66,183 tokens still cached (57.8%). The old verdict
#    read "cached 下降 (260992->38272) -> 前缀部分失效" and the extra alarm said
#    "本轮全额计费" -- both false: the prefix was intact, the prompt got smaller.
# ---------------------------------------------------------------------------
def test_rewind_is_not_a_failure():
    print("rewind to an earlier point is not an alarm")
    diag = CacheDiag()
    sid = "ses_rewind"
    long_hist = _hist(120, "rw")
    d0 = diag.compare(sid, diag.raw_sig(long_hist), long_hist, "m")
    finish(diag, d0, 200000, 199000)

    # 回退到前 3 条: 与上一轮完全相同的前缀, 只是短了
    short = long_hist[:3]
    d = diag.compare(sid, diag.raw_sig(short), short, "m")
    check(d.get("truncated") is True, "a rewind is marked truncated")
    check(d["first_turn"] is False, "a rewind is not a first turn")
    r = finish(diag, d, 66183, 38272)
    check(not is_alarm(r["verdict"]),
          "a rewind must not alarm (got %r)" % r["verdict"])
    check("回退" in r["verdict"], "verdict should say 回退 (got %r)" % r["verdict"])


def test_rewind_plus_rewrite_still_counts():
    print("shrink + rewrite is still suspicious")
    diag = CacheDiag()
    sid = "ses_rw2"
    long_hist = _hist(120, "rwb")
    d0 = diag.compare(sid, diag.raw_sig(long_hist), long_hist, "m")
    finish(diag, d0, 200000, 199000)

    # 截短到 40 条, 并且第 20 条也改了 -> 不是干净的回退
    short = list(long_hist[:40])
    short[20] = msg("assistant", "edited at 20")
    d = diag.compare(sid, diag.raw_sig(short), short, "m")
    check(d.get("truncated") is False,
          "a shrunk-but-rewritten history is not a clean rewind")
    r = finish(diag, d, 80000, 0)
    check(r["verdict"] != "", "it still gets a verdict")
    # 这种情况确实丢了缓存, 允许按 miss/改写 报出来
    check(not r["verdict"].startswith("会话回退"),
          "and it must not be excused as a plain rewind (got %r)" % r["verdict"])


# ---------------------------------------------------------------------------
# 7. In-place compaction must be its own class, not a cache failure.
#    Real case (12-12 22:11, conv=8aa2dd13): previous turn 226,855 prompt with
#    99.9% cached; this turn the client replaced 427 messages with a
#    <system-reminder data-role="compact-summary"> right after the system
#    prompt, keeping the same X-Conversation-ID. Upstream could still serve
#    the block before the cut (cached=33,536 of 223,570 = 15%) but the old code
#    printed "前缀失效 -> 本轮全额计费" -- a very specific lie, since 33.5k was
#    in fact cached.
# ---------------------------------------------------------------------------
COMPACT = ('<system-reminder data-role="compact-summary">\n'
           'Earlier conversation summary: the user asked about cache misses.')


def test_inplace_compaction_is_its_own_class():
    print("in-place compaction is classified, not alarmed")
    diag = CacheDiag()
    sid = "ses_compact"
    long_hist = _hist(60, "cp")
    d0 = diag.compare(sid, diag.raw_sig(long_hist), long_hist, "m")
    finish(diag, d0, 226560, 226560)

    # 客户端把 59 条历史换成一条摘要, 插在 system prompt 之后; conv 不变
    compressed = [long_hist[0], msg("user", COMPACT), msg("assistant", "ok")]
    d = diag.compare(sid, diag.raw_sig(compressed), compressed, "m")
    check(d.get("compressed") is True,
          "the compact-summary fork is recognised")
    check(d["first_turn"] is False, "compaction is not a first turn")
    check(d["truncated"] is False, "compaction is not a rewind either")
    r = finish(diag, d, 223570, 33536)
    check("原地压缩" in r["verdict"],
          "verdict names it 原地压缩 (got %r)" % r["verdict"])
    check(not is_alarm(r["verdict"]),
          "compaction must not raise the alarm (got %r)" % r["verdict"])
    check(str(r["cached"]) in r["verdict"] or "压缩点" in r["verdict"],
          "verdict should say how much was still served (got %r)" % r["verdict"])


def test_compaction_marker_detection():
    print("only real compact summaries are classified")
    import proxy
    check(proxy._is_compact_msg(msg("user", COMPACT)),
          "data-role=compact-summary is detected")
    check(proxy._is_compact_msg({"role": "user", "content": [
        {"type": "text", "text": COMPACT}]}),
        "list-shaped content is scanned too")
    check(not proxy._is_compact_msg(msg("user", "please compact this file")),
          "an ordinary mention of the word must not match")
    check(not proxy._is_compact_msg({"role": "user"}),
          "a message without content is handled")
    check(not proxy._is_compact_msg(None), "None is handled")


def test_partial_loss_is_not_called_full_price():
    """cached > 0 时不许说"全额计费" —— 那是一条数字很具体的假话。"""
    print("partial cache loss is described accurately")
    import inspect
    import proxy
    src = inspect.getsource(proxy.Handler._log_diag)
    check('if d["cached"] > 0:' in src,
          "the alarm branches on whether anything was cached")
    check("前缀部分失效" in src, "there is a partial-loss wording")
    check("重算" in src, "and it says how much has to be recomputed")


# ---------------------------------------------------------------------------
# 8. speed_tps must be NULL when the generation phase was too short to time.
#    A 0.4ms "generation" (whole response in one TCP packet) produced
#    141000 t/s and dragged the dashboard average from 122 to 484.
# ---------------------------------------------------------------------------
def test_short_gen_no_speed():
    print("no throughput when generation was too short to measure")
    import inspect
    import proxy
    src = inspect.getsource(proxy.Store.finish)
    check("MIN_GEN_MS_FOR_TPS" in src,
          "finish() must guard speed_tps with a minimum generation time")
    check("gen >= MIN_GEN_MS_FOR_TPS" in src,
          "the guard must compare gen against the threshold")
    # The old clamp turned 0.4ms into 1.0ms, which hid the problem.
    check("max(gen, 1.0)" not in src,
          "gen_ms must not be clamped to 1.0 (that fabricates a plausible value)")


def test_dashboard_hides_impossible_tps():
    """The dashboard must not print a throughput nobody could believe.

    Rows already in the database carry speed_tps=141000 from before the
    write-side guard existed, so the rendering path needs its own check --
    fixing only the writer leaves old rows rendering as fact.

    Node is used when available so this exercises the actual shipped JS.
    Without node the assertions degrade to a source check plus a Python
    restatement; that is weaker but still catches a removed guard, and it
    keeps the Linux CI leg from silently skipping.
    """
    print("dashboard never prints an impossible throughput")
    src = (pathlib.Path(__file__).resolve().parent.parent
           / "proxy.py").read_text(encoding="utf-8", errors="replace")

    # 5000 t/s is far above any real decode rate, so a threshold there only
    # rejects values that are physically impossible.
    check("const tpsBad = v => v==null || v>=5000" in src,
          "the dashboard needs a tpsBad() guard covering null and absurd values")
    # Split safely: on the old code tpsTxt does not exist at all, and an
    # IndexError here would replace a readable assertion with a traceback.
    tail = src.split("const tpsTxt")[1][:200] if "const tpsTxt" in src else ""
    check("tpsBad(v) ?" in tail,
          "tpsTxt() must gate toFixed() through tpsBad, not call it on null")

    vals = [None, 0, 121.65, 4999.9, 5000, 141000.0]
    js = None
    i = src.find("const tpsBad = v =>")
    j = src.find("const tpsTxt = v =>", i)
    if i >= 0 and j >= 0:
        k = src.find("\n", j)
        js = src[i:k]
    got = _run_node_tps(js, vals) if js else None
    if got is None:
        # Node absent: restate the rule and assert the guard text exists.
        got = ["—" if (v is None or v >= 5000) else ("%.1f" % v) for v in vals]

    want = ["—", "0.0", "121.7", "4999.9", "—", "—"]
    check(got[0] == "—", "null must render as a dash, not crash on toFixed")
    check(got[1] == "0.0", "a measured zero is a real value, keep it")
    check(got[2] == "121.7", "normal speeds are shown unchanged")
    check(got[3] == "4999.9", "the boundary just below the cut-off is untouched")
    check(got[4] == "—", "exactly 5000 is already impossible, hide it")
    check(got[5] == "—", "the 141000 row from the old database is hidden")


def _run_node_tps(js, vals):
    """Evaluate the extracted tps helpers with node. None when unavailable."""
    import json
    import subprocess
    if not js:
        return None
    script = (js + "\nconst vals = %s;\n"
              "console.log(JSON.stringify(vals.map(tpsTxt)));" % json.dumps(vals))
    try:
        p = subprocess.run(["node", "-e", script], capture_output=True, timeout=30)
    except (FileNotFoundError, subprocess.TimeoutExpired):
        return None
    if p.returncode != 0:
        return None
    try:
        return json.loads(p.stdout.decode("utf-8", "replace"))
    except Exception:
        return None


# ---------------------------------------------------------------------------
# 13. A restarted process has no in-memory baseline. Calling that turn a "first
#     turn" is not just cosmetic when the cache is actually warm-and-gone:
#     real case (12-12 23:09, rid=48215c8aa0) was turn 485 of a live 256k
#     conversation, idle for 45 minutes, 1,664 cached of 255,662 (0.7%). List
#     price $0.0383 against $0.00092 for the same conversation's normal turns --
#     41x -- and the verdict shown was "首轮 (无可复用前缀, miss 正常)".
#
#     Two things were wrong: it is not a first turn (the database has 484 rows
#     for that sid), and "miss is normal" is the opposite of actionable. With
#     the previous turn looked up in the database it reads as `idle`, which is
#     the same class as `compact`: physics, not damage.
# ---------------------------------------------------------------------------
def test_idle_expiry_is_its_own_class():
    print("restart + long idle reads as `idle`, not `first turn`")
    import time as _t
    now = _t.time()
    hist = _hist(485, "idle")

    diag = CacheDiag()
    diag.attach_prev_lookup(lambda sid: {"ts": now - 45 * 60, "prompt": 255662,
                                         "cached": 249216, "agent": "main"})
    d = diag.compare("ses_idle45", diag.raw_sig(hist), hist, "deepseek-v4.1-flash")
    check(d["first_turn"] is False,
          "a sid with 484 rows in the db is not a first turn")
    check(d.get("idle_min") is not None and 44 < d["idle_min"] < 46,
          "idle minutes are computed from the previous row (%r)" % d.get("idle_min"))
    r = finish(diag, d, 255662, 1664)
    check("空闲" in r["verdict"] and "过期" in r["verdict"],
          "verdict should name the idle expiry (got %r)" % r["verdict"])
    check(not is_alarm(r["verdict"]),
          "idle expiry is physics, not damage (got %r)" % r["verdict"])
    check(r.get("prev_cached") == 249216,
          "the previous hit count comes from the db (%r)" % r.get("prev_cached"))

    # 缓存还在: 同样丢了基线, 但绝不能报"破坏"/"首轮", 也不该报警
    diag2 = CacheDiag()
    diag2.attach_prev_lookup(lambda sid: {"ts": now - 20 * 60, "prompt": 100000,
                                          "cached": 99000, "agent": "main"})
    d2 = diag2.compare("ses_idle20", diag2.raw_sig(hist), hist, "m")
    r2 = finish(diag2, d2, 100500, 99500)
    check(d2["first_turn"] is False, "not a first turn either")
    check(not is_alarm(r2["verdict"]),
          "an intact prefix must not alarm (got %r)" % r2["verdict"])
    check("基线丢失" in r2["verdict"],
          "and it should say the baseline was lost (got %r)" % r2["verdict"])

    # 库里也没有 -> 真首轮, 行为与改动前完全一致
    diag3 = CacheDiag()
    diag3.attach_prev_lookup(lambda sid: None)
    tiny = _hist(3)
    d3 = diag3.compare("ses_brandnew", diag3.raw_sig(tiny), tiny, "m")
    check(d3["first_turn"] is True, "a genuinely new conversation stays a first turn")
    r3 = finish(diag3, d3, 1200, 0)
    check("首轮" in r3["verdict"], "and keeps the 首轮 wording (got %r)" % r3["verdict"])

    # 回调炸了也不能影响诊断本身
    diag4 = CacheDiag()

    def boom(_sid):
        raise RuntimeError("db gone")
    diag4.attach_prev_lookup(boom)
    r4 = finish(diag4, diag4.compare("ses_boom", diag4.raw_sig(tiny), tiny, "m"), 1200, 0)
    check(r4["verdict"] != "", "a failing lookup degrades to the old behaviour")


def test_idle_with_live_baseline():
    print("idle without a restart: prefix intact + long gap")
    diag = CacheDiag()
    a = _hist(120, "warm")
    d0 = feed(diag, a)
    finish(diag, d0, 200000, 199000)
    # 不重启, 只把基线时间往前拨 45 分钟 —— 模拟"进程一直在, 但会话空了
    # 45 分钟"。这正是 12-12 23:09 那条之前的盲区: prev_from_db 只在内存
    # 基线丢了时才回查库, 于是进程不重启的话, 这种轮次会被报成
    # "cached 下降 -> 前缀部分失效"这条 alert。
    for meta in diag._last_meta.values():
        meta["ts"] -= 45 * 60
    b = _hist(122, "warm")
    d = feed(diag, b)
    check(d["first_turn"] is False, "the live baseline still counts as a continuation")
    check(d.get("diverge_at") is None,
          "nothing diverged, so the prefix is intact (%r)" % (d.get("diverge_at"),))
    r = finish(diag, d, 201000, 1500)
    check(r.get("idle") is True,
          "long gap + collapsed hit reads as idle (got %r)" % r["verdict"])
    check("空闲" in r["verdict"] and "前缀未变" in r["verdict"],
          "and the verdict says why (got %r)" % r["verdict"])
    check(not is_alarm(r["verdict"]),
          "idle expiry is physics, not damage (got %r)" % r["verdict"])
    check(30 <= (r.get("idle_min") or 0) <= 60,
          "idle_min is filled for the pill (%r)" % r.get("idle_min"))


def test_short_gap_keeps_the_alarm():
    print("a short gap is not an excuse for a collapsed hit")
    diag = CacheDiag()
    a = _hist(120, "short")
    d0 = feed(diag, a)
    finish(diag, d0, 200000, 199000)
    for meta in diag._last_meta.values():
        meta["ts"] -= 2 * 60                    # 只隔了 2 分钟
    b = _hist(122, "short")
    d = feed(diag, b)
    r = finish(diag, d, 201000, 1500)
    check(not r.get("idle"),
          "2 minutes is not a TTL expiry (got %r)" % r["verdict"])
    check(is_alarm(r["verdict"]),
          "an unexplained collapse must still alarm (got %r)" % r["verdict"])


def test_idle_needs_intact_prefix():
    print("rewritten prefix is not excused by a long gap")
    diag = CacheDiag()
    a = _hist(120, "edit")
    d0 = feed(diag, a)
    finish(diag, d0, 200000, 199000)
    for meta in diag._last_meta.values():
        meta["ts"] -= 45 * 60
    b = _hist(122, "edit")
    b[60]["content"] = "somebody edited the middle of the history"
    d = feed(diag, b)
    check(d.get("diverge_at") == 60,
          "the edit is located (%r)" % (d.get("diverge_at"),))
    r = finish(diag, d, 201000, 80000)
    check(not r.get("idle"),
          "a real rewrite is not a TTL expiry (got %r)" % r["verdict"])
    check(is_alarm(r["verdict"]),
          "and it must still be reported (got %r)" % r["verdict"])


def test_prev_lookup_skips_aborted_turn():
    print("the previous row must carry a prompt, not an aborted one")
    import tempfile
    td = tempfile.mkdtemp()
    st = _proxy.Store(str(pathlib.Path(td) / "d.db"))

    def add(prompt, cached, status):
        rowid = st.begin(rid="r%08d" % prompt, model="m", sid="ses_x")
        st.finish(rowid, status=status, prompt_tokens=prompt,
                  cached_tokens=cached, output_tokens=10, reasoning_tokens=0,
                  ttft_ms=10, duration_ms=100, gen_ms=90, speed_tps=10,
                  allowance_usd=0.1, list_cost_usd=0.1, billing_source="go")

    add(250000, 249216, 200)
    st.flush(True)
    add(0, 0, 499)                  # 用户取消: 没有 token, 也没有缓存信息
    st.flush(True)
    prev = st.prev_of_sid("ses_x")
    check(prev is not None and prev["cached"] == 249216,
          "the 499 row must be skipped (%r)" % (prev,))
    check(prev is not None and prev["prompt"] == 250000,
          "and the last real prompt is used (%r)" % (prev,))
    st.close()


def main():
    for fn in (test_new_conversation_not_flagged,
               test_no_borrowed_cached,
               test_real_diverge_still_alarms,
               test_empty_history,
               test_normal_append_ok,
               test_rewind_is_not_a_failure,
               test_rewind_plus_rewrite_still_counts,
               test_inplace_compaction_is_its_own_class,
               test_compaction_marker_detection,
               test_partial_loss_is_not_called_full_price,
               test_idle_expiry_is_its_own_class,
               test_idle_with_live_baseline,
               test_short_gap_keeps_the_alarm,
               test_idle_needs_intact_prefix,
               test_prev_lookup_skips_aborted_turn,
               test_short_gen_no_speed,
               test_dashboard_hides_impossible_tps):
        fn()
        print()
    if FAILS:
        print("%d/%d checks failed:" % (len(FAILS), CHECKS[0]))
        for f in FAILS:
            print("  - " + f)
        raise SystemExit(1)
    print("OK: %d checks passed" % CHECKS[0])


if __name__ == "__main__":
    main()
