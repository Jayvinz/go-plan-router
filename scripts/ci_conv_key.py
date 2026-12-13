#!/usr/bin/env python3
"""The cache namespace must be derived from the client's conversation id.

Upstream partitions its prompt cache by `x-opencode-session`, which we fill
with our own `ses_...`. Before this mode existed that id was a hash of the
**message fingerprints**, so two things silently threw away an entire warm
namespace:

  * a restart -- the prefix table lives only in memory, so every active
    conversation started over (measured: one deploy restart cost $0.0446
    across three sessions);
  * any edit to an earlier message -- image re-encode, rewritten
    system-reminder, reordered tool output -- because the prefix no longer
    hashed the same way (77% of the cold starts on 2026-12-12).

`X-Conversation-ID` is a stable per-conversation UUID that WorkBuddy sends on
every request, so `--session-mode conv` keys the namespace off that instead:
a pure function of a header, immune to restarts and to edits elsewhere in the
history. What this file locks down:

  1. determinism -- same conv, different content => same sid; and a brand new
     registry (i.e. a restart) still produces that same sid;
  2. isolation -- different conv => different sid, so unrelated conversations
     never share a namespace;
  3. **no silent widening** -- the parent id must never be used as the key.
     Subagent / team / compaction requests carry `X-Parent-Conversation-ID`
     but their first message is their own system prompt, so the parent's
     cache cannot serve them (measured: 512 tokens out of 24,822). Pointing
     them at the parent would only evict the parent's warm cache.
  4. fallback -- a client that sends no such header (native opencode, curl,
     the mock upstream used by other tests) keeps the old fingerprint
     behaviour byte for byte.

Run locally:
    python scripts/ci_conv_key.py
"""
import pathlib
import re
import sys

ROOT = pathlib.Path(__file__).resolve().parent.parent
sys.path.insert(0, str(ROOT))


def _safe_stdout():
    for name in ("stdout", "stderr"):
        s = getattr(sys, name, None)
        if s is None:
            continue
        try:
            s.reconfigure(errors="replace")
        except Exception:
            pass


_safe_stdout()

from email.message import Message  # noqa: E402  (after stdout guard)

import proxy  # noqa: E402

FAILS = []
CHECKS = [0]


def check(ok, what):
    CHECKS[0] += 1
    if not ok:
        FAILS.append(what)
        print("  FAIL  %s" % what)


def hdrs(**pairs):
    m = Message()
    for k, v in pairs.items():
        m[k.replace("__", "-")] = v
    return m


class Exploding:
    def get(self, _name, _default=None):
        raise RuntimeError("boom")


CONV = "8be26b2a-40be-4319-94d4-7dcb4ccc0a8f"
PARENT = "2c2ac4ae-9999-8888-7777-666666666666"


def msg(role, text):
    return {"role": role, "content": text}


HIST = [msg("system", "you are helpful"), msg("user", "hello"), msg("assistant", "hi")]


def test_affinity_parsing():
    check(proxy._affinity(None) == "", "None headers -> no affinity")
    check(proxy._affinity(Message()) == "", "no header -> no affinity")
    check(proxy._affinity(hdrs(**{"X-Conversation-ID": "  "})) == "",
          "blank header -> no affinity (never an empty-string key)")
    check(proxy._affinity(hdrs(**{"X-Conversation-ID": "  " + CONV + "  "})) == CONV,
          "surrounding whitespace is trimmed")
    check(proxy._affinity(hdrs(**{"x-conversation-id": CONV})) == CONV,
          "header lookup is case-insensitive")
    check(proxy._affinity(hdrs(**{"X-Conversation-ID": 12345})) == "",
          "non-string value is ignored, not stringified")


def test_affinity_ignores_parent():
    """The parent id is deliberately NOT part of the key."""
    got = proxy._affinity(hdrs(**{
        "X-Conversation-ID": "sub-0001",
        "X-Parent-Conversation-ID": PARENT,
        "X-Agent-Type": "subagent",
    }))
    check(got == "sub-0001",
          "subagent keeps its own conv as the key, parent is not used")


def test_affinity_never_raises():
    try:
        got = proxy._affinity(Exploding())
    except Exception as e:  # noqa: BLE001 - exactly what we forbid
        check(False, "exploding headers must not propagate (%r)" % (e,))
        return
    check(got == "", "exploding headers degrade to no affinity")


