#!/usr/bin/env python3
"""端到端验证请求明细的分页与时间过滤。

背景: 面板原来固定 `limit=200` 且完全忽略时间范围下拉, 数据一多, 早期
记录就被最近几百条挤出窗口 —— 实际踩过一次: 某个模型的 19 条记录全部
落在最近 200 条之外, 面板上看起来像"这个模型从来没被请求过"。

覆盖:
  1. limit + offset 翻页不重叠, 总数走响应头 X-Total-Count
  2. hours 真的生效(老数据被排除), 不再是一个不生效的摆设
  3. model / status 过滤与总数同口径
  4. offset 越界返回空数组, 不报错
  5. 面板 HTML 里有分页控件, 且默认每页 50

Run locally:
    python scripts/ci_pagination.py
"""
import json
import os
import pathlib
import socket
import subprocess
import sys
import tempfile
import time
import urllib.request

ROOT = pathlib.Path(__file__).resolve().parent.parent
os.environ["PROXY_NO_DOTENV"] = "1"
sys.path.insert(0, str(ROOT))

import proxy  # noqa: E402


def _free_port():
    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    port = s.getsockname()[1]
    s.close()
    return port


def _seed(db_path):
    """造 7 条记录: model-a 3 条(含 1 条 2 小时前), model-b 4 条(2 条失败)。"""
    st = proxy.Store(db_path)
    now = time.time()
    cases = [
        ("model-a", 200, now - 7200, "old-a"),
        ("model-a", 200, now - 60, "new-a1"),
        ("model-a", 200, now - 30, "new-a2"),
        ("model-b", 200, now - 20, "new-b1"),
        ("model-b", 200, now - 10, "new-b2"),
        ("model-b", 500, now - 5, "err-b1"),
        ("model-b", 502, now - 1, "err-b2"),
    ]
    for model, status, ts, rid in cases:
        rowid = st.begin(rid=rid, ts=ts, model=model, stream=True,
                         sid="ses_" + rid, key_id="key_test")
        st.finish(rowid, status=status, prompt_tokens=100, output_tokens=10,
                  cached_tokens=0, duration_ms=1000.0)
    st.flush()
    st.close()


def _wait(url, timeout=40.0):
    deadline = time.time() + timeout
    while time.time() < deadline:
        try:
            with urllib.request.urlopen(url, timeout=2) as r:
                if r.status == 200:
                    return True
        except Exception:
            pass
        time.sleep(0.2)
    return False


def _get(port, query):
    url = "http://127.0.0.1:%d/api/requests?%s" % (port, query)
    with urllib.request.urlopen(url, timeout=10) as r:
        total = r.headers.get("X-Total-Count")
        return r.status, total, json.loads(r.read())


def check():
    tmp = tempfile.mkdtemp(prefix="ci_pagination_")
    db = os.path.join(tmp, "metrics.db")
    _seed(db)

    port = _free_port()
    env = dict(os.environ)
    env.update({
        "PROXY_NO_DOTENV": "1",
        "PROXY_ACCESS_KEYS": "",
        "PORT": str(port),
        "HOST": "127.0.0.1",
        "METRICS_DB": db,
        "PYTHONUNBUFFERED": "1",
        "UPSTREAM_BASE_URL": "http://127.0.0.1:1/v1",
        "UPSTREAM_API_KEY": "dummy",
    })
    proc = subprocess.Popen(
        [sys.executable, str(ROOT / "proxy.py"), "--no-sync"],
        cwd=str(ROOT), env=env,
        stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
        text=True, errors="replace")
    try:
        if not _wait("http://127.0.0.1:%d/health" % port):
            out = proc.stdout.read() if proc.stdout else ""
            raise AssertionError("proxy did not start:\n" + out[-1500:])

        st, total, rows = _get(port, "limit=3&offset=0")
        assert st == 200 and total == "7", (st, total)
        assert len(rows) == 3, rows
        assert rows[0]["rid"] == "err-b2", "newest first: %s" % rows[0]["rid"]
        print("ok - page 1: 3/7 rows, newest first")

        _st, total2, rows2 = _get(port, "limit=3&offset=3")
        assert total2 == "7" and len(rows2) == 3, (total2, len(rows2))
        assert not ({x["rid"] for x in rows} & {x["rid"] for x in rows2}), \
            "pages overlap"
        print("ok - page 2: 3/7 rows, no overlap with page 1")

        _st, total3, rows3 = _get(port, "limit=3&offset=6")
        assert total3 == "7" and len(rows3) == 1, (total3, len(rows3))
        print("ok - page 3: last row of 7")

        _st, total4, rows4 = _get(port, "limit=3&offset=999")
        assert total4 == "7" and rows4 == [], (total4, rows4)
        print("ok - offset past the end returns [] without error")

        _st, total5, _r5 = _get(port, "limit=50&model=model-a")
        assert total5 == "3", total5
        _st, total6, _r6 = _get(port, "limit=50&status=err")
        assert total6 == "2", total6
        print("ok - model/status filters share the same total")

        _st, total7, _r7 = _get(port, "limit=50&hours=1")
        assert total7 == "6", (
            "hours=1 should drop the 2-hour-old row, got %s" % total7)
        _st, total8, _r8 = _get(port, "limit=50&hours=0")
        assert total8 == "7", total8
        print("ok - hours filter really applies (1h -> 6 of 7)")

        html = urllib.request.urlopen(
            "http://127.0.0.1:%d/" % port, timeout=10).read().decode("utf-8")
        for probe, why in (("pg-prev", "prev button"),
                           ("pg-next", "next button"),
                           ("class=\"pager\"", "pager container"),
                           ("const PAGE = 50", "default page size")):
            assert probe in html, "panel lacks %s" % why
        assert "offset=" in html, "panel never sends offset"
        assert "X-Total-Count" in html, "panel never reads the total header"
        print("ok - panel ships pager controls and a 50-row default")
    finally:
        if proc.poll() is None:
            proc.terminate()
            try:
                proc.wait(timeout=8)
            except subprocess.TimeoutExpired:
                proc.kill()


if __name__ == "__main__":
    check()
    print("all pagination scenarios passed")
