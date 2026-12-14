#!/usr/bin/env python3
"""端到端验证: 超时分层 / TCP 保活 / 上游熔断 / 连接池指标。

全部离线, 不需要真 key, 也不碰 .env。用一个可切换行为的假上游来模拟:

  * slow_head   迟迟不回响应头    -> 首字 (ttft) 超时 -> 504
  * slow_stream 吐一个 chunk 后停 -> 流内 idle 超时 -> 504
  * fail503     一律 503          -> 触发熔断, 冷却期 503 + Retry-After

另有静态检查: 建连后 SO_KEEPALIVE 是否真的打开; /api/summary 的 pool
指标字段是否齐全。

Run locally:
    python scripts/ci_upstream_resilience.py
"""
import json
import os
import pathlib
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

ROOT = pathlib.Path(__file__).resolve().parent.parent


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


class QuietHTTPServer(ThreadingHTTPServer):
    daemon_threads = True

    def handle_error(self, request, client_address):
        # 对端 (proxy.py) 超时断开后, 假上游还在写, 会抛 BrokenPipe。
        # 这是测试的预期现象, 不该在 CI 输出里刷 traceback。
        pass


class FakeUpstream(BaseHTTPRequestHandler):
    """可切换行为的假上游。mode 由测试在主进程里直接改。"""

    protocol_version = "HTTP/1.1"
    mode = "normal"

    def log_message(self, *a):
        pass

    def do_GET(self):
        self._reply_json({"data": [{"id": "mock-m"}]})

    def do_POST(self):
        length = int(self.headers.get("Content-Length") or 0)
        try:
            self.rfile.read(length)
        except Exception:
            pass
        mode = type(self).mode
        if mode == "fail503":
            self._reply_json({"error": {"message": "mock upstream down"}},
                             status=503)
            return
        if mode == "slow_head":
            # 超过 proxy 的 --timeout-ttft, 让它在等响应头时断开。
            time.sleep(3.0)
            self._reply_json({"ok": True})
            return
        if mode == "slow_stream":
            self._stream_then_stall()
            return
        if mode == "close_conn":
            # 显式声明 Connection: close, 让代理知道这条连接不能复用。
            body = json.dumps({"ok": True}).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Connection", "close")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            self.close_connection = True
            return
        self._reply_json({"ok": True})

    def _reply_json(self, payload, status=200):
        body = json.dumps(payload).encode()
        try:
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
        except (BrokenPipeError, ConnectionResetError):
            pass

    def _stream_then_stall(self):
        chunk = (b'data: {"id":"x","object":"chat.completion.chunk",'
                 b'"choices":[{"index":0,"delta":{"content":"a"}}]}\n\n')
        try:
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.send_header("Cache-Control", "no-cache")
            self.send_header("Transfer-Encoding", "chunked")
            self.end_headers()
            self.wfile.write(b"%X\r\n%s\r\n" % (len(chunk), chunk))
            self.wfile.flush()
            # 一个 chunk 之后长时间没数据 -> 触发 idle 超时
            time.sleep(3.0)
            self.wfile.write(b"0\r\n\r\n")
            self.wfile.flush()
        except (BrokenPipeError, ConnectionResetError):
            pass


def _free_port():
    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    port = s.getsockname()[1]
    s.close()
    return port


def _wait_http(url, timeout=40.0):
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        try:
            with urllib.request.urlopen(url, timeout=2) as r:
                if r.status == 200:
                    return True
        except Exception as e:                       # noqa: BLE001
            last = e
        time.sleep(0.2)
    print("timed out waiting for %s (%s)" % (url, last))
    return False


_TMPDIR = tempfile.mkdtemp(prefix="ci_resilience_")