def test_affinity_length_capped():
    got = proxy._affinity(hdrs(**{"X-Conversation-ID": "z" * 500}))
    check(len(got) == 128, "hostile long id is capped at 128 chars (%d)" % len(got))


SID_RE = re.compile(r"^ses_[0-9a-f]{32}$")


def test_deterministic_across_content():
    reg = proxy.ConvRegistry()
    sid1, _ = reg.resolve(reg.build_sig(HIST), "model-a", CONV)
    # 同一 conv, 但前两条之后追加了一条历史 —— 内容不同
    longer = HIST + [msg("user", "second question")]
    sid2, mlen2 = reg.resolve(reg.build_sig(longer), "model-a", CONV)
    check(sid1 == sid2, "same conv with different history keeps the same sid")
    check(bool(SID_RE.match(sid1)), "sid keeps the ses_ + 32 hex shape (%r)" % sid1)
    check(mlen2 == len(HIST), "match_len still reports the real prefix (%d)" % mlen2)


def test_deterministic_across_restart():
    """A fresh registry has no memory -- exactly what a restart looks like."""
    a = proxy.ConvRegistry()
    sid_a, _ = a.resolve(a.build_sig(HIST), "model-a", CONV)
    b = proxy.ConvRegistry()
    sid_b, _ = b.resolve(b.build_sig(HIST), "model-a", CONV)
    check(sid_a == sid_b, "sid survives a restart (pure function of the header)")


def test_edit_does_not_rotate():
    """Rewriting an early message must not move the namespace."""
    a = proxy.ConvRegistry()
    sid_before, _ = a.resolve(a.build_sig(HIST), "model-a", CONV)
    edited = [dict(HIST[0], content="you are helpful, be terse")] + HIST[1:]
    sid_after, _ = a.resolve(a.build_sig(edited), "model-a", CONV)
    check(sid_before == sid_after,
          "editing the system prompt keeps the sid (namespace stays warm)")


def test_isolation_between_conversations():
    reg = proxy.ConvRegistry()
    sid1, _ = reg.resolve(reg.build_sig(HIST), "model-a", CONV)
    sid2, _ = reg.resolve(reg.build_sig(HIST), "model-a", PARENT)
    check(sid1 != sid2, "two conversations never collapse into one namespace")


def test_fallback_without_header():
    """No header -> must behave exactly like the old fingerprint registry."""
    conv = proxy.ConvRegistry()
    prefix = proxy.SessionRegistry()
    sig = conv.build_sig(HIST)
    got, mlen = conv.resolve(sig, "model-a", "")
    want, wlen = prefix.resolve(sig, "model-a", "")
    check(got == want, "no header falls back to the fingerprint sid (%r vs %r)" % (got, want))
    check(mlen == wlen, "fallback also keeps match_len semantics")


def test_prefix_mode_ignores_affinity():
    reg = proxy.SessionRegistry()
    sig1 = reg.build_sig(HIST)
    sid1, _ = reg.resolve(sig1, "model-a", CONV)
    sid2, _ = reg.resolve(sig1, "model-a", PARENT)
    check(sid1 == sid2, "--session-mode prefix is unchanged by the new header")


def test_registry_still_tracks_records():
    reg = proxy.ConvRegistry()
    reg.resolve(reg.build_sig(HIST), "model-a", CONV)
    check(reg.size() == 1, "conv mode still keeps prefix records for match_len")
    check(reg.stats()["new_sessions"] == 1, "first request counts as a new record")


def test_wiring():
    src = (ROOT / "proxy.py").read_text(encoding="utf-8")
    # 请求路径必须把 affinity 传进 resolve
    i = src.find("sid, mlen = self.registry.resolve(")
    check(i >= 0, "the request path still resolves a sid")
    check("_affinity(self.headers)" in src[i:i + 260],
          "the request path passes the client's conversation id")
    # override 分支必须在前面: 显式指定 session_id 时不该被改写
    head = src[max(0, i - 400):i]
    check("override.strip()" in head, "explicit session_id still wins over affinity")
    # count_tokens 也带同一个键, 免得它落到另一个命名空间
    j = src.find("self.registry.build_sig(_messages_view(body))")
    check(j >= 0 and "_affinity(self.headers)" in src[j:j + 220],
          "count_tokens forwards the same affinity")
    # CLI: conv 可用且是默认, 也可用 env 覆盖
    check('"conv": ConvRegistry' in src, "conv is wired into the registry map")
    k = src.find('ap.add_argument("--session-mode"')
    block = src[k:k + 700]
    check('"conv"' in block, "--session-mode accepts conv")
    check('PROXY_SESSION_MODE' in block, "--session-mode can be set from the env")
    check('"conv"' in block.split("default=")[1][:60],
          "conv is the default mode")


