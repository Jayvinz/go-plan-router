"""面板"速度"两套口径的回归测试。

面板上曾经只有一个 `速度 t/s`, 它算的是**纯解码速度**:
    输出 token / (总耗时 - 首字)
在真实负载里这条式子会显得虚高。实测 1709 条请求: 平均首字 5967ms,
平均总耗时 12493ms —— 首字吃掉 48% 的墙钟时间, 于是纯解码报 103 t/s,
而用户实际等到的是 55 t/s, 差 1.89 倍。"虚高"不是算错了, 是口径没标。

现在拆成两个, 各自命名清楚, 面板并列显示:
    speed_tps      输出 / (总耗时-首字)  模型吐字能力 -> 卡片主数字 + "解码 t/s" 列
    speed_e2e_tps  输出 / 总耗时        含首字等待, 与体感同量纲
                                        -> 卡片副行 + "端到端 t/s" 列

另外修掉一个真 bug: 旧写法的分子取**全部** output token, 分母只统计
`gen_ms > 0` 的行。有 token 却没被计入耗时的请求 (生成期太短、或没传
gen_ms) 于是凭空拉高平均值, 拉高多少随数据分布漂移 —— 这种"看运气"的
偏差比固定偏差更危险。两套口径现在都保证: 分子分母取同一组行。

不联网, 不花额度。
"""
import pathlib
import sys
import tempfile

ROOT = pathlib.Path(__file__).resolve().parent.parent
sys.path.insert(0, str(ROOT))
import proxy  # noqa: E402

checks = 0
fails = []


def _safe_stdout():
    for attr in ("stdout", "stderr"):
        s = getattr(sys, attr, None)
        if s is not None:
            try:
                s.reconfigure(errors="replace")
            except Exception:
                pass


_safe_stdout()


def ok(label, cond, detail=""):
    global checks
    checks += 1
    if cond:
        print("  ok   %s" % label)
    else:
        print("  FAIL %s %s" % (label, detail))
        fails.append(label)


def near(a, b, tol=0.15):
    return a is not None and b is not None and abs(a - b) <= tol


def seed(path):
    """造三行有代表性的数据, 每行都咬住一条规则。

    A  正常流式: 100 tok / 10s, 首字 1s -> 解码 11.1, 端到端 10.0
    B  退化行:   2000 tok / 20s, 首字 19.9998s -> gen 0.2ms = 测量盲区
                解码应为 NULL (写入侧 MIN_GEN_MS_FOR_TPS 拦掉), 端到端仍是 100
    C  无 gen:   1000 tok / 1s, 只给了 duration -> speed_tps 回退成 1000,
                但 gen_ms 是 NULL。旧写法会把它 1000 tok 加进分子却
                不给分母, 直接把平均值拉高。
    """
    st = proxy.Store(path)
    for kw in (
        dict(ttft_ms=1000.0, duration_ms=10000.0, gen_ms=9000.0,
             output_tokens=100, prompt_tokens=500, status=200),
        dict(ttft_ms=19999.8, duration_ms=20000.0, gen_ms=0.2,
             output_tokens=2000, prompt_tokens=500, status=200),
        dict(duration_ms=1000.0, output_tokens=1000, prompt_tokens=500,
             status=200),
    ):
        rid = st.begin(model="m-test", stream=True, ts=__import__("time").time())
        st.finish(rid, **kw)
    st.flush(force=True)
    return st


def test_two_metrics(st):
    print("\n-- 两套口径各自成立")
    s = st.summary(hours=24)
    # 端到端: (100 + 2000 + 1000) tok / (10 + 20 + 1) s
    e2e = (100 + 2000 + 1000) / 31.0
    ok("speed_e2e_tps = 总输出 / 总耗时", near(s["speed_e2e_tps"], e2e),
       "got %r want %.2f" % (s["speed_e2e_tps"], e2e))
    ok("speed_e2e_tps 有值", s["speed_e2e_tps"] is not None)
    # 解码: 只有 A 行合格 (B 的 gen 0.2ms 被拦, C 的 gen 缺失)
    ok("speed_tps 只统计可测的生成期", near(s["speed_tps"], 100 / 9.0),
       "got %r want %.2f" % (s["speed_tps"], 100 / 9.0))
    # 同一行上纯解码必然不低于端到端(分母少了首字); 汇总口径不是这个关系,
    # 因为两边剔除的行集不同 —— A 行可直接验:
    rows = {r["output_tokens"]: r for r in st.requests(limit=10)}
    a = rows[100]
    ok("同一行: 解码 >= 端到端", a["speed_tps"] >= a["speed_e2e_tps"],
       "decode=%r e2e=%r" % (a["speed_tps"], a["speed_e2e_tps"]))


def test_degenerate_row_ignored(st):
    print("\n-- 退化行不污染解码口径")
    s = st.summary(hours=24)
    # 旧写法: (100+2000+1000)/(9.0 + 0.0002) = 233.3, 被 B 的 0.2ms 拉飞
    ok("0.2ms 的退化行没有把平均值拉到 200 以上",
       s["speed_tps"] < 50, "got %r" % s["speed_tps"])
    rows = st.requests(limit=10)
    burst = [r for r in rows if r["output_tokens"] == 2000][0]
    ok("退化行的 speed_tps 写成了 NULL", burst["speed_tps"] is None,
       "got %r" % burst["speed_tps"])
    ok("但退化行的端到端照常可算", near(burst["speed_e2e_tps"], 100.0),
       "got %r" % burst["speed_e2e_tps"])


