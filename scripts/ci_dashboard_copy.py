"""请求明细的"复制排查信息"按钮的回归测试。

要守住的东西:
    1. 表头列数与 tbody 的 colspan 一致。加列时漏改占位行, 表格在空数据
       状态会歪掉 —— 而空数据状态恰恰是刚部署时唯一看得到的那个状态。
    2. 复制出来的文本必须带着能定位日志的东西: 会话前缀 + cache.log 的
       grep, 以及 prompt/cached。少了任何一样, 粘给 agent 都得再问一轮。
    3. 局域网 http:// 下 navigator.clipboard 不存在, 必须有 execCommand 退路。
       本机 localhost 调试时这条分支永远走不到, 所以只能靠测试盯住。
    4. 整块脚本要能过 node --check (改的是内嵌 JS, 一个字符就白屏)。

这里做的是源码级断言 + node 实跑, 不打真浏览器: 面板是单文件内嵌脚本,
没有构建步骤, 源码里能定位到的结构就是全部契约。
"""
import pathlib
import re
import subprocess
import sys

ROOT = pathlib.Path(__file__).resolve().parent.parent
PROXY = ROOT / "proxy.py"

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


def script_of(src: str) -> str:
    i = src.find("<script>")
    j = src.find("</script>", i)
    return src[i + len("<script>"):j] if (i >= 0 and j > i) else ""


def main():
    src = PROXY.read_text(encoding="utf-8", errors="replace")

    # ---- 1. 表头列数 vs 占位行 colspan ----
    # 从"请求明细"那块 <table> 里抠 thead 的 th 个数。
    sec = src[src.find("<h2>请求明细"):]
    sec = sec[:sec.find("</table>")]
    thead = sec[sec.find("<thead>"):sec.find("</thead>")]
    ncol = len(re.findall(r"<th\b", thead))
    ok("请求明细表头有 19 列", ncol == 19, "实际 %d 列" % ncol)
    ok("表头最后一列是复制占位 (只有 sr-only 文字)",
       'aria-label="复制排查信息"' in thead or "复制排查信息" in thead)
    colspans = [int(x) for x in re.findall(r'<td colspan="(\d+)"', sec)]
    ok("空数据占位行的 colspan 与列数一致",
       bool(colspans) and all(c == ncol for c in colspans),
       "colspan=%r, 表头=%d" % (colspans, ncol))

    js = script_of(src)

    # ---- 2. 行内按钮与事件委托 ----
    ok("行尾渲染复制按钮", "cpCell(x)" in js)
    ok("按钮带 rid 标记", 'data-copy="${esc(x.rid)}"' in js)
    ok("委托挂在 tbody 上 (行是每秒重绘的, 逐行绑监听会失效)",
       "$('rows').addEventListener('click'" in js)
    ok("点击时能从 rid 找回整行数据", "rowById.get(b.dataset.copy)" in js)
    ok("按住鼠标期间不重绘 (否则 mousedown/mouseup 跨节点, click 落到 tbody)",
       "pressAt" in js and "if(pressAt && Date.now() - pressAt < 5000) return;" in js)

    # ---- 3. 复制内容 ----
    for needle, label in [
        ("sid=", "文本里带 sid 前缀 (日志行就是这么打的)"),
        ("cache.log", "文本里带 cache.log 的 grep 命令"),
        ("prompt ${num(prompt)}", "文本里带 prompt token"),
        ("cached ${num(cached)}", "文本里带 cached token"),
        ("前缀匹配", "文本里带前缀匹配长度"),
        ("额度 $", "文本里带额度消耗"),
        ("stamp", "时间取自后端下发的 stamp (与日志同格式)"),
        # 粘给 agent 的文本必须自带"这轮是什么形态" —— 一个 0% 命中在
        # subagent 上是设计如此, 在 main 上才是问题。
        ("来源  ${ag", "文本里带 agent 形态"),
        ("会话首轮", "文本说明首轮 cached=0 属正常"),
        ("历史回退", "文本说明回退时 cached 变小属正常"),
    ]:
        ok(label, needle in js, "缺 %r" % needle)
    ok("日志 grep 用的是 sid 前 16 位",
       "x.sid.slice(0, 16)" in js)
    ok("无 sid 时退化按时间查", "该请求无 sid" in js)

    # ---- 4. 剪贴板两条路 ----
    ok("安全上下文走 navigator.clipboard", "navigator.clipboard.writeText" in js)
    ok("非安全上下文判据是 isSecureContext", "window.isSecureContext" in js)
    ok("回退到 execCommand", "document.execCommand('copy')" in js)
    ok("两条路都失败时不假装成功 (弹手动复制)",
       "自动复制被浏览器拦下了" in js)

    # ---- 5. 后端字段 ----
    ok("后端下发 stamp",
       re.search(r'd\["stamp"\] = time\.strftime\("%m-%d %H:%M:%S"', src) is not None)

    # ---- 6. 内嵌脚本语法 ----
    ok("取到内嵌脚本", len(js) > 5000, "len=%d" % len(js))
    tmp = ROOT / ".workbuddy" / "_copy_check.js"
    tmp.parent.mkdir(parents=True, exist_ok=True)
    tmp.write_text(js, encoding="utf-8")
    try:
        r = subprocess.run(["node", "--check", str(tmp)],
                           capture_output=True, text=True, timeout=60)
        ok("面板 JS 通过 node --check", r.returncode == 0,
           (r.stderr or "").strip()[:300])
    except FileNotFoundError:
        ok("面板 JS 通过 node --check", False, "node 未安装, 跳过不了 — 需要它")
    finally:
        try:
            tmp.unlink()
        except OSError:
            pass

    print("\n%d checks, %d failed" % (checks, len(fails)))
    if fails:
        for f in fails:
            print("  - %s" % f)
        return 1
    print("RESULT: PASS")
    return 0


if __name__ == "__main__":
    sys.exit(main())
