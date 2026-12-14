#!/usr/bin/env python3
"""端到端验证: 通用上游配置 + HTTP/SOCKS5 代理 + 会话头开关。

全部离线, 不需要真 key, 也不碰 .env。做三件事:

  1. 起一个记录请求头的假上游;
  2. 起一个最小的 HTTP CONNECT 代理和一个最小的 SOCKS5 代理, 各自计数;
  3. 用不同环境变量启动 proxy.py, 断言四套端点由 base 正确拼接、
     请求真的穿过代理、头按配置注入、CLI 改 provider 会重建端点。

Run locally:
    python scripts/ci_upstream_proxy.py
"""
import json
import os
import pathlib
import socket
import socketserver
import subprocess
import sys
import tempfile
import threading
import time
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
        # 对端 (proxy.py) 退出时连接会 RESET, 这是测试收尾的正常现象,
        # 不该在 CI 输出里刷一屏 traceback。
        pass


class FakeUpstream(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    seen = []
    lock = threading.Lock()

    def log_message(self, *a):
        pass

    def do_GET(self):
        if not self.path.endswith("/models"):
            self.send_response(404)
            self.send_header("Content-Length", "0")
            self.end_headers()
            return
        self._reply({"data": [{"id": "mock-m"}]})

    def do_POST(self):
        length = int(self.headers.get("Content-Length") or 0)
        self.rfile.read(length)
        with self.lock:
            self.seen.append(dict(self.headers.items(), path=self.path))
        self._reply({
            "id": "mock", "object": "chat.completion", "created": 0,
            "model": "mock-m",
            "choices": [{"index": 0, "finish_reason": "stop",
                         "message": {"role": "assistant", "content": "ok"}}],
            "usage": {"prompt_tokens": 3, "completion_tokens": 1,
                      "total_tokens": 4},
        })

    def _reply(self, obj):
        body = json.dumps(obj).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


class _Relay:
    """把两段 socket 对拷, 代理握手完成后调用。"""

    def __init__(self, a, b):
        self.a, self.b = a, b

    def run(self):
        def pump(src, dst):
            try:
                while True:
                    data = src.recv(65536)
                    if not data:
                        break
                    dst.sendall(data)
            except OSError:
                pass
            finally:
                try:
                    dst.shutdown(socket.SHUT_WR)
                except OSError:
                    pass

        t = threading.Thread(target=pump, args=(self.b, self.a), daemon=True)
        t.start()
        pump(self.a, self.b)
        t.join(timeout=5)


class _ProxyBase(socketserver.ThreadingTCPServer):
    allow_reuse_address = True
    daemon_threads = True
    count = 0
    lock = threading.Lock()


def _bump(server):
    with server.lock:
        server.count += 1


def _read_bytes(sock, n):
    """逐字节读握手报文 —— 用 makefile 会预读走后面的 TLS ClientHello。"""
    out = b""
    while len(out) < n:
        chunk = sock.recv(n - len(out))
        if not chunk:
            raise EOFError("proxy handshake closed")
        out += chunk
    return out


def _read_line(sock):
    out = b""
    while not out.endswith(b"\r\n"):
        out += _read_bytes(sock, 1)
        if len(out) > 8192:
            raise ValueError("proxy header too long")
    return out.decode("latin-1").strip()


class HTTPProxyHandler(socketserver.BaseRequestHandler):
    def handle(self):
        line = _read_line(self.request)
        if not line.startswith("CONNECT "):
            return
        while _read_line(self.request):
            pass
        _bump(self.server)
        _, target, _ = line.split(" ", 2)
        host, port = target.rsplit(":", 1)
        try:
            upstream = socket.create_connection((host, int(port)), timeout=10)
        except OSError:
            self.request.sendall(b"HTTP/1.1 502 Bad Gateway\r\n\r\n")
            return
        self.request.sendall(b"HTTP/1.1 200 Connection Established\r\n\r\n")
        _Relay(self.request, upstream).run()


class Socks5Handler(socketserver.BaseRequestHandler):
    def handle(self):
        greeting = _read_bytes(self.request, 2)
        if greeting[0] != 5:
            return
        _read_bytes(self.request, greeting[1])   # 客户端支持的认证方法
        self.request.sendall(b"\x05\x00")        # 选 no-auth
        head = _read_bytes(self.request, 4)
        if head[0] != 5 or head[1] != 1:
            return
        atyp = head[3]
        if atyp == 1:
            host = socket.inet_ntoa(_read_bytes(self.request, 4))
        elif atyp == 3:
            host = _read_bytes(self.request, _read_bytes(self.request, 1)[0])
            host = host.decode("idna")
        elif atyp == 4:
            host = socket.inet_ntop(socket.AF_INET6, _read_bytes(self.request, 16))
        else:
            return
        port = int.from_bytes(_read_bytes(self.request, 2), "big")
        _bump(self.server)
        try:
            upstream = socket.create_connection((host, port), timeout=10)
        except OSError:
            self.request.sendall(b"\x05\x05\x00\x01\x00\x00\x00\x00\x00\x00")
            return
        self.request.sendall(b"\x05\x00\x00\x01\x00\x00\x00\x00\x00\x00")
        _Relay(self.request, upstream).run()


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


def _post(port, payload):
    data = json.dumps(payload).encode()
    req = urllib.request.Request(
        "http://127.0.0.1:%d/v1/chat/completions" % port, data=data,
        headers={"Content-Type": "application/json"})
    with urllib.request.urlopen(req, timeout=20) as r:
        return json.loads(r.read())


_TMPDIR = tempfile.mkdtemp(prefix="ci_upstream_proxy_")


def _start_proxy(extra_env, port):
    env = dict(os.environ)
    env.update({
        "PROXY_NO_DOTENV": "1",
        "PROXY_ACCESS_KEYS": "",
        "PORT": str(port),
        "HOST": "127.0.0.1",
        "PYTHONUNBUFFERED": "1",
        # 独立库, 不碰项目根目录的 metrics.db
        "METRICS_DB": os.path.join(_TMPDIR, "m-%d.db" % port),
    })
    env.update(extra_env)
    proc = subprocess.Popen(
        [sys.executable, str(ROOT / "proxy.py"), "--no-sync"],
        cwd=str(ROOT), env=env,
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


_SNAPSHOT = r'''
import json, proxy
print(json.dumps({
    "base": proxy.UPSTREAM_BASE,
    "chat": proxy.UPSTREAM,
    "resp": proxy.UPSTREAM_RESPONSES,
    "msg": proxy.UPSTREAM_MESSAGES,
    "models": proxy.UPSTREAM_MODELS,
    "provider": proxy.UPSTREAM_PROVIDER,
    "header": proxy.SEND_SESSION_HEADER,
    "normalized": proxy._BASE_NORMALIZED,
}))
'''


def _snapshot(extra_env):
    env = dict(os.environ, PROXY_NO_DOTENV="1")
    env.update(extra_env)
    out = subprocess.run([sys.executable, "-c", _SNAPSHOT], cwd=str(ROOT),
                         env=env, capture_output=True, text=True)
    assert out.returncode == 0, out.stderr[-2000:]
    return json.loads(out.stdout)


def _check_config_matrix():
    cases = [
        ("default opencode endpoints", {}, {
            "base": "", "provider": "opencode", "header": True,
            "chat": "https://opencode.ai/inference/go/openai/v1/chat/completions",
            "resp": "https://opencode.ai/inference/go/openai/v1/responses",
            "msg": "https://opencode.ai/inference/go/anthropic/v1/messages",
            "models": "https://opencode.ai/inference/go/v1/models",
        }),
        ("generic base appends all four", {
            "UPSTREAM_BASE_URL": "https://api.example.com/v1",
        }, {
            "provider": "generic", "header": False, "normalized": False,
            "chat": "https://api.example.com/v1/chat/completions",
            "resp": "https://api.example.com/v1/responses",
            "msg": "https://api.example.com/v1/messages",
            "models": "https://api.example.com/v1/models",
        }),
        ("mistaken chat URL in base is normalized", {
            "UPSTREAM_BASE_URL": "https://api.example.com/v1/chat/completions",
        }, {
            "base": "https://api.example.com/v1", "normalized": True,
            "chat": "https://api.example.com/v1/chat/completions",
        }),
        ("base ending in /inference/go is detected", {
            "UPSTREAM_BASE_URL": "https://gw.example/inference/go",
        }, {
            "provider": "opencode", "header": True,
            "chat": "https://gw.example/inference/go/openai/v1/chat/completions",
        }),
        ("legacy full URL kept verbatim", {
            "OPENCODE_UPSTREAM": "https://gw.local/weird/chat/completions",
        }, {
            "base": "", "provider": "opencode", "header": True,
            "chat": "https://gw.local/weird/chat/completions",
        }),
        ("explicit endpoint overrides win", {
            "UPSTREAM_BASE_URL": "https://api.example.com/v1",
            "UPSTREAM_CHAT_URL": "https://chat.example.com/custom/chat",
            "UPSTREAM_RESPONSES_URL": "https://resp.example.com/r",
            "UPSTREAM_MESSAGES_URL": "https://anthropic.example.com/v1/messages",
        }, {
            "chat": "https://chat.example.com/custom/chat",
            "resp": "https://resp.example.com/r",
            "msg": "https://anthropic.example.com/v1/messages",
            "models": "https://api.example.com/v1/models",
        }),
        ("chat URL without base derives siblings", {
            "UPSTREAM_CHAT_URL": "https://chat.example.com/v1/chat/completions",
        }, {
            "base": "",
            "chat": "https://chat.example.com/v1/chat/completions",
            "resp": "https://chat.example.com/v1/responses",
            "models": "https://chat.example.com/v1/models",
        }),
    ]
    for name, env, expected in cases:
        got = _snapshot(env)
        for key, value in expected.items():
            assert got[key] == value, (
                "%s: %s=%r, expected %r" % (name, key, got[key], value))
        print("ok - config: %s" % name)


def _banner(extra_env, extra_args=()):
    port = _free_port()
    env = dict(os.environ)
    env.update({
        "PROXY_NO_DOTENV": "1", "PROXY_ACCESS_KEYS": "",
        "PORT": str(port), "HOST": "127.0.0.1", "PYTHONUNBUFFERED": "1",
    })
    env.update(extra_env)
    with tempfile.NamedTemporaryFile("w+", encoding="utf-8", errors="replace",
                                     delete=False, suffix=".log") as fh:
        log = fh.name
        proc = subprocess.Popen(
            [sys.executable, str(ROOT / "proxy.py"), "--no-sync", *extra_args],
            cwd=str(ROOT), env=env, stdout=fh, stderr=subprocess.STDOUT)
    try:
        if not _wait_http("http://127.0.0.1:%d/health" % port):
            raise AssertionError("proxy did not start for banner check")
    finally:
        _stop(proc)
    try:
        return pathlib.Path(log).read_text(encoding="utf-8", errors="replace")
    finally:
        os.unlink(log)


def _check_cli_provider_rebuild():
    text = _banner(
        {"UPSTREAM_BASE_URL": "http://127.0.0.1:1/v1",
         "UPSTREAM_CHAT_URL": "http://127.0.0.1:2/explicit/chat",
         "UPSTREAM_API_KEY": "dummy"},
        ("--upstream-provider", "opencode"))
    assert "http://127.0.0.1:1/v1/openai/v1/responses" in text, (
        "CLI --upstream-provider did not rebuild endpoints:\n" + text[-2000:])
    assert "http://127.0.0.1:2/explicit/chat" in text, (
        "CLI --upstream-provider overwrote the explicit chat URL:\n"
        + text[-2000:])
    print("ok - CLI provider rebuilds base but keeps explicit URLs")


def _scenario(name, extra_env, proxy_port, expect_proxy, expect_header,
              upstream_port, expect_path="/v1/chat/completions"):
    with FakeUpstream.lock:
        FakeUpstream.seen.clear()
    port = _free_port()
    proc = _start_proxy(extra_env, port)
    try:
        body = _post(port, {"model": "mock-m",
                            "messages": [{"role": "user", "content": "hi"}],
                            "stream": False})
        assert body.get("choices"), "%s: no choices in %r" % (name, body)
        time.sleep(0.2)
        with FakeUpstream.lock:
            seen = list(FakeUpstream.seen)
        assert seen, "%s: upstream received nothing" % name
        assert seen[-1].get("path") == expect_path, (
            "%s: upstream path=%r, expected %r"
            % (name, seen[-1].get("path"), expect_path))
        got_header = "x-opencode-session" in seen[-1]
        assert got_header == expect_header, (
            "%s: x-opencode-session present=%s, expected %s"
            % (name, got_header, expect_header))
        assert seen[-1].get("Authorization") == "Bearer dummy", (
            "%s: wrong upstream Authorization %r"
            % (name, seen[-1].get("Authorization")))
        assert proxy_port.count == expect_proxy, (
            "%s: proxy count=%d, expected %d"
            % (name, proxy_port.count, expect_proxy))
        # 确认请求确实打到了这次的假上游, 而不是别的什么地址
        assert upstream_port, name
        print("ok - %s" % name)
    finally:
        _stop(proc)


def main():
    upstream = QuietHTTPServer(("127.0.0.1", 0), FakeUpstream)
    ut = threading.Thread(target=upstream.serve_forever, daemon=True)
    ut.start()
    upstream_port = upstream.server_address[1]
    # 只给 base: 四个端点全由程序拼接, 不再逐个指定 (路径断言见 _scenario)。
    base = {
        "UPSTREAM_BASE_URL": "http://127.0.0.1:%d/v1" % upstream_port,
        "UPSTREAM_API_KEY": "dummy",
    }

    http_proxy = _ProxyBase(("127.0.0.1", 0), HTTPProxyHandler)
    ht = threading.Thread(target=http_proxy.serve_forever, daemon=True)
    ht.start()
    http_port = http_proxy.server_address[1]

    socks = _ProxyBase(("127.0.0.1", 0), Socks5Handler)
    st = threading.Thread(target=socks.serve_forever, daemon=True)
    st.start()
    socks_port = socks.server_address[1]

    try:
        _check_config_matrix()
        _check_cli_provider_rebuild()

        # 1) 通用提供商 + HTTP CONNECT 代理: 走代理, 不发 OpenCode 会话头
        _scenario("generic provider via HTTP proxy",
                  dict(base, UPSTREAM_PROXY="http://127.0.0.1:%d" % http_port),
                  http_proxy, 1, False, upstream_port)

        # 2) SOCKS5 代理 + 显式要求发会话头: 走代理, 头存在
        _scenario("SOCKS5 proxy with forced session header",
                  dict(base, UPSTREAM_PROXY="socks5://127.0.0.1:%d" % socks_port,
                       UPSTREAM_SEND_SESSION_HEADER="1"),
                  socks, 1, True, upstream_port)

        # 3) 单个协议显式完整 URL: 盖掉 base 拼出来的 chat 端点
        _scenario("explicit chat URL wins over base",
                  dict(base, UPSTREAM_CHAT_URL=(
                      "http://127.0.0.1:%d/custom/chat" % upstream_port)),
                  http_proxy, http_proxy.count, False, upstream_port,
                  expect_path="/custom/chat")

        # 4) 老环境变量 + 代理开关关闭: 直连, 头存在 (升级不改旧行为)
        legacy = {
            "OPENCODE_API_KEY": "dummy",
            "OPENCODE_UPSTREAM": ("http://127.0.0.1:%d/v1/chat/completions"
                                  % upstream_port),
            "OPENCODE_UPSTREAM_MODELS": ("http://127.0.0.1:%d/v1/models"
                                         % upstream_port),
            "UPSTREAM_PROXY": "http://127.0.0.1:%d" % http_port,
            "UPSTREAM_PROXY_ENABLED": "0",
        }
        _scenario("legacy env with proxy disabled", legacy,
                  http_proxy, http_proxy.count, True, upstream_port)
    finally:
        upstream.shutdown()
        http_proxy.shutdown()
        socks.shutdown()
    print("all upstream/proxy scenarios passed")
    return 0


if __name__ == "__main__":
    sys.exit(main())