def _start_proxy(extra_env, port, extra_args, sync=False):
    env = dict(os.environ)
    env.update({
        "PROXY_NO_DOTENV": "1",
        "PROXY_ACCESS_KEYS": "",
        "PORT": str(port),
        "HOST": "127.0.0.1",
        "PYTHONUNBUFFERED": "1",
        # 每个场景一个独立库: 既不会污染项目的 metrics.db, 也避免上一次
        # 测试留下的模型目录/请求记录影响这次的断言。
        "METRICS_DB": os.path.join(_TMPDIR, "m-%d.db" % port),
    })
    env.update(extra_env)
    argv = [sys.executable, str(ROOT / "proxy.py")]
    if not sync:
        argv.append("--no-sync")
    argv += extra_args
    proc = subprocess.Popen(
        argv, cwd=str(ROOT), env=env,
        stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
        text=True, errors="replace")
    if not _wait_http("http://127.0.0.1:%d/health" % port):
        out = proc.stdout.read() if proc.stdout else ""
        proc.terminate()
        raise AssertionError("proxy did not start:\n" + out[-2000:])
    return proc


def _stop(proc):
    if proc.poll() is None:
        proc.terminate()
        try:
            proc.wait(timeout=8)
        except subprocess.TimeoutExpired:
            proc.kill()


def _post(port, payload, timeout=20.0):
    """POST 一次 chat。返回 (status, body_bytes, headers_dict)。

    上游返回 4xx/5xx 时 urllib 抛 HTTPError, 那正好是我们要断言的响应。
    """
    data = json.dumps(payload).encode()
    req = urllib.request.Request(
        "http://127.0.0.1:%d/v1/chat/completions" % port, data=data,
        headers={"Content-Type": "application/json"})
    try:
        with urllib.request.urlopen(req, timeout=timeout) as r:
            return r.status, r.read(), dict(r.headers)
    except urllib.error.HTTPError as e:
        return e.code, e.read(), dict(e.headers)


def _summary(port):
    with urllib.request.urlopen(
            "http://127.0.0.1:%d/api/summary" % port, timeout=10) as r:
        return json.loads(r.read())


# ---------------------------------------------------------------- 各项检查

def _check_keepalive(upstream_port):
    """建连后 SO_KEEPALIVE 必须真的打开。"""
    env = dict(os.environ, PROXY_NO_DOTENV="1")
    code = (
        "import json, socket, proxy\n"
        "c = proxy._new_upstream_connection("
        "'http://127.0.0.1:%d/v1/chat/completions')\n"
        "c.connect()\n"
        "v = c.sock.getsockopt(socket.SOL_SOCKET, socket.SO_KEEPALIVE)\n"
        "print(json.dumps({'keepalive': v}))\n"
        "c.close()\n" % upstream_port)
    out = subprocess.run([sys.executable, "-c", code], cwd=str(ROOT),
                         env=env, capture_output=True, text=True)
    assert out.returncode == 0, out.stderr[-2000:]
    got = json.loads(out.stdout)["keepalive"]
    assert got == 1, "SO_KEEPALIVE not enabled (got %r)" % got
    print("ok - SO_KEEPALIVE enabled on upstream connections")


def _check_ttft_timeout(upstream_port):
    """响应头迟迟不来 -> 504, 且错误里点名 ttft。"""
    port = _free_port()
    proc = _start_proxy({
        "UPSTREAM_BASE_URL": "http://127.0.0.1:%d/v1" % upstream_port,
        "UPSTREAM_API_KEY": "dummy",
        "UPSTREAM_PROVIDER": "generic",
    }, port, ["--timeout-connect", "2", "--timeout-ttft", "1"])
    try:
        FakeUpstream.mode = "slow_head"
        t = time.time()
        status, body, _h = _post(port, {"model": "m",
                                        "messages": [{"role": "user",
                                                      "content": "hi"}]},
                                 timeout=15)
        elapsed = time.time() - t
        assert status == 504, "expected 504, got %s: %s" % (status, body[:300])
        text = body.decode("utf-8", "replace")
        assert "ttft timeout" in text, "error should name ttft: " + text[:300]
        assert elapsed < 2.6, "ttft timeout did not fire fast: %.2fs" % elapsed
        print("ok - ttft timeout -> 504 after %.2fs" % elapsed)
    finally:
        FakeUpstream.mode = "normal"
        _stop(proc)