def test_same_row_set(st):
    print("\n-- 分子分母取同一组行")
    # C 行 gen 为 NULL 但 speed_tps 有值(回退用 duration 算的)。
    # 若分母只认 gen_ms, 它的 1000 token 就会只进不出。
    s = st.summary(hours=24)
    ok("缺 gen_ms 的行不会被算进解码口径",
       near(s["speed_tps"], 100 / 9.0),
       "got %r (若被算进去会明显偏高)" % s["speed_tps"])
    for m in st.breakdown(hours=24):
        ok("逐模型解码口径与汇总一致", near(m["speed_tps"], s["speed_tps"]),
           "model=%r got %r" % (m["model"], m["speed_tps"]))
        ok("逐模型端到端与汇总一致", near(m["speed_e2e_tps"], s["speed_e2e_tps"]),
           "got %r" % m["speed_e2e_tps"])


def test_requests_expose_both(st):
    print("\n-- 逐请求同时下发两个口径")
    rows = st.requests(limit=10)
    ok("每行都带 speed_e2e_tps", all("speed_e2e_tps" in r for r in rows))
    a = [r for r in rows if r["output_tokens"] == 100][0]
    ok("A 行端到端 = 100/10s", near(a["speed_e2e_tps"], 10.0),
       "got %r" % a["speed_e2e_tps"])
    ok("A 行解码 = 100/9s", near(a["speed_tps"], 100 / 9.0),
       "got %r" % a["speed_tps"])


def test_dashboard_metric_choice():
    """面板把两个口径并列摆出来 —— 这是明确的选择, 不是默认。

    解码(输出/生成耗时)是模型吐字能力: 要横向比较"这个中转/上游值不值得留",
    只有它可比, 因为端到端里混着首字等待, 而首字受线路、缓存命中、排队影响,
    换个上游就变。

    端到端(输出/总耗时)是体感: 用户真正等的是这个数, 缺了它就不知道
    "慢在首字"还是"慢在吐字"。两者必须同屏可读, 不能只留一个:
    卡片主数字给解码、副行给端到端, 两张表各占一列。
    """
    print("\n-- 面板并列显示解码 / 端到端")
    src = (ROOT / "proxy.py").read_text(encoding="utf-8", errors="replace")
    ok("卡片主数字取 speed_tps(解码)",
       '${s.speed_tps.toFixed(1)}<span class="u">t/s</span>' in src)
    ok("卡片副行给出端到端",
       "端到端 ${tpsTxt(s.speed_e2e_tps)}" in src)
    ok("表格两列各走一个渲染函数",
       "const tpsCell = dec =>" in src and "const e2eCell = e2e =>" in src)
    ok("两张表都渲染端到端单元", src.count("e2eCell(x.speed_e2e_tps)") == 2,
       "found %d" % src.count("e2eCell(x.speed_e2e_tps)"))
    ok("表头写明解码", src.count("解码 t/s") == 2,
       "found %d" % src.count("解码 t/s"))
    ok("表头写明端到端", src.count("端到端 t/s") == 2,
       "found %d" % src.count("端到端 t/s"))
    # 这个项目曾经把纯解码直接标成"速度 t/s", 用户看到就以为虚高。
    ok("不再把纯解码标成裸的\"速度 t/s\"", ">速度 t/s</th>" not in src)


def test_export_csv_has_both(st):
    """导出必须和面板同口径。

    面板加了端到端列、导出却只有解码, 是最容易漏的一处: 两者走完全不同
    的代码路径 (前端渲染 vs export_csv 拼列), 谁也不会因为另一处没改而报错。
    列名也要是「解码 t/s」「端到端 t/s」, 不能再留一个含糊的「速度 t/s」。
    """
    print("\n-- 导出的两个口径与面板一致")
    text = st.export_csv(24).decode("utf-8-sig")
    lines = text.strip().splitlines()
    head = lines[0].split(",")
    ok("导出有「解码t/s」列", "解码t/s" in head, "head=%r" % head[:17])
    ok("导出有「端到端t/s」列", "端到端t/s" in head)
    ok("导出不再有含糊的「速度t/s」", "速度t/s" not in head)
    di, ei = head.index("解码t/s"), head.index("端到端t/s")
    rows = {r.split(",")[head.index("输出")]: r.split(",")
            for r in lines[1:]}
    # A 行: 100 tok / 生成 9s / 总 10s
    a = rows["100"]
    ok("A 行导出解码 = 100/9s", near(float(a[di]), 100 / 9.0, 0.02), "got %s" % a[di])
    ok("A 行导出端到端 = 100/10s", near(float(a[ei]), 10.0, 0.02), "got %s" % a[ei])
    # B 行: gen 0.2ms 被拦, 端到端仍是 100
    b = rows["2000"]
    ok("B 行导出解码留空", b[di] == "", "got %r" % b[di])
    ok("B 行导出端到端照常", near(float(b[ei]), 100.0, 0.05), "got %s" % b[ei])


def main():
    print("=" * 62)
    print("面板速度口径回归")
    print("=" * 62)
    tmp = tempfile.mkdtemp(prefix="ci-speed-")
    path = str(pathlib.Path(tmp) / "m.db")
    st = seed(path)
    try:
        test_two_metrics(st)
        test_degenerate_row_ignored(st)
        test_same_row_set(st)
        test_requests_expose_both(st)
        test_export_csv_has_both(st)
        test_dashboard_metric_choice()
    finally:
        try:
            st.close()
        except Exception:
            pass
    print("\n" + "=" * 62)
    if fails:
        print("FAILED %d/%d" % (len(fails), checks))
        for f in fails:
            print("  - %s" % f)
        return 1
    print("PASSED %d/%d" % (checks, checks))
    return 0


if __name__ == "__main__":
    sys.exit(main())