def test_match_len_survives_restart():
    """A restart must still be able to say "the prefix is intact".

    The sid survives on its own (it is a pure function of the header), but
    match_len used to drop to 0 on the first turn after a restart, because the
    comparison baseline lived only in memory. That 0 is ambiguous: it reads
    the same whether the history was rewritten or merely sat idle long enough
    for the upstream TTL to expire. Real case 12-12 23:09 -- 485 turns in,
    reported as "前缀匹配 0 条". So the rolling digest of the history is
    persisted per sid, and a restarted process recovers it.
    """
    import tempfile
    with tempfile.TemporaryDirectory() as td:
        db = str(pathlib.Path(td) / "conv.db")
        st = proxy.Store(db)
        try:
            a = proxy.ConvRegistry(spool=st)
            sid0, mlen0 = a.resolve(a.build_sig(HIST), "model-a", CONV)
            check(mlen0 == 0, "first sight has nothing to match yet")
            longer = HIST + [msg("user", "q2"), msg("assistant", "a2")]
            sid1, mlen1 = a.resolve(a.build_sig(longer), "model-a", CONV)
            check(mlen1 == len(HIST), "in-process matching still exact (%d)" % mlen1)
            st.flush(True)      # force: 阈值内 flush() 会直接返回

            # 重启: 新连接 + 新 registry, 同一份库
            st2 = proxy.Store(db)
            try:
                b = proxy.ConvRegistry(spool=st2)
                third = longer + [msg("user", "q3"), msg("assistant", "a3")]
                sid2, mlen2 = b.resolve(b.build_sig(third), "model-a", CONV)
                check(sid0 == sid1 == sid2, "the namespace survives the restart")
                check(mlen2 >= len(HIST),
                      "match_len is recovered from the db, not 0 (%d)" % mlen2)
                check(mlen2 <= len(third),
                      "and it never reports more messages than were sent")

                # 历史头被改写 -> 必须报 0, 而且要把新基线换上去
                edited = [dict(third[0], content="you are a different assistant")] + third[1:]
                _sid3, mlen3 = b.resolve(b.build_sig(edited), "model-a", CONV)
                check(mlen3 == 0,
                      "a rewritten head reports 0, never a fake match (%d)" % mlen3)
                st2.flush(True)
                st3 = proxy.Store(db)
                try:
                    c = proxy.ConvRegistry(spool=st3)
                    sid4, mlen4 = c.resolve(c.build_sig(edited), "model-a", CONV)
                    check(sid4 == sid0, "the namespace still survives")
                    check(mlen4 >= len(HIST),
                          "the rebuilt baseline is what the next restart sees (%d)" % mlen4)
                finally:
                    st3.close()
            finally:
                st2.close()
        finally:
            st.close()


def test_digest_store_is_bounded():
    """摘要缓存必须有界, 且淘汰时不许把异常抛进请求路径。

    曾经是 `pop(next(iter(...)))` 不带默认值: 两个请求线程同时看到超限、
    取到同一个最老的 sid, 后一个 pop 抛 KeyError, 一路冒到 do_POST 的兜底
    就是给客户端一个 500。这里至少锁住"到上限之后还能继续写"。
    """
    print("the digest store is bounded and keeps accepting writes")
    r = proxy.ConvRegistry(spool=None)
    for i in range(8200):
        r._conv_durable["ses_%d" % i] = (2, "x")
    r._conv_save("ses_over", 3, "dig")
    check(len(r._conv_durable) <= 8192,
          "size stays capped (%d)" % len(r._conv_durable))
    r._conv_save("ses_over2", 4, "dig2")
    check("ses_over2" in r._conv_durable, "the newest entry survives eviction")
    check(r._conv_durable["ses_over2"] == (4, "dig2"), "and holds the new digest")


def main():
    for fn in (test_affinity_parsing,
               test_affinity_ignores_parent,
               test_affinity_never_raises,
               test_affinity_length_capped,
               test_deterministic_across_content,
               test_deterministic_across_restart,
               test_edit_does_not_rotate,
               test_isolation_between_conversations,
               test_fallback_without_header,
               test_prefix_mode_ignores_affinity,
               test_registry_still_tracks_records,
               test_match_len_survives_restart,
               test_digest_store_is_bounded,
               test_wiring):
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