def _check_idle_timeout(upstream_port):
    """流式吐一个 chunk 后停住 -> idle 超时记为 504 并被统计。"""
    port = _free_port()
    proc = _start_proxy({
        "UPSTREAM_BASE_URL": "http://127.0.0.1:%d/v1" % upstream_port,
        "UPSTREAM_API_KEY": "dummy",
        "UPSTREAM_PROVIDER": "generic",
    }, port, ["--timeout-connect", "2", "--timeout-ttft", "2",
              "--timeout-idle", "1"])
    try:
        FakeUpstream.mode = "slow_stream"
        req = urllib.request.Request(
            "http://127.0.0.1:%d/v1/chat/completions" % port,
            data=json.dumps({"model": "m", "stream": True,
                             "messages": [{"role": "user",
                                           "content": "hi"}]}).encode(),
            headers={"Content-Type": "application/json"})
        try:
            with urllib.request.urlopen(req, timeout=15) as r:
                r.read()
        except Exception:
            # 流被代理截断, 客户端读失败是预期的 —— 真正要断言的
            # 是代理侧把它记成了 idle 超时。
            pass
        deadline = time.time() + 5
        idle = 0
        while time.time() < deadline:
            pool = _summary(port).get("pool") or {}
            idle = (pool.get("timeouts") or {}).get("idle", 0)
            if idle:
                break
            time.sleep(0.2)
        assert idle >= 1, "idle timeout not recorded: %s" % json.dumps(pool)
        assert pool.get("failures", 0) >= 1, "failure not counted"
        print("ok - stream idle timeout recorded (idle=%d)" % idle)
    finally:
        FakeUpstream.mode = "normal"
        _stop(proc)


def _check_breaker(upstream_port):
    """连续失败 -> 熔断快速失败 -> 冷却后半开并恢复。"""
    port = _free_port()
    proc = _start_proxy({
        "UPSTREAM_BASE_URL": "http://127.0.0.1:%d/v1" % upstream_port,
        "UPSTREAM_API_KEY": "dummy",
        "UPSTREAM_PROVIDER": "generic",
    }, port, ["--timeout-connect", "2", "--timeout-ttft", "5",
              "--breaker-threshold", "2", "--breaker-open", "3"])
    payload = {"model": "m", "messages": [{"role": "user", "content": "hi"}]}
    try:
        FakeUpstream.mode = "fail503"
        s1, _b, _h = _post(port, payload)
        s2, _b, _h = _post(port, payload)
        assert s1 == 503 and s2 == 503, (s1, s2)

        # 第 3 次应当被熔断器挡在本地, 带 Retry-After 且区分于上游错误。
        s3, body3, h3 = _post(port, payload)
        text3 = body3.decode("utf-8", "replace")
        assert s3 == 503, "expected circuit-open 503, got %s" % s3
        assert "circuit open" in text3, "not a circuit-open response: " + text3
        assert h3.get("Retry-After"), "missing Retry-After header: %s" % h3
        print("ok - breaker opens after 2 failures (Retry-After=%s)"
              % h3.get("Retry-After"))

        # 冷却到期 + 上游恢复 -> 半开探测应成功并关闭熔断。
        FakeUpstream.mode = "normal"
        time.sleep(3.4)
        s4, body4, _h4 = _post(port, payload)
        assert s4 == 200, "expected recovery 200, got %s: %s" % (
            s4, body4[:300])
        pool = _summary(port).get("pool") or {}
        br = pool.get("breaker") or {}
        assert br.get("state") == "closed", "breaker should be closed: %s" % br
        assert br.get("opened", 0) >= 1, "breaker never opened"
        print("ok - breaker half-opens and recovers")
    finally:
        FakeUpstream.mode = "normal"
        _stop(proc)


def _check_metrics(upstream_port):
    """pool 指标字段齐全且数值自洽。"""
    port = _free_port()
    proc = _start_proxy({
        "UPSTREAM_BASE_URL": "http://127.0.0.1:%d/v1" % upstream_port,
        "UPSTREAM_API_KEY": "dummy",
        "UPSTREAM_PROVIDER": "generic",
    }, port, [])
    try:
        FakeUpstream.mode = "normal"
        for _ in range(3):
            status, _b, _h = _post(port,
                                   {"model": "m",
                                    "messages": [{"role": "user",
                                                  "content": "hi"}]})
            assert status == 200, status
        pool = _summary(port).get("pool") or {}
        for key in ("idle", "reused", "created", "requests", "failures",
                    "retries", "timeouts", "reuse_rate", "failure_rate",
                    "breaker"):
            assert key in pool, "missing metric %r in %s" % (key, pool)
        for key in ("connect", "ttft", "idle", "body"):
            assert key in pool["timeouts"], "missing timeout bucket %r" % key
        assert pool["requests"] >= 3, pool
        assert 0.0 <= pool["failure_rate"] <= 1.0, pool
        assert 0.0 <= pool["reuse_rate"] <= 1.0, pool
        print("ok - pool metrics exposed: requests=%d reuse=%.0f%% failures=%d"
              % (pool["requests"], pool["reuse_rate"] * 100, pool["failures"]))
    finally:
        _stop(proc)


def _check_catalog_commit(upstream_port):
    """同步完的模型目录必须立刻能被 /api/models 读到。

    面板走的是独立只读连接 (mode=ro), 读不到未提交的事务 —— 如果
    upsert_models 只标脏不 commit, 启动后的模型下拉会空一段时间。
    """
    port = _free_port()
    proc = _start_proxy({
        "UPSTREAM_BASE_URL": "http://127.0.0.1:%d/v1" % upstream_port,
        "UPSTREAM_API_KEY": "dummy",
        "UPSTREAM_PROVIDER": "generic",
    }, port, [], sync=True)
    try:
        FakeUpstream.mode = "normal"
        ms = json.loads(urllib.request.urlopen(
            "http://127.0.0.1:%d/api/models" % port, timeout=10).read())
        assert isinstance(ms, list) and ms, (
            "catalog empty right after sync (commit missing?): %r" % ms)
        print("ok - catalog visible right after sync (%d rows)" % len(ms))
    finally:
        _stop(proc)


def _check_connection_close(upstream_port):
    """上游说 Connection: close 时, 连接不能放回池。"""
    port = _free_port()
    proc = _start_proxy({
        "UPSTREAM_BASE_URL": "http://127.0.0.1:%d/v1" % upstream_port,
        "UPSTREAM_API_KEY": "dummy",
        "UPSTREAM_PROVIDER": "generic",
    }, port, [])
    try:
        FakeUpstream.mode = "close_conn"
        for _ in range(2):
            st, _b, _h = _post(port, {"model": "m",
                                      "messages": [{"role": "user",
                                                    "content": "hi"}]})
            assert st == 200, st
        pool = _summary(port).get("pool") or {}
        assert pool.get("reused", 0) == 0, (
            "connection with Connection: close was pooled: %s" % pool)
        assert pool.get("created", 0) >= 2, pool
        print("ok - Connection: close is not pooled (created=%d reused=%d)"
              % (pool["created"], pool["reused"]))
    finally:
        FakeUpstream.mode = "normal"
        _stop(proc)


def main():
    upstream_port = _free_port()
    srv = QuietHTTPServer(("127.0.0.1", upstream_port), FakeUpstream)
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    try:
        _check_keepalive(upstream_port)
        _check_ttft_timeout(upstream_port)
        _check_idle_timeout(upstream_port)
        _check_breaker(upstream_port)
        _check_metrics(upstream_port)
        _check_catalog_commit(upstream_port)
        _check_connection_close(upstream_port)
    finally:
        srv.shutdown()
        srv.server_close()
    print("all resilience scenarios passed")


if __name__ == "__main__":
    main()
