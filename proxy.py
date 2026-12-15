#!/usr/bin/env python3
"""
OpenCode Go -> OpenAI 兼容本地转发层  (v4)

变更要点 (v4)
    * 指标落 SQLite (默认 metrics.db), 进程重启不丢历史
    * 模型不写死: 启动时从上游 /v1/models 拉取目录, 落库缓存;
      任意 model id 原样透传, 面板按模型分组统计
    * 多模态: 识别 text / image / audio / video 输入, 统计图片数量;
      图片签名对 base64 data URL 只做"长度+首段摘要", 避免大对象拖慢
    * 面板支持按模型 / 状态筛选, 展示逐模型命中率
    * 多个上游 key: serial (用完一个换下一个) / balance (按会话粘性分摊),
      401/402/429 自动淘汰 + 冷却 + 面板手动启停, 明细可按 key 过滤
    * 上游 key 只在服务端: 客户端不能自带, Authorization 只表示访问口令
      (未启用鉴权时直接忽略), 任何客户端头都不会被当作上游 key 转发

启动
    UPSTREAM_API_KEY=oc_sk_xxx python proxy.py [--port 8787] [--db metrics.db]
    UPSTREAM_API_KEYS="main=oc_sk_a, backup=oc_sk_b" \
        UPSTREAM_KEY_MODE=balance python proxy.py

    # 指向别的上游服务 (只给 base, 各协议端点由程序拼接), 经 Clash 代理出网
    UPSTREAM_BASE_URL=https://api.example.com/v1 \
    UPSTREAM_API_KEY=sk-xxx UPSTREAM_PROVIDER=generic \
    UPSTREAM_PROXY=socks5://127.0.0.1:7890 python proxy.py

    # 某个协议另指完整 URL (优先于 base 拼接)
    UPSTREAM_BASE_URL=https://api.example.com/v1 \
    UPSTREAM_MESSAGES_URL=https://anthropic.example.com/v1/messages \
    python proxy.py

面板
    http://127.0.0.1:8787/
    /api/summary?hours=24&model=xxx
    /api/requests?limit=200&model=xxx&status=err&key=key_ab12cd34
    /api/keys?hours=24           # 上游 key 状态与用量
    /api/models
    /api/breakdown?hours=24     # 逐模型聚合
    /api/export.csv             # 明细导出
    /health                     # 存活探针, 不打上游

在 WorkBuddy 的 models.json 里填
    url:              http://127.0.0.1:8787/v1/chat/completions
    useCustomProtocol: true
    模型 id 与 OpenCode Go 模型名一致 (如 deepseek-v4.1-flash)

指标口径
    首字 TTFT : 向上游发出请求 -> 收到第一个有实际内容的 delta
    持续时间  : 请求发起 -> 完整返回
    缓存命中  : usage.prompt_tokens_details.cached_tokens
    命中率    : 缓存命中 / 输入 prompt_tokens
    流式会自动注入 stream_options.include_usage=true, 否则上游不吐 usage
"""

# 让注解变成字符串, 不参与运行时求值。
# 原因: 下面用了 tuple[...] / dict[...] 这类 PEP 585 写法, 它们在 3.9 之前
# 会在**定义函数时**就抛 TypeError: 'type' object is not subscriptable ——
# 也就是说 3.8 上连 import 都过不去, 而不是等到调用才报错。
# 这一行让代码在 3.8 上照常运行, 同时不必把注解改成 typing.Tuple。
from __future__ import annotations

import argparse
import base64
import csv
import hashlib
import hmac
import http.client
import io
import json
import os
import queue
import re
import socket
import sqlite3
import ssl
import struct
import subprocess
import sys
import threading
import time
import urllib.parse
import urllib.request
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


def _load_dotenv(path=None):
    """把项目根目录的 .env 读进 os.environ。返回实际读到的键值。

    为什么这件事必须在 proxy.py 里做, 而不是只交给 start.sh / start.bat:
        开机自启 (Startup 文件夹 / systemd / launchd) 都是**直接执行
        proxy.py**, 不经过任何启动脚本。曾实测过: 自启的服务正常起来、
        /health 返回 200, 但没读到 key, 于是每个请求都 401 —— 界面上看
        是"服务在跑", 实际完全不可用。把加载放进程序本身, 所有启动路径
        (双击、脚本、自启、容器) 就只有一份逻辑。

    已存在的环境变量优先, 不覆盖:
        命令行 / 系统环境是用户当下的显式意图, .env 只是默认值。
        反过来的话, 想临时覆盖端口就得先改文件。

    解析规则尽量保守 —— 只做 shell 风格的最小子集, 不追求完整:
        KEY=value        空格包起来的引号会剥掉
        export KEY=value 前缀忽略
        # 开头          注释
        值里的 # 不当作注释: 口令里出现 # 是常见的, 截断它会造成
        一个"看起来设对了但永远对不上"的鉴权故障。

    PROXY_NO_DOTENV=1 时不读, 直接返回空:
        CI 脚本会以项目根目录为 cwd 启动 proxy.py 来测鉴权和日志, 而部署
        机器上同目录就躺着生产 .env。那份 .env 里的 PROXY_ACCESS_KEYS
        会让本该"不带 key 也应放行"的用例全部 401 —— 代码是对的, 测出来
        却是红的。测试必须能和部署配置隔离, 这个开关就是那个边界。
    """
    if os.environ.get("PROXY_NO_DOTENV"):
        return {}
    env_path = path or os.path.join(
        os.path.dirname(os.path.abspath(__file__)), ".env")
    if not os.path.isfile(env_path):
        return {}
    loaded = {}
    try:
        with open(env_path, "r", encoding="utf-8-sig", errors="replace") as fh:
            for line in fh:
                line = line.strip()
                if not line or line.startswith("#"):
                    continue
                if line.startswith("export "):
                    line = line[7:].lstrip()
                if "=" not in line:
                    continue
                k, v = line.split("=", 1)
                k = k.strip()
                v = v.strip()
                if len(v) >= 2 and v[0] == v[-1] and v[0] in ("'", '"'):
                    v = v[1:-1]
                if not k:
                    continue
                loaded[k] = v
                # 不覆盖已有值: 显式环境优先于 .env
                if k not in os.environ:
                    os.environ[k] = v
    except OSError:
        return {}
    return loaded


# 必须在下面读取上游地址之前执行。
_DOTENV = _load_dotenv()


def _env_first(*names: str) -> str:
    """返回第一个非空环境变量的值。

    通用名 (UPSTREAM_*) 写在前面, 老名 (OPENCODE_*) 写在后面:
    两者都配时以通用名为准; 老用户只设了 OPENCODE_* 时行为不变。
    """
    for name in names:
        value = (os.environ.get(name) or "").strip()
        if value:
            return value
    return ""


_DEFAULT_UPSTREAM = "https://opencode.ai/inference/go/openai/v1/chat/completions"
_DEFAULT_MODELS = "https://opencode.ai/inference/go/v1/models"
_DEFAULT_BASE = "https://opencode.ai/inference/go"

# 从 base 拼端点时用的路径模板。OpenCode 网关的三套协议不在同一层:
# chat/responses 在 openai/v1 下, messages 在 anthropic/v1 下, 模型目录在 v1 下。
# 通用服务则假定 base 自带版本段 (如 https://api.example.com/v1), 端点直接接上。
_ENDPOINT_PATHS = {
    "opencode": {
        "chat": "/openai/v1/chat/completions",
        "responses": "/openai/v1/responses",
        "messages": "/anthropic/v1/messages",
        "models": "/v1/models",
    },
    "generic": {
        "chat": "/chat/completions",
        "responses": "/responses",
        "messages": "/messages",
        "models": "/models",
    },
}

_ENDPOINT_OVERRIDES = {
    # 显式完整 URL 优先于 base 拼接。chat 也给了新名: 只换某一个协议时
    # 不必为了改 chat 而把另外三个端点也重配一遍。
    "chat": _env_first("UPSTREAM_CHAT_URL"),
    "responses": _env_first("UPSTREAM_RESPONSES_URL",
                            "OPENCODE_UPSTREAM_RESPONSES"),
    "messages": _env_first("UPSTREAM_MESSAGES_URL",
                           "OPENCODE_UPSTREAM_MESSAGES"),
    "models": _env_first("UPSTREAM_MODELS_URL",
                         "OPENCODE_UPSTREAM_MODELS"),
}


def _normalize_base(url: str) -> tuple:
    """误把完整 chat 地址填进 UPSTREAM_BASE_URL 时还原成 base。

    返回 (base, 是否改写过)。老用户照着旧变量名复制过来是常见误操作,
    静默拼出 .../v1/chat/completions/chat/completions 很难排查。
    """
    parts = urllib.parse.urlsplit((url or "").strip())
    path = parts.path.rstrip("/")
    changed = False
    for suffix in ("/openai/v1/chat/completions", "/chat/completions",
                   "/completions"):
        if path.endswith(suffix):
            path = path[:-len(suffix)]
            changed = True
            break
    # OpenCode 完整地址剥掉叶子后还剩 openai/v1, 那层属于端点模板,
    # 不剥会在拼接时重复一次。
    if path.endswith("/openai/v1"):
        path = path[:-len("/openai/v1")]
        changed = True
    return urllib.parse.urlunsplit(
        (parts.scheme, parts.netloc, path.rstrip("/"), "", "")), changed


def _endpoint_urls(base: str, provider: str) -> dict:
    """按提供商从 base 拼出四个端点; 显式覆盖由调用方处理。"""
    tpl = _ENDPOINT_PATHS.get(provider, _ENDPOINT_PATHS["generic"])
    root = base.rstrip("/")
    return {name: root + path for name, path in tpl.items()}


def _sibling_url(url: str, leaf: str) -> str:
    """把 chat 端点换成同级的响应端点。

    chat 端点的形状是 <prefix>/chat/completions, 响应端点是
    <prefix>/responses —— 注意少了 chat 这一段, 所以"只换最后一个叶子"
    会得到 /v1/chat/responses 这种不存在的路径。先按已知后缀整体替换,
    认不出来才退回换叶子, 这样老变量里的自定义完整地址也不会失效。
    """
    parts = urllib.parse.urlsplit(url)
    path = parts.path.rstrip("/")
    # 不用 for/else: 这里的 else 会被读成 if 的分支, 而它其实是"循环没
    # break"。显式一个 cut 更好读, 也免得以后有人往里加分支时踩坑。
    cut = 0
    for suffix in ("/chat/completions", "/completions"):
        if path.endswith(suffix):
            cut = len(suffix)
            break
    if cut:
        path = path[:-cut] + "/" + leaf
    else:
        head, _, last = path.rpartition("/")
        path = (head + "/" + leaf) if last else (path + "/" + leaf)
    return urllib.parse.urlunsplit(
        (parts.scheme, parts.netloc, path, parts.query, parts.fragment))


def _messages_url(url: str) -> str:
    """把 chat 端点换成 Anthropic messages 端点。

    chat 是 <prefix>/openai/v1/chat/completions, messages 是
    <prefix>/anthropic/v1/messages —— 两处都变: provider 段 openai ->
    anthropic, 叶子 chat/completions -> messages。只换叶子会得到
    .../openai/v1/messages, 上游 404。

    实测 .../go/v1/messages (省掉 provider) 也通, 但那是路由的巧合, 不能
    依赖; 按 provider 段替换才是它的真实结构。
    """
    parts = urllib.parse.urlsplit(url)
    path = parts.path.rstrip("/")
    for suffix in ("/chat/completions", "/completions", "/messages"):
        if path.endswith(suffix):
            path = path[:-len(suffix)]
            break
    segs = path.split("/")
    for i in range(len(segs) - 1, -1, -1):
        if segs[i] == "openai":
            segs[i] = "anthropic"
            break
    path = "/".join(segs).rstrip("/") + "/messages"
    return urllib.parse.urlunsplit(
        (parts.scheme, parts.netloc, path, parts.query, parts.fragment))


def _models_url(url: str) -> str:
    """从 chat 端点推出同主机的模型目录端点。

    通用 OpenAI 兼容服务的规律是 <prefix>/v1/chat/completions ->
    <prefix>/v1/models。OpenCode 自己那套目录在 /inference/go/v1/models,
    少一层 openai —— 那是它独有的结构, 所以只在完全没改地址时才用写死的
    默认值, 一旦用户指向别的服务就按通用规律推, 免得启动同步打到
    opencode.ai 去。
    """
    parts = urllib.parse.urlsplit(url)
    path = parts.path.rstrip("/")
    cut = 0
    for suffix in ("/chat/completions", "/completions"):
        if path.endswith(suffix):
            cut = len(suffix)
            break
    path = (path[:-cut] if cut else path) + "/models"
    return urllib.parse.urlunsplit(
        (parts.scheme, parts.netloc, path, parts.query, parts.fragment))


def _is_truthy(raw: str) -> bool:
    return (raw or "").strip().lower() in ("1", "true", "yes", "on")


def _is_falsy(raw: str) -> bool:
    return (raw or "").strip().lower() in ("0", "false", "no", "off")


def _resolve_provider(upstream_url: str, configured: str,
                      legacy_hint: bool = None) -> str:
    """auto 时按上游地址 (base 或完整 chat 地址) 推断, 否则返回显式值。

    判断只看 host (和老网关的 /inference/go/ 路径特征), 不看 key 的形状 ——
    自搭的网关可能用任何形式的 key, 用它猜会猜错。老用户只设了
    OPENCODE_UPSTREAM 指向自搭地址时按 OpenCode 处理, 这样升级不改行为。
    """
    value = (configured or "auto").strip().lower()
    if value in ("opencode", "generic"):
        return value
    legacy = _LEGACY_UPSTREAM if legacy_hint is None else legacy_hint
    if legacy:
        return "opencode"
    parts = urllib.parse.urlsplit(upstream_url)
    host = (parts.hostname or "").lower()
    if host == "opencode.ai" or host.endswith(".opencode.ai"):
        return "opencode"
    # base 通常写到 /inference/go 就没有尾斜杠了, 完整 chat 地址则是
    # /inference/go/openai/v1/chat/completions —— 两种都要认出来。
    if ("/inference/go/" in parts.path
            or parts.path.rstrip("/").endswith("/inference/go")):
        return "opencode"
    return "generic"


class UpstreamProxy:
    """上游请求走的网络代理 (仅影响打给上游的流量, 不影响本机监听)。

    支持两种协议:

      * http / https  -> http.client 的 set_tunnel(), 走 CONNECT;
      * socks5 / socks5h -> 内置的最小 SOCKS5 握手, 域名交给代理解析
        (socks5h 语义), 这样代理后面的服务可以只有内网名。

    凭据从 URL 里读: http://user:pass@host:port。零第三方依赖 —— 项目承诺
    过 stdlib only, 不能为一个代理引入 PySocks。
    """

    def __init__(self, url: str, enabled: bool = True):
        parts = urllib.parse.urlsplit((url or "").strip())
        scheme = (parts.scheme or "http").lower()
        self.scheme = scheme
        self.host = parts.hostname or ""
        self.port = parts.port or (1080 if scheme.startswith("socks") else 80)
        self.user = urllib.parse.unquote(parts.username or "")
        self.password = urllib.parse.unquote(parts.password or "")
        self.is_socks = scheme in ("socks5", "socks5h")
        self.enabled = bool(enabled and self.host)

    def auth_headers(self) -> dict:
        if not (self.user or self.password):
            return {}
        token = base64.b64encode(
            ("%s:%s" % (self.user, self.password)).encode("utf-8")).decode("ascii")
        return {"Proxy-Authorization": "Basic " + token}

    def label(self) -> str:
        if not self.host:
            return "未配置"
        shown = "%s://%s:%d" % (self.scheme, self.host, self.port)
        return shown if self.enabled else shown + " (已禁用)"


def _proxy_from_env() -> UpstreamProxy:
    raw = _env_first("UPSTREAM_PROXY")
    flag = os.environ.get("UPSTREAM_PROXY_ENABLED", "")
    enabled = False if _is_falsy(flag) else True
    return UpstreamProxy(raw, enabled)


# 有些模型在上游是走 OpenAI Responses 协议实现的 (例如 subq-savant 系列)。
# 它们的 chat/completions 是靠网关同协议转换出来的, 而那层转换会破坏
# 工具结果的形状, 导致任何带 tool 历史的请求都 400。原生 responses 端点
# 把这类请求原样交给上游, 绕开转换。
# 两种写法并存: UPSTREAM_BASE_URL 给一个 base, 四套地址由程序按 provider
# 模板拼出来; 某个协议要另指, 就给它的 *_URL 完整地址 —— 显式值优先于
# 拼接结果。UPSTREAM_URL 是上一版的名字, 语义是完整 chat 地址, 与
# OPENCODE_UPSTREAM 一样走老推导路径, 自搭网关的怪路径不会被改写。
UPSTREAM_BASE = _env_first("UPSTREAM_BASE_URL")
_BASE_NORMALIZED = False
if UPSTREAM_BASE:
    UPSTREAM_BASE, _BASE_NORMALIZED = _normalize_base(UPSTREAM_BASE)
_LEGACY_CHAT = _env_first("UPSTREAM_URL", "OPENCODE_UPSTREAM")

# 只设了老地址变量、没设新写法 => 升级上来的老配置, auto 必须继续按
# OpenCode 处理, 否则指向自搭网关时会突然丢掉 x-opencode-session。
_LEGACY_UPSTREAM = bool(_env_first("OPENCODE_UPSTREAM")) and not bool(
    _env_first("UPSTREAM_BASE_URL", "UPSTREAM_CHAT_URL", "UPSTREAM_URL"))
UPSTREAM_PROVIDER = _resolve_provider(
    (UPSTREAM_BASE or _ENDPOINT_OVERRIDES["chat"] or _LEGACY_CHAT
     or _DEFAULT_BASE),
    os.environ.get("UPSTREAM_PROVIDER", "auto"))

if UPSTREAM_BASE:
    _urls = _endpoint_urls(UPSTREAM_BASE, UPSTREAM_PROVIDER)
    UPSTREAM = _urls["chat"]
    _models = _urls["models"]
    _responses = _urls["responses"]
    _messages = _urls["messages"]
else:
    UPSTREAM = (_ENDPOINT_OVERRIDES["chat"] or _LEGACY_CHAT
                or _DEFAULT_UPSTREAM)
    _models = (_DEFAULT_MODELS if UPSTREAM == _DEFAULT_UPSTREAM
               else _models_url(UPSTREAM))
    _responses = _sibling_url(UPSTREAM, "responses")
    # Anthropic Messages: 同网关原生实现, 通用服务不一定有对应端点。
    _messages = _messages_url(UPSTREAM)

# 显式完整 URL 永远盖掉拼接/推导出来的地址。
UPSTREAM = _ENDPOINT_OVERRIDES["chat"] or UPSTREAM
UPSTREAM_MODELS = _ENDPOINT_OVERRIDES["models"] or _models
UPSTREAM_RESPONSES = _ENDPOINT_OVERRIDES["responses"] or _responses
UPSTREAM_MESSAGES = _ENDPOINT_OVERRIDES["messages"] or _messages
# x-opencode-session 决定上游缓存命名空间, OpenCode 必须带, 通用服务通常
# 会忽略它 —— 但对严格校验请求头的上游就是 400。默认按 provider 决定,
# UPSTREAM_SEND_SESSION_HEADER / --session-header 可显式覆盖。
_SESSION_HEADER_RAW = os.environ.get("UPSTREAM_SEND_SESSION_HEADER", "auto")
_SESSION_HEADER_AUTO = _SESSION_HEADER_RAW.strip().lower() in ("", "auto")
if _SESSION_HEADER_AUTO:
    SEND_SESSION_HEADER = (UPSTREAM_PROVIDER == "opencode")
elif _is_truthy(_SESSION_HEADER_RAW):
    SEND_SESSION_HEADER = True
elif _is_falsy(_SESSION_HEADER_RAW):
    SEND_SESSION_HEADER = False
else:
    print("[proxy] UPSTREAM_SEND_SESSION_HEADER=%r 无效 (应为 auto/1/0), "
          "按 auto 处理" % _SESSION_HEADER_RAW)
    SEND_SESSION_HEADER = (UPSTREAM_PROVIDER == "opencode")

UPSTREAM_PROXY = _proxy_from_env()
UA = "workbuddy-local-bridge/4.1"

# 支持的下游端点 -> 协议名。协议名同时用于记账 (requests.protocol)
# 和响应解析 (usage 字段与 SSE 事件在三套协议里完全不同)。
PROTO_CHAT = "chat"
PROTO_RESPONSES = "responses"
PROTO_MESSAGES = "messages"
ENDPOINTS = {
    "/v1/chat/completions": PROTO_CHAT,
    "/chat/completions": PROTO_CHAT,
    "/v1/responses": PROTO_RESPONSES,
    "/responses": PROTO_RESPONSES,
    "/v1/messages": PROTO_MESSAGES,
    "/messages": PROTO_MESSAGES,
}
# Anthropic 的"数 token"端点。Claude 客户端每轮都会先调它, 但请求不生成、
# 不计费、也没有 usage 结算 —— 单独转发, 不进指标库。
COUNT_TOKENS_ENDPOINTS = {
    "/v1/messages/count_tokens",
    "/messages/count_tokens",
}

DEFAULT_DB = os.path.join(os.path.dirname(os.path.abspath(__file__)), "metrics.db")

# 默认端口刻意避开常见范围。8787 / 8000 / 8080 / 3000 这些是各类开发
# 工具的重灾区, 撞上之后报的是 "address already in use", 而用户很难想到
# 是别的软件占着。45104 落在注册端口的冷门区间 (也避开 49152+ 的临时
# 端口段, 那里是系统随机分配的, 更容易被抢), 实测可绑定。
# 需要时用 --port / PORT 覆盖。
DEFAULT_PORT = 45104
DEFAULT_HOST = "127.0.0.1"


# ================================================================ 日志

# 控制台输出的互斥锁。流式请求是并发的, 两个线程同时 write 会让
# 各自的半行互相穿插。文件侧由 RotatingLog 内部的锁负责。
_LOG_LOCK = threading.Lock()


class RotatingLog:
    """大小上限 + 份数上限的日志文件。

    为什么不用 logging.handlers.RotatingFileHandler:
        那个类是为单线程设计的, 多线程同时写会交错。这里是
        ThreadingHTTPServer, 每条日志都来自不同线程, 直接套用会出现
        半行拼接。这里用一把锁把"判断大小 -> 轮转 -> 写入"整个串起来。

    轮转策略: 达到 max_bytes 时, app.log -> app.log.1 -> app.log.2 ...
    超出的最旧一份直接删除。总占用上限约 max_bytes * (backups + 1)。

    为什么必须有上限: 这个代理是常驻进程, 用户会连着挂几天。一轮对话
    产生一行诊断日志, 加上 debug 模式下的逐阶段耗时, 不设上限会一直长,
    直到把磁盘写满 —— 而写满磁盘的后果是 SQLite 也写不进去。
    """

    def __init__(self, path: str, max_bytes: int = 8 << 20,
                 backups: int = 3, echo=None):
        self.path = path
        self.max_bytes = max(0, int(max_bytes))
        self.backups = max(0, int(backups))
        self._lock = threading.Lock()
        self._fh = None
        self._size = 0
        self.rotations = 0
        self._open()
        # 控制台同步输出. 传 None 表示只落文件。
        self.echo = echo

    def _open(self):
        # 以追加方式打开, 并记录当前大小 —— 进程重启不该把已有日志截断,
        # 否则"重启前的现场"就丢了。
        self._fh = open(self.path, "a", encoding="utf-8", buffering=1)
        try:
            self._size = os.path.getsize(self.path)
        except OSError:
            self._size = 0

    def _rotate(self):
        """把当前文件挪成 .1, 旧的 .1 变 .2, 依次类推。"""
        try:
            self._fh.close()
        except Exception:
            pass
        # 从最旧的开始, 先删再加, 避免中间状态占额外空间
        oldest = f"{self.path}.{self.backups}"
        if self.backups > 0 and os.path.exists(oldest):
            try:
                os.remove(oldest)
            except OSError:
                pass
        for i in range(self.backups - 1, 0, -1):
            src = f"{self.path}.{i}"
            dst = f"{self.path}.{i + 1}"
            if os.path.exists(src):
                try:
                    os.replace(src, dst)
                except OSError:
                    pass
        if self.backups > 0:
            try:
                os.replace(self.path, f"{self.path}.1")
            except OSError:
                pass
        else:
            # 不留备份 = 直接清空
            try:
                os.remove(self.path)
            except OSError:
                pass
        self.rotations += 1
        self._open()

    def write(self, text: str):
        """写一行 (自带换行)。任何异常都不能影响请求。"""
        line = text if text.endswith("\n") else text + "\n"
        if self.echo is not None:
            try:
                self.echo(text)
            except Exception:
                pass
        if self._fh is None:
            return
        with self._lock:
            try:
                if self.max_bytes and self._size + len(line.encode(
                        "utf-8", "replace")) > self.max_bytes:
                    self._rotate()
                self._fh.write(line)
                self._fh.flush()
                self._size += len(line.encode("utf-8", "replace"))
            except Exception:
                pass

    def close(self):
        with self._lock:
            try:
                if self._fh is not None:
                    self._fh.close()
            except Exception:
                pass
            self._fh = None


def _lan_ip():
    """本机在局域网里的地址, 拿不到就返回空串。

    做法不是查所有网卡再挑, 而是开一个 UDP socket "连" 一个外部地址:
    UDP 的 connect 不发包, 只是让内核按路由表选好源地址, 所以既不会
    产生流量, 也能正确选中真正在用的那块网卡 (虚拟网卡、VMware、
    WSL 之类的不会被误选)。这是唯一不需要额外依赖、也不会因为
    断网而卡住的取法。

    取不到的场合 (全离线、只有回环) 就返回空, 由调用方决定退什么。
    """
    s = None
    try:
        s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        s.settimeout(0.2)
        # 这个地址不会被真正访问, 仅用于让内核选源地址。
        s.connect(("203.0.113.1", 80))     # TEST-NET-3, 保留给文档用
        ip = s.getsockname()[0]
        return "" if ip.startswith("127.") else ip
    except Exception:
        return ""
    finally:
        if s is not None:
            try:
                s.close()
            except Exception:
                pass


# ================================================================ 端口占用

class PortInUse(Exception):
    """端口已被占用。带上占用者信息, 好让报错能直接告诉用户怎么办。"""

    def __init__(self, host: str, port: int, detail: str = ""):
        self.host = host
        self.port = port
        self.detail = detail
        super().__init__(f"{host}:{port} is already in use")


# 这个端口上如果跑的是本程序, /health 会回这个形状。用来区分"自己人的
# 另一个实例"和"完全不相干的其他软件" —— 处理方式完全不同。
def _probe_self(host: str, port: int) -> dict:
    """问一下端口上那个服务是不是本程序的另一个实例。

    返回 {} 表示不是 / 问不到。只看两个字段是否齐备, 不校验版本 ——
    旧版本没有 version 字段时也该被认出来, 否则用户拿到的提示会退化成
    "某个陌生 PID", 而实际只要双击一下自己就能解决。
    """
    probe = "127.0.0.1" if host in ("0.0.0.0", "::", "") else host
    url = "http://%s:%d/health" % (probe, port)
    try:
        with urllib.request.urlopen(url, timeout=0.8) as r:
            if r.status != 200:
                return {}
            body = r.read(4096)
        data = json.loads(body.decode("utf-8", "replace"))
        if isinstance(data, dict) and data.get("ok") is True and "pool" in data:
            return data
    except Exception:
        pass
    return {}


def _owner_details(pid: int) -> dict:
    """补齐一个 PID 的身份信息: 进程名、exe 路径、启动时间、命令行。

    为什么不用 `subprocess.run(..., text=True)`:
        中文 Windows 的 `schtasks` / `wmic` 输出是 GBK, text 模式会在
        读取线程里抛 UnicodeDecodeError, 整个 run 直接失败 —— 而我们要的
        只是一段能读的文本。所以统一 capture_output 拿 bytes, 再手动
        decode(errors="replace")。

    为什么多条来源都试:
        没有一条在所有 Windows 版本上都靠得住。wmic 在新版被移除,
        PowerShell 启动要几百毫秒且可能被策略拦截, tasklist 又只有名字。
        按"信息量优先、失败即降级"的顺序试, 每条都是可选的。

    拿不到就留空, 绝不编造 —— 报错里写错 PID 比不写更害人。
    """
    info = {"pid": pid, "name": "", "exe": "", "started": "", "cmd": "",
            "cwd": ""}
    if pid <= 0:
        return info

    def _run(argv):
        # 超时给 12 秒: 冷启动的 PowerShell 加载 CIM 模块本身就要 1-3 秒,
        # 而 CI 上并发跑着别的作业时会更慢。实测 5 秒会偶发超时, 表现为
        # "路径"和"启动于"两行莫名消失 —— 看起来像查询逻辑坏了, 其实只是
        # 等不及。反正这条路径只在启动失败时走一次, 慢一点无所谓。
        try:
            r = subprocess.run(argv, capture_output=True, timeout=12)
            return r.stdout.decode("utf-8", "replace")
        except Exception:
            return ""

    if os.name == "nt":
        # --- 进程名 + 内存 + 会话: tasklist 每个 Windows 都有 ---
        text = _run(["tasklist", "/FI", "PID eq %d" % pid, "/FO", "CSV", "/NH"])
        for row in csv.reader(io.StringIO(text)):
            if len(row) >= 2 and row[1].strip() == str(pid):
                info["name"] = row[0].strip()
                break

        # --- exe 路径 + 命令行 + 启动时间: CIM 是最全的 ---
        # ConvertTo-Json 保证字段边界可靠; -NoProfile 避免加载用户配置变慢。
        script = (
            "$p = Get-CimInstance Win32_Process -Filter 'ProcessId=%d' "
            "-ErrorAction SilentlyContinue;"
            "if ($p) { $o = @{exe=$p.ExecutablePath; cmd=$p.CommandLine;"
            " started=$p.CreationDate; name=$p.Name};"
            "$o | ConvertTo-Json -Compress }" % pid)
        text = _run(["powershell", "-NoProfile", "-NonInteractive",
                     "-Command", script]).strip()
        if text.startswith("{"):
            try:
                d = json.loads(text)
                info["exe"] = (d.get("exe") or "").strip()
                info["cmd"] = (d.get("cmd") or "").strip()
                if not info["name"]:
                    info["name"] = (d.get("name") or "").strip()
                started = (d.get("started") or "").strip()
                # CIM 给的是 /Date(1700000000000)/ 或 ISO, 两种都归一成
                # "YYYY-MM-DD HH:MM:SS", 否则用户看不出"挂了多久"。
                info["started"] = _fmt_cim_time(started)
            except Exception:
                pass

        # --- 退路: wmic (老系统上比 CIM 快, 新版可能已移除) ---
        if not info["exe"] or not info["started"]:
            text = _run(["wmic", "process", "where", "ProcessId=%d" % pid,
                         "get", "ExecutablePath,CreationDate,CommandLine",
                         "/format:csv"])
            for row in csv.reader(io.StringIO(text)):
                # CSV 形如 Node,CreationDate,ExecutablePath,CommandLine
                cells = [c.strip() for c in row]
                if len(cells) >= 4 and cells[1] and cells[1][:4].isdigit():
                    if not info["started"]:
                        info["started"] = _fmt_cim_time(cells[1])
                    if not info["exe"] and cells[2]:
                        info["exe"] = cells[2]
                    if not info["cmd"] and cells[3]:
                        info["cmd"] = cells[3]
                    break
    else:
        # --- POSIX: /proc 优先, ps 兜底 ---
        # /proc 比 ps 更值得依赖: 精简镜像里 ps 可能是 busybox 版本、字段名
        # 支持不全, 而 /proc 是内核接口, 格式稳定。
        try:
            with open("/proc/%d/comm" % pid, "r") as fh:
                info["name"] = fh.read().strip()
        except OSError:
            pass
        try:
            with open("/proc/%d/cmdline" % pid, "rb") as fh:
                raw = fh.read()
            # cmdline 是 NUL 分隔的; 末尾那个 NUL 会产生一个空串。
            args = [a.decode("utf-8", "replace") for a in raw.split(b"\0") if a]
            if args:
                info["cmd"] = " ".join(args)
                if not info["name"]:
                    info["name"] = os.path.basename(args[0])
        except OSError:
            pass
        try:
            info["exe"] = os.readlink("/proc/%d/exe" % pid)
        except OSError:
            pass
        # 启动时间: 读 /proc/<pid>/stat 第 22 字段 (starttime, 单位 tick),
        # 再配合 btime 换算成墙钟。这比解析 ps 的 lstart 可靠 —— 后者受
        # locale 影响, 而且字段里有空格, 切分很容易错位。
        info["started"] = _proc_start_time(pid)
        # 全都拿不到 (比如没有 /proc) 才退到 ps。
        if not (info["name"] or info["cmd"]):
            text = _run(["ps", "-o", "comm=,args=", "-p", str(pid)])
            line = text.strip()
            if line:
                info["name"] = line.split()[0]
                info["cmd"] = line
    return info


def _proc_start_time(pid: int) -> str:
    """从 /proc/<pid>/stat 算出进程启动的墙钟时间。

    stat 里第 22 个字段是进程启动后经过的时钟 tick 数, 需要:
        btime (系统启动时刻, 来自 /proc/stat 的 btime 行)
        + starttime / HZ
    才算得出绝对时间。HZ 在用户态拿不到标准接口, 用 os.sysconf 尽力取,
    取不到就按 100 试 (Linux 上绝大多数发行版都是 100)。算错也没关系 ——
    这个值只用于给人参考, 不该让它把整条报错搞崩。
    """
    try:
        with open("/proc/%d/stat" % pid, "r") as fh:
            fields = fh.read()
        # comm 字段可能含空格和右括号, 所以从最后一个 ')' 之后开始切,
        # 否则字段会错位 —— 这是解析 stat 的经典坑。
        rest = fields[fields.rindex(")") + 1:].split()
        # rest[0] 是 state (总第 3 字段), 所以 starttime (第 22) 是 rest[19]
        starttime = int(rest[19])
    except (OSError, ValueError, IndexError):
        return ""
    btime = 0
    try:
        with open("/proc/stat", "r") as fh:
            for line in fh:
                if line.startswith("btime "):
                    btime = int(line.split()[1])
                    break
    except (OSError, ValueError):
        return ""
    if not btime:
        return ""
    try:
        hz = os.sysconf("SC_CLK_TCK")
    except (ValueError, OSError, AttributeError):
        hz = 100
    try:
        when = btime + (starttime / max(1, hz))
        return time.strftime("%Y-%m-%d %H:%M:%S", time.localtime(when))
    except (ValueError, OSError):
        return ""


def _fmt_cim_time(raw: str) -> str:
    """把 CIM/wmic 的时间戳归一成 'YYYY-MM-DD HH:MM:SS'。

    wmic 给 `20261210212511.000000+480`, CIM 的 JSON 给
    `/Date(1765322711000)/`。用户要看的是"什么时候启动的", 不是格式本身,
    所以两种都认, 认不出就原样返回 (总比丢掉强)。
    """
    raw = (raw or "").strip()
    if not raw:
        return ""
    m = re.match(r"^(\d{4})(\d{2})(\d{2})(\d{2})(\d{2})(\d{2})", raw)
    if m:
        return "%s-%s-%s %s:%s:%s" % m.groups()
    if raw.startswith("/Date(") or raw.isdigit():
        # 毫秒时间戳: 取前 10 位当秒
        digits = re.sub(r"\D", "", raw)
        if len(digits) >= 13:
            digits = digits[:13]
        if digits.isdigit() and len(digits) in (10, 13):
            secs = int(digits[:10])
            try:
                return time.strftime("%Y-%m-%d %H:%M:%S",
                                     time.localtime(secs))
            except (ValueError, OSError):
                return raw
    return raw


def port_is_free(host: str, port: int) -> str:
    """端口能不能绑。能绑返回空串, 不能绑返回一句原因。

    为什么要独占 bind 而不是先 reuse 再 bind:
        Windows 上 SO_REUSEADDR 的语义和 Linux 不同 —— 在 Windows 它允许
        **两个进程绑定同一个地址端口**, 后绑的那个照样成功。而
        ThreadingHTTPServer 默认 allow_reuse_address=True, 于是两个实例
        能同时"监听"同一端口, 连接被随机分给其中一个。实测过一次:
        面板时好时坏, 一个实例跑的是旧代码, 排查了很久。
        所以这里**不用** reuse, 用一个独占 socket 真的 bind 一下试试。

    探测完立刻关闭, 不占用端口。真正的绑定在之后由 server 完成;
    两者之间有一个极短的窗口期, 但对本工具的使用场景足够。
    """
    s = None
    try:
        s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        if os.name == "nt":
            # 显式独占: 这样才能检测出"别人已经绑上了"。
            try:
                s.setsockopt(socket.SOL_SOCKET, socket.SO_EXCLUSIVEADDRUSE, 1)
            except (AttributeError, OSError):
                pass
        else:
            # POSIX 上必须开 SO_REUSEADDR, 和真正要 bind 的 server 保持一致。
            # 否则刚被杀掉的实例会让端口处于 TIME_WAIT (可达 60 秒), 探测
            # 报"被占用", 于是用户重启服务会失败 —— 而实际上没有任何进程
            # 在监听。POSIX 的 SO_REUSEADDR 只忽略 TIME_WAIT 残留, 不会
            # 让两个**活跃**监听者共存 (那需要 SO_REUSEPORT), 所以开了
            # 也不影响冲突检测。已实测: 有活跃监听者时仍然 bind 失败。
            try:
                s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            except (AttributeError, OSError):
                pass
        s.bind((host, port))
        return ""        # 绑定成功 = 没人占
    except OSError as e:
        # 10048 = WSAEADDRINUSE / 98 = EADDRINUSE
        if getattr(e, "errno", None) in (98, 48) or "in use" in str(e).lower():
            return "in use"
        return str(e)
    finally:
        if s is not None:
            try:
                s.close()
            except Exception:
                pass


def _proc_listener_pids(port: int) -> list:
    """从 /proc 里找出监听该端口的 PID。没有 /proc 就返回 []。

    为什么不只靠 lsof: 很多精简发行版和容器镜像 (python:slim, alpine,
    distroless) **根本没装 lsof**。实测在 python:3.11-slim 里只能拿到
    空列表, 于是报错退化成"无法定位占用进程" —— 而那是最该给出信息的时候。
    /proc 是内核自己提供的, 只要有 /proc 就能用, 无需任何外部命令。

    /proc/net/tcp 里本地地址是 "0100007F:AF10" 这种形式: 大写十六进制的
    地址:端口, 端口要按十六进制解析。
    """
    pids = []
    for name in ("/proc/net/tcp", "/proc/net/tcp6"):
        try:
            with open(name, "r") as fh:
                next(fh, None)          # 跳过表头
                for line in fh:
                    f = line.split()
                    if len(f) < 10:
                        continue
                    # f[1]=local, f[3]=state, f[9]=inode
                    # state 0A = TCP_LISTEN
                    if f[3] != "0A":
                        continue
                    try:
                        lport = int(f[1].rsplit(":", 1)[1], 16)
                    except (IndexError, ValueError):
                        continue
                    if lport != port:
                        continue
                    inode = f[9]
                    pid = _pid_of_socket_inode(inode)
                    if pid and pid not in pids:
                        pids.append(pid)
        except OSError:
            continue
    return pids


def _pid_of_socket_inode(inode: str) -> str:
    """反查哪个进程持有这个 socket inode。

    /proc/<pid>/fd/* 是指向 "socket:[<inode>]" 的符号链接, 逐个比对即可。
    遍历所有进程听起来重, 但只在启动失败时走一次, 而且读目录比启动
    PowerShell/lsof 便宜得多。
    """
    if not inode or inode == "0":
        return ""
    target = "socket:[%s]" % inode
    try:
        entries = os.listdir("/proc")
    except OSError:
        return ""
    for ent in entries:
        if not ent.isdigit():
            continue
        fd_dir = "/proc/%s/fd" % ent
        try:
            for fd in os.listdir(fd_dir):
                try:
                    if os.readlink(os.path.join(fd_dir, fd)) == target:
                        return ent
                except OSError:
                    continue        # 权限不足或 fd 已关闭
        except OSError:
            continue
    return ""


def _listener_pids(port: int) -> list:
    """这个端口上处于 LISTENING 的 PID 列表。

    Windows 不能只看 `netstat -ano` 里有没有 ':45104' —— 那会把
    `127.0.0.1:45104->1.2.3.4:443` 这种**出站**连接也匹配进来, PID 就是
    我们自己的。必须要求本地地址列真的等于这个端口, 且状态是 LISTENING。
    """
    pids = []
    try:
        if os.name == "nt":
            r = subprocess.run(["netstat", "-ano", "-p", "TCP"],
                               capture_output=True, timeout=8)
            text = r.stdout.decode("utf-8", "replace")
            for line in text.splitlines():
                parts = line.split()
                # Proto  Local  Foreign  State  PID
                if len(parts) < 5 or parts[0].upper() not in ("TCP", "TCPV6"):
                    continue
                local, state, pid = parts[1], parts[3].upper(), parts[4]
                if not local.rsplit(":", 1)[-1] == str(port):
                    continue
                if state != "LISTENING" or not pid.isdigit():
                    continue
                if pid not in pids:
                    pids.append(pid)
        else:
            # /proc 优先: 不依赖任何外部命令, 精简镜像里也有。
            pids = _proc_listener_pids(port)
            if not pids:
                # 没有 /proc (少见, 如某些 BSD/macOS) 才退到 lsof。
                r = subprocess.run(
                    ["lsof", "-nP", "-iTCP:%d" % port, "-sTCP:LISTEN", "-t"],
                    capture_output=True, timeout=8)
                for tok in r.stdout.decode("utf-8", "replace").split():
                    if tok.isdigit() and tok not in pids:
                        pids.append(tok)
    except Exception:
        pass
    return pids


def _port_owner_report(host: str, port: int) -> list:
    """把"谁占着端口"整理成几行可直接阅读、可直接动手的文本。

    返回的每一行都带前缀, 由调用方决定是打到控制台还是写进日志。
    信息层级是刻意安排的:
        1. 结论行 —— 端口被谁占、是不是自己人
        2. 身份   —— pid / 进程名 / exe 路径 / 启动时间
        3. 命令   —— 直接可复制的处置命令
    """
    lines = []
    me = _probe_self(host, port)
    pids = _listener_pids(port)

    if me:
        # 最常见的情况: 上一次启动的实例还活着 (尤其是自启 + 手动双击
        # 撞在一起)。这时的正确处置是"杀掉旧的", 而不是换端口 ——
        # 换端口会让两个实例各写一个库, 面板数据看起来丢了一半。
        lines.append("[proxy] 端口 %d 上已经有一个本程序的实例在运行" % port)
        lines.append("[proxy]   数据库 %s" % (me.get("db") or "(未知)"))
        lines.append("[proxy]   会话数 %s" % me.get("sessions", "?"))
    elif pids:
        lines.append("[proxy] 端口 %d 被其他程序占用" % port)
    else:
        lines.append("[proxy] 端口 %d 已被占用 (无法定位占用进程)" % port)
        lines.append("[proxy]   可能是另一个用户的进程, 或权限不足无法查询")

    for pid_s in pids:
        pid = int(pid_s)
        d = _owner_details(pid)
        lines.append("[proxy]   PID      %d" % pid)
        if d.get("name"):
            lines.append("[proxy]   进程     %s" % d["name"])
        if d.get("exe"):
            lines.append("[proxy]   路径     %s" % d["exe"])
        if d.get("started"):
            lines.append("[proxy]   启动于   %s" % d["started"])
        if d.get("cmd"):
            cmd = d["cmd"]
            if len(cmd) > 300:
                cmd = cmd[:297] + "..."
            lines.append("[proxy]   命令行   %s" % cmd)
        if os.name == "nt":
            lines.append("[proxy]   结束它   taskkill /PID %d /F" % pid)
        else:
            lines.append("[proxy]   结束它   kill -9 %d" % pid)

    # 处置建议按"信息是否充分"分档, 不硬推某一种做法。
    if me:
        lines.append("[proxy] 处理: 先结束上面那个实例再启动; "
                     "或换端口 --port 45105")
    elif pids:
        lines.append("[proxy] 处理: 确认上面那个程序是否需要保留 —— "
                     "不需要就按上面的命令结束它")
        lines.append("[proxy]       需要保留则换端口: --port 45105 "
                     "(或 .env 里改 PORT=45105)")
    else:
        lines.append("[proxy] 处理: 换端口 --port 45105, "
                     "或用 netstat -ano | findstr :%d 自己查一下" % port)
    return lines




def _caller_of(auth_header: str) -> str:
    """给调用方一个稳定的短标识, 用来在指标里分组。

    只做哈希, 不存明文 —— 数据库可能被分享或备份, 不该带着凭据。
    输入是客户端发来的访问口令 (见 _downstream_gate)。
    """
    h = hashlib.sha256(auth_header.encode("utf-8", "replace")).hexdigest()
    return "caller_" + h[:8]


# 上游 key 只来自服务端 key 池。**客户端不能自带上游 key** ——
# 这条规则不是可配置项:
#   * 代理一旦接受客户端的 key, 就得同时决定"谁的额度", 于是
#     Authorization 在不同场景下含义不同 (口令 / 上游 key), 极易把
#     访问口令错发到上游;
#   * 多 key 轮换与淘汰也因此失去意义 —— 池子里的 key 根本没用上。
# 所以这里只认访问口令, X-Upstream-Key 之类的头一律忽略 (不读取),
# 也就不会被转发出去。


# ================================================================ 下游鉴权

def _env_num(name: str, default: float) -> float:
    """读一个数值型环境变量, 坏了就用默认值。

    .env 是给人手写的, 写错是常态 (多一个空格、用了逗号做小数点)。
    让 argparse 的 default 直接崩掉是最差的选择: 用户看到的是
    "invalid float value" 而不是"你 .env 里那行错了"。这里静默回落,
    启动横幅会把最终生效值打出来, 足够发现。
    """
    raw = (os.environ.get(name) or "").strip()
    if not raw:
        return default
    try:
        return float(raw)
    except ValueError:
        print(f"[proxy] {name}={raw!r} 不是数字, 忽略 (用默认 {default:g})")
        return default


# ---- 上游稳定性: 超时分层 / 连接保活 / 熔断 / 连接池 ----
# 统一 600s 超时在弱网下会让下游干等十分钟才报错。拆成三段:
#   connect 建连 (含代理握手与 TLS 握手)
#   ttft    请求发出到收到响应头 (上游"想清楚"的那段时间)
#   idle    流式读取时两个 chunk 之间的最大间隔
UPSTREAM_TIMEOUT_CONNECT = _env_num("UPSTREAM_TIMEOUT_CONNECT", 15.0)
UPSTREAM_TIMEOUT_TTFT = _env_num("UPSTREAM_TIMEOUT_TTFT", 65.0)
UPSTREAM_TIMEOUT_IDLE = _env_num("UPSTREAM_TIMEOUT_IDLE", 35.0)
# 池内空闲连接超过这个时间就丢弃重建。设太长, 弱网下会反复拿到已被对端
# 静默关闭的死连接; 设太短又白扔掉本来能用的连接。
UPSTREAM_POOL_IDLE_SECONDS = _env_num("UPSTREAM_POOL_IDLE_SECONDS", 90.0)
UPSTREAM_POOL_MAX_IDLE = int(_env_num("UPSTREAM_POOL_MAX_IDLE", 64))
# TCP keepalive: 让中间设备 (NAT / 防火墙) 不至于静默掐掉空闲连接。
# 默认开 —— 关掉只会让池里多出更多"看着还活着"的死连接。
UPSTREAM_TCP_KEEPALIVE = not _is_falsy(
    os.environ.get("UPSTREAM_TCP_KEEPALIVE", ""))
# 上游熔断: 连续 N 次网络错误 / 502 / 503 / 504 后, 在这段时间内快速失败,
# 不再打上游。4xx 是 key 或请求的问题, 走 key 池淘汰, 不触发熔断。
UPSTREAM_BREAKER_THRESHOLD = int(_env_num("UPSTREAM_BREAKER_THRESHOLD", 5))
UPSTREAM_BREAKER_OPEN_SECONDS = _env_num("UPSTREAM_BREAKER_OPEN_SECONDS", 15.0)


def _parse_key_list(raw: str) -> list[str]:
    """把 PROXY_ACCESS_KEYS 拆成一组可接受的 key。

    分隔符同时接受逗号和换行 —— 有人喜欢一行一个写, 方便注释掉其中某个。
    空串和纯空白的项直接丢掉, 否则 "a,,b" 会凭空多出一个"空 key 可通行"。
    """
    out = []
    for part in re.split(r"[,\n\r]+", raw or ""):
        k = part.strip()
        if k:
            out.append(k)
    return out


def check_downstream_auth(auth_header: str, access_keys: list[str]) -> str:
    """检查下游是否被允许使用这个代理。返回错误信息, 空串表示放行。

    为什么需要这个:
        上游 key 现在只在服务端, 所有请求都花服务端池的额度。一旦代理
        连到了局域网 (--host 0.0.0.0), 任何能访问端口的人都能白用你的
        额度 —— 因为代理自己不做鉴权。这个开关补上那一环。

    与上游 key 校验的区别:
        * 这里**必须**比对, 因为是本地白名单, 不需要问上游
        * 上游 key 从不比对, 也不从客户端接收, 只由服务端配置

    access_keys 为空 = 不启用鉴权, 直接放行。这是默认值,
    保证老用户升级后行为不变。
    """
    if not access_keys:
        return ""

    raw = (auth_header or "").strip()
    if raw.lower().startswith("bearer "):
        raw = raw[7:].strip()
    if not raw:
        return ("proxy access key required: set an Authorization header to "
                "one of PROXY_ACCESS_KEYS")

    # 用逐项比对, 不用 set 查找 —— 这里 key 数量是个位数, 方便将来加
    # 定时安全比较; 而且不希望把 key 放进可被 dump 的容器里。
    for k in access_keys:
        if hmac.compare_digest(raw, k):
            return ""
    return "invalid proxy access key"


# ================================================================ 上游 key 池

# 这些词出现在上游错误体里, 说明"这个 key 的额度/余额用完了", 而不是
# 偶发限流。区分很重要: 偶发限流等几十秒就该恢复, 额度用完要等一整个
# 计费周期, 用同一个冷却时长要么恢复太慢, 要么把每次请求都撞一遍 402。
_QUOTA_HINTS = ("quota", "insufficient", "balance", "credit", "exhaust",
                "payment required", "out of credit", "no credit",
                "额度", "余额", "欠费", "用尽", "超出")

# label=key 里 label 允许的字符。太宽松会把 key 本身误判成 label。
_KEY_LABEL_RE = re.compile(r"^[A-Za-z0-9_.\-]{1,32}$")


def _looks_like_quota(msg: str) -> bool:
    m = (msg or "").lower()
    return any(h in m for h in _QUOTA_HINTS)


def _split_key_specs(raw: str) -> list[tuple[str, str]]:
    """把 UPSTREAM_API_KEYS（或老的 OPENCODE_API_KEYS）拆成 [(label, key)]。

    支持两种写法, 用逗号或换行分隔:
        oc_sk_aaaa, oc_sk_bbbb
        main=oc_sk_aaaa, backup=oc_sk_bbbb

    为什么 label 判定这么小心:
        key 是 base64 风格的, 结尾常有 "="。`oc_sk_abc==` 如果按第一个 "="
        切, 会得到 label="oc_sk_abc"、key="=", 然后每一次请求都 401, 而且
        错误信息只说是 key 无效 —— 用户完全看不出是自己那一行写法的锅。
        所以只在"前缀像标签 (且不像 key 的开头)、后半段 >= 8 字符、
        后半段不以 = 开头"时才当作 label=key; 后半段里再出现的 "=" 属于
        key 本身 (带 padding 的 key 写在 label 形式里也不会被切断)。
    """
    out = []
    for part in re.split(r"[,\n\r]+", raw or ""):
        item = part.strip()
        if not item:
            continue
        label, key = "", item
        if "=" in item:
            cand, rest = item.split("=", 1)
            cand, rest = cand.strip(), rest.strip()
            looks_keyish = cand.lower().startswith(("oc_sk", "sk-", "sk_"))
            if (_KEY_LABEL_RE.match(cand) and len(rest) >= 8
                    and not looks_keyish and not rest.startswith("=")):
                label, key = cand, rest
        if key:
            out.append((label, key))
    return out


def build_key_pool(raw_multi: str, single_key: str, mode: str = "serial"):
    """把配置组装成 KeyPool。

    优先级: UPSTREAM_API_KEYS（或老名 OPENCODE_API_KEYS）里列了就用它;
    没列才退回单个 UPSTREAM_API_KEY / OPENCODE_API_KEY。这样老配置 (单个 key) 的行为一字不变,
    新配置也不用为了多 key 去删老变量。
    """
    specs = _split_key_specs(raw_multi)
    if not specs and (single_key or "").strip():
        specs = [("", single_key.strip())]
    if mode not in ("serial", "balance"):
        # 环境变量写错时不要静默变成 serial —— 用户以为在用负载均衡,
        # 实际所有流量压在一个 key 上, 从面板上看不出来。
        print(f"[proxy] UPSTREAM_KEY_MODE={mode!r} 无效 "
              f"(应为 serial/balance), 按 serial 处理")
        mode = "serial"
    entries, seen = [], set()
    for i, (label, key) in enumerate(specs, 1):
        if key in seen:          # 同一个 key 写两遍只算一个, 否则轮换会自欺欺人
            continue
        seen.add(key)
        entries.append(KeyEntry(key, label or ("key%d" % i)))
    return KeyPool(entries, mode)


class KeyEntry:
    """一个上游 key 的运行时状态。

    明文 key 只活在内存里 (面板只拿到 masked 版本)。状态机:
        active    可用
        cooling   偶发限流, 短冷却后自动回到可用
        exhausted 额度用完, 长冷却后自动回到可用 (再失败就翻倍)
        invalid   401/403, 说明 key 本身有问题, 冷却期内不再使用
        disabled  被面板手动停用, 不会自动恢复

    冷却到期不是直接置回 active, 而是"可用但待验证": available() 放行一次,
    成功才真正转 active, 失败则按更长的冷却再来一遍。这样额度恢复的那一刻
    不会把并发请求全砸在同一次试探上。
    """

    def __init__(self, key: str, label: str = "", kid: str = ""):
        self.key = key
        self.label = label or ""
        self.kid = kid or ("key_" + hashlib.sha256(
            key.encode("utf-8", "replace")).hexdigest()[:8])
        self.state = "active"
        self.until = 0.0          # cooling/exhausted/invalid 的自动恢复时刻
        self.fails = 0            # 连续失败次数, 用于指数退避
        self.last_error = ""
        self.last_status = 0
        self.last_used = 0.0

    def available(self, now: float | None = None) -> bool:
        now = time.time() if now is None else now
        if self.state == "active":
            return True
        if self.state == "disabled":
            return False
        return now >= self.until   # cooling / exhausted / invalid

    def masked(self) -> str:
        k = self.key or ""
        if len(k) < 12:
            return "…" + k[-4:]
        return k[:6] + "…" + k[-4:]

    def state_label(self, now: float | None = None) -> str:
        now = time.time() if now is None else now
        if self.state in ("cooling", "exhausted", "invalid") and now >= self.until:
            return "待验证"
        return {"active": "可用", "cooling": "限流冷却", "exhausted": "额度耗尽",
                "invalid": "无效", "disabled": "已停用"}.get(self.state, self.state)

    def dump(self, now: float | None = None) -> dict:
        """给面板 / 持久化用的视图, 不含明文 key。"""
        now = time.time() if now is None else now
        left = max(0, int(self.until - now)) if self.until else 0
        return {
            "kid": self.kid,
            "label": self.label,
            "masked": self.masked(),
            "state": self.state,
            "state_label": self.state_label(now),
            "available": self.available(now),
            "retry_in_s": left,
            "until": self.until,
            "fails": self.fails,
            "last_status": self.last_status,
            "last_error": self.last_error,
            "last_used": self.last_used,
        }


class KeyPool:
    """多 key 选择与淘汰。

    两种模式:
      serial   串行 —— 按配置顺序永远先用第一个, 额度用完才轮到下一个。
               好处是账单集中、容易算清"这个月用了几个号"; 坏处是后面的
               key 平时完全闲置。
      balance  负载均衡 —— 按会话 id 做 rendezvous 哈希, 同一个会话尽量
               落在同一个 key 上。这一点是硬要求, 不是优化: 上游是**前缀
               缓存**, 同一个会话中途换 key 等于换了一份缓存, 命中率会
               从 95% 掉到 0, 费用涨 5~25 倍。所以不能用纯轮询。

    淘汰靠上游的判决 (401/402/403/429), 不猜:
      * 405/5xx/网络错误不算 key 的锅, 不动状态 —— 否则上游抖一下就把
        所有 key 判死, 明明还能用的号被锁住。
      * 429 但错误体里没有额度字样 -> 短冷却 (偶发限流)
      * 402 / 带额度字样的 429 -> 长冷却 (等计费周期重置)
      * 401 / 不带额度字样的 403 -> 判无效, 长冷却后允许再试一次
    """

    MAX_ATTEMPTS = 3          # 单次请求最多换几个 key, 防止全挂时打满上游
    COOL_BASE = 20.0
    COOL_MAX = 600.0
    EXHAUST_BASE = 900.0
    EXHAUST_MAX = 6 * 3600.0
    INVALID_BASE = 6 * 3600.0

    def __init__(self, entries: list, mode: str = "serial"):
        # RLock 而不是 Lock: report()/set_state() 在持锁状态下触发 on_change,
        # 回调里会调 dump_state() 再取一次同一把锁。普通 Lock 在这里是
        # 同线程自锁 —— 表现为"发一个请求就永久挂起", 没有任何报错。
        self._lock = threading.RLock()
        self.mode = mode if mode in ("serial", "balance") else "serial"
        self.entries = list(entries)
        self._rr = 0
        self.on_change = None    # 状态变化后的回调 (持久化用)

    def __len__(self) -> int:
        return len(self.entries)

    def by_kid(self, kid: str):
        for e in self.entries:
            if e.kid == kid:
                return e
        return None

    def pick(self, sid: str = "", exclude=None, now: float | None = None):
        """挑一个可用 key; 全部淘汰时返回 None。"""
        skip = exclude or ()
        with self._lock:
            now = time.time() if now is None else now
            cands = [e for e in self.entries
                     if e.kid not in skip and e.available(now)]
            if not cands:
                return None
            if self.mode == "serial":
                return cands[0]          # 配置顺序即优先级
            if sid:
                # rendezvous (highest random weight) 哈希: 每个 key 对同一
                # 会话算一个分, 取最高分。少一个 key 时只有原本落在它身上
                # 的会话迁移, 其余保持不变 —— 取模做不到这一点。
                best, best_score = None, -1
                for e in cands:
                    h = hashlib.sha256((e.kid + "|" + sid).encode("utf-8")).digest()
                    score = int.from_bytes(h[:8], "big")
                    if score > best_score:
                        best, best_score = e, score
                return best
            e = cands[self._rr % len(cands)]
            self._rr = (self._rr + 1) % len(cands)
            return e

    @staticmethod
    def _backoff(base: float, cap: float, fails: int) -> float:
        """指数退避, 但指数本身封顶。

        不封顶的话 fails 涨到 1000 以上时 `2 ** (fails-1)` 是个超大整数,
        乘 float 会抛 OverflowError —— 位置恰好在"把错误记到 key 上"的
        路径里, 于是每一次失败都变成 500。虽然那个量级现实中到不了,
        但一行 min() 就能让它变成"永远到不了"。
        """
        exp = min(max(int(fails) - 1, 0), 16)
        return min(cap, base * (2 ** exp))

    def report(self, entry, status: int, error: str = ""):
        """把上游判决记到 key 上。返回新状态 (未变动时返回 None)。

        只处理能归因到 key 的状态码; 其余一律不动, 避免误杀。
        """
        if entry is None:
            return None
        status = int(status or 0)
        with self._lock:
            now = time.time()
            entry.last_status = status
            if 200 <= status < 300:
                changed = entry.state != "active" or entry.fails
                if changed:
                    entry.state, entry.until, entry.fails = "active", 0.0, 0
                entry.last_used = now
                entry.last_error = ""
                # 只在状态真的变了才落库。成功请求是热路径, 每次都写一次
                # keys 表等于给每个请求加一次 DELETE+INSERT —— 状态没变时
                # 那是纯浪费, 而且会把写锁竞争带进转发路径。
                if changed:
                    self._notify()
                return "active"
            if status not in (401, 402, 403, 429):
                return None
            entry.fails += 1
            entry.last_error = (error or ("HTTP %d" % status))[:200]
            if status == 402 or _looks_like_quota(error):
                entry.state = "exhausted"
                entry.until = now + self._backoff(
                    self.EXHAUST_BASE, self.EXHAUST_MAX, entry.fails)
            elif status == 429:
                entry.state = "cooling"
                entry.until = now + self._backoff(
                    self.COOL_BASE, self.COOL_MAX, entry.fails)
            else:                       # 401 / 403 且不像额度问题
                entry.state = "invalid"
                entry.until = now + self.INVALID_BASE
            self._notify()
            return entry.state

    def set_state(self, kid: str, action: str):
        """面板手动启用/停用。返回新的 KeyEntry, 找不到返回 None。"""
        e = self.by_kid(kid)
        if e is None:
            return None
        with self._lock:
            if action == "disable":
                e.state, e.until = "disabled", 0.0
            elif action == "enable":
                e.state, e.until, e.fails = "active", 0.0, 0
                e.last_error = ""
            else:
                return None
            self._notify()
        return e

    def _notify(self):
        """必须在持有 self._lock 时调用。异常不能打断请求路径。"""
        cb = self.on_change
        if cb is None:
            return
        try:
            cb()
        except Exception as e:
            sys.stderr.write(f"[proxy] key 状态持久化失败: {e!r}\n")

    def max_attempts(self) -> int:
        return max(1, min(self.MAX_ATTEMPTS, len(self.entries)))

    def exhausted_message(self, now: float | None = None) -> str:
        now = time.time() if now is None else now
        parts = []
        for e in self.entries:
            if e.state == "disabled":
                why = "已停用"
            elif e.available(now):
                why = "可用"
            else:
                left = max(0, int(e.until - now))
                why = "%s, %d 秒后重试" % (e.state_label(now), left)
            parts.append("%s(%s)" % (e.label or e.kid, why))
        detail = ", ".join(parts) if parts else "未配置任何 key"
        return ("all upstream keys are unavailable: " + detail +
                " -- check the key status panel, or enable one manually")

    def snapshot(self, now: float | None = None) -> list:
        now = time.time() if now is None else now
        with self._lock:
            return [e.dump(now) for e in self.entries]

    def dump_state(self) -> list:
        with self._lock:
            return [{"kid": e.kid, "label": e.label, "state": e.state,
                     "until": e.until, "fails": e.fails,
                     "last_error": e.last_error, "last_status": e.last_status}
                    for e in self.entries]

    def load_state(self, rows) -> int:
        """恢复上次运行的判定结果。

        重启不该让一个已经被上游判无效的 key 立刻复活 —— 否则每次重启都
        要把所有坏 key 重新撞一遍 401, 日志里全是噪声。冷却到期的会自然
        变回"待验证", 不需要人工干预。
        """
        n = 0
        by_kid = {r.get("kid"): r for r in (rows or []) if r.get("kid")}
        with self._lock:
            for e in self.entries:
                r = by_kid.get(e.kid)
                if not r:
                    continue
                state = r.get("state") or "active"
                if state not in ("active", "cooling", "exhausted",
                                 "invalid", "disabled"):
                    continue
                e.state = state
                e.until = float(r.get("until") or 0.0)
                e.fails = int(r.get("fails") or 0)
                e.last_error = r.get("last_error") or ""
                e.last_status = int(r.get("last_status") or 0)
                n += 1
        return n


# ================================================================ 归一化

_VOLATILE_PATTERNS = [
    re.compile(r"<current_time>.*?</current_time>", re.S),
    re.compile(r"\d{4}-\d{2}-\d{2}(?:[T ]\d{2}:\d{2}(?::\d{2})?(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?)?"),
    re.compile(
        r"\b(?:Mon|Tue|Wed|Thu|Fri|Sat|Sun)[a-z]*,?\s+"
        r"(?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)[a-z]*\s+"
        r"\d{1,2},\s+\d{4}\b"
    ),
    re.compile(r"\b\d{1,2}:\d{2}(?::\d{2})?\s*(?:GMT|UTC)?[+-]?\d{0,4}\b"),
]

_strip_warned = False
_strip_lock = threading.Lock()


def _normalize(text: str, strip: bool) -> str:
    global _strip_warned
    if not strip or not text:
        return text
    out = text
    for pat in _VOLATILE_PATTERNS:
        if pat.search(out):
            out = pat.sub("\x00", out)
    if out != text:
        with _strip_lock:
            if not _strip_warned:
                _strip_warned = True
                sys.stderr.write(
                    "[proxy] 注意: 请求含时间类易变文本, 已归一化。\n"
                    "[proxy]       若在前缀区, 上游缓存仍会 miss (前缀变了, 非本脚本可控)。\n"
                )
    return out


def _sha(s: str, n: int = 24) -> str:
    return hashlib.sha256(s.encode("utf-8", "replace")).hexdigest()[:n]


def _chain_step(prev: str, item: str) -> str:
    """前缀链的一步: H(k) = sha(H(k-1) + msg_k), H(0) = ""。

    用来把一个会话的"前缀"压成一个 32 字符的摘要: 两条历史在长度 k 上的
    摘要相同, 当且仅当前 k 条消息逐条相同。这样重启后不需要把整段历史留住,
    也能判断"这条请求是不是接着某个旧会话在说"。
    """
    return _sha(prev + "\x1f" + item, 32)


# ================================================================ 多模态识别

# OpenAI / Anthropic / Gemini 常见的图片与媒体块类型
_IMAGE_TYPES = {"image_url", "input_image", "image"}
_AUDIO_TYPES = {"input_audio", "audio"}
_VIDEO_TYPES = {"video", "video_url"}


def _media_digest(url: str) -> str:
    """对大对象 (base64 data URL) 只摘要首段 + 长度, 保证稳定又便宜。"""
    if url.startswith("data:"):
        head = url[:4096]
        return _sha(f"{len(url)}:{head}", 16)
    return _sha(url, 16)


# 入站血缘头 (只读)。WorkBuddy 起子代理时会带上 X-Parent-Conversation-ID,
# 但主键 X-Conversation-ID 永远指向子自己 —— 也就是说它给了"链路", 没给
# "用谁的缓存"。记下来是为了回答两件事: ① 子代理请求占多大比例; ② 带父 id
# 的那些, 其消息前缀是否真与父同源 (决定"按父 id 归一化缓存键"到底能不能
# 吃到缓存 —— 如果子代理拿到的是压缩摘要, 对上了键也白对)。
# 只取前 8 位: 够区分不同会话, 又不把完整 id 落进日志。
_LINEAGE_HEADERS = (
    # (header, 标签, 截断长度)。agent 给 12: 实测有 "compacting"/"compaction"
    # 这种比 8 个字符长的取值, 截到 8 会变成 "compacti", 分不清是哪个。
    ("X-Conversation-ID", "conv", 8),
    ("X-Parent-Conversation-ID", "par", 8),
    ("X-Agent-Type", "agent", 12),
)
# 压缩是缓存 miss 的头号嫌疑: 客户端一旦压缩, 前缀被重写, 整段重读。
_COMPACT_HEADERS = ("X-Compaction", "X-Context-Compacted")

# X-Agent-Type 允许的字符。刻意不用 str.isalnum(): 它对中文、全角字母和
# 带重音的字母都判 True, 那类值会原样进面板列和 CSV。
_AGENT_CHARS = frozenset("abcdefghijklmnopqrstuvwxyz0123456789._-")

# 客户端原地压缩的指纹。WorkBuddy 在长会话里做 in-place 压缩时, 会在
# system prompt 之后插一条 <system-reminder data-role="compact-summary">,
# 把前面几十万 token 的历史换成一段摘要 —— 但 X-Conversation-ID 不变。
# 于是同一个缓存命名空间里的前缀被原地改写, 上游只剩压缩点之前的部分
# (通常是那一大块 system prompt) 还能命中。实测两次都是 cached=33536。
_COMPACT_MARKERS = ("compact-summary", 'data-role="compact', "compact_summary")


def _is_compact_msg(m) -> bool:
    """这条消息是不是客户端插入的压缩摘要。

    只扫开头一段: 标记就在 system-reminder 的起始标签里, 没必要为一条
    23 万 token 的请求去遍历全部文本。
    """
    if not isinstance(m, dict):
        return False
    c = m.get("content")
    if isinstance(c, str):
        head = c[:2000]
    elif isinstance(c, list):
        bits, total = [], 0
        for part in c:
            if isinstance(part, dict) and isinstance(part.get("text"), str):
                piece = part["text"][:400]
                bits.append(piece)
                total += len(piece)
            if total > 2000:
                break
        head = "".join(bits)
    else:
        return False
    return any(k in head for k in _COMPACT_MARKERS)


def _lineage_hint(headers) -> str:
    """把入站会话血缘头压成一行短摘要; 一个都没有就返回空串 (不占日志)。

    客户端不保证发这些头 (原生 opencode 只发 x-opencode-session), 所以这里
    必须对缺失、空值、非字符串全部容错, 绝不能因为日志把请求搞挂。
    """
    if headers is None:
        return ""
    out = []
    for name, tag, cap in _LINEAGE_HEADERS:
        try:
            v = headers.get(name)
        except Exception:
            v = None
        if isinstance(v, str):
            v = v.strip()
            if v:
                out.append(f"{tag}={v[:cap]}")
    for name in _COMPACT_HEADERS:
        try:
            if (headers.get(name) or "").strip():
                out.append("cmp=1")
                break
        except Exception:
            pass
    return " ".join(out)


def _agent_type(headers) -> str:
    """客户端声明的 agent 类型 (X-Agent-Type), 用于在面板上区分请求来源。

    实测取值: main / subagent / team / compacting。三者的缓存行为完全不同 ——
    main 是正常追加, subagent 每次 2 条消息 25k token, team 首轮会把整份
    共享 transcript (340k+) 灌进来, compacting 则要读全文再摘要 (388k)。
    所以这一列是"这笔钱花在哪种形态上"的唯一线索。

    归一化: 小写、只留 ASCII 的 [a-z0-9._-]、截 24 字符。不做白名单 ——
    客户端以后加新类型时, 面板原样显示比归成 "other" 有用。
    """
    if headers is None:
        return ""
    try:
        v = headers.get("X-Agent-Type")
    except Exception:          # 面板字段不值得让请求失败
        return ""
    if not isinstance(v, str):
        return ""
    # 注意不能写 ch.isalnum(): 它对中文、全角字母、带重音字母都返回 True,
    # 于是"归一化"会漏掉一整类字符, 面板列宽和注释里的承诺都对不上。
    v = "".join(ch for ch in v.strip().lower()[:24] if ch in _AGENT_CHARS)
    return v


def _affinity(headers) -> str:
    """客户端声明的会话归属 id, 用作**缓存命名空间**。

    WorkBuddy 每个模型请求都带 X-Conversation-ID (实测 100%), 同一个会话内
    恒定。所以它是我们能拿到的最稳定的"这段历史属于谁"的信号, 比拿消息
    指纹现算可靠得多: 指纹一变 (改图 / system-reminder 改写 / 工具结果重排)
    就换命名空间, 上游那整段缓存立刻读不到; 而 conv 不会变。

    原生 opencode 客户端不发这个头, 返回空串, 调用方回退到指纹模式。
    """
    if headers is None:
        return ""
    try:
        v = headers.get("X-Conversation-ID")
    except Exception:          # 诊断信息不值得让请求失败
        return ""
    if not isinstance(v, str):
        return ""
    v = v.strip()
    # UUID 是 36 字符; 留 128 只是防御异常客户端把整个 header 塞进来。
    return v[:128]


def _scan_modalities(messages) -> dict:
    """统计请求里出现的输入模态与图片数量。"""
    images = 0
    mods = {"text": False, "image": False, "audio": False, "video": False}
    if not isinstance(messages, list):
        return {"count": 0, "modalities": "text", "audio": 0, "video": 0}
    audio = video = 0
    for m in messages:
        if not isinstance(m, dict):
            continue
        c = m.get("content")
        if isinstance(c, str):
            if c:
                mods["text"] = True
            continue
        if not isinstance(c, list):
            continue
        for item in c:
            if not isinstance(item, dict):
                continue
            t = item.get("type") or ""
            if t in _IMAGE_TYPES or "image" in str(t):
                images += 1
                mods["image"] = True
            elif t in _AUDIO_TYPES:
                audio += 1
                mods["audio"] = True
            elif t in _VIDEO_TYPES:
                video += 1
                mods["video"] = True
            elif "text" in item:
                mods["text"] = True
            elif "image_url" in item:
                images += 1
                mods["image"] = True
        # 部分客户端把图片放在顶层 image_url
        if m.get("image_url"):
            images += 1
            mods["image"] = True
    labels = [k for k, v in mods.items() if v]
    return {"count": images, "modalities": "+".join(labels) or "text",
            "audio": audio, "video": video}


def _responses_view(body: dict) -> list:
    """把 Responses 请求的 input 投影成 chat 形状的消息列表。

    只为复用会话识别与缓存诊断 —— 它们都建立在"消息列表 + 逐条指纹"上,
    而 responses 的 input 是一串 item。投影必须是确定性的: 同一段对话历史
    每轮都要得到同样指纹, 否则会话 id 每次都变, 缓存诊断永远在报新会话。

    reasoning item 被跳过: 它带着每轮都变的 encrypted_content, 而且不可读,
    放进指纹只会让会话漂移。
    """
    out = []
    ins = body.get("instructions")
    if isinstance(ins, str) and ins.strip():
        out.append({"role": "system", "content": ins})
    inp = body.get("input")
    if isinstance(inp, str):
        out.append({"role": "user", "content": inp})
        return out
    if not isinstance(inp, list):
        return out
    for it in inp:
        if isinstance(it, str):
            out.append({"role": "user", "content": it})
            continue
        if not isinstance(it, dict):
            continue
        t = it.get("type") or "message"
        if t == "message":
            out.append({"role": it.get("role") or "user",
                        "content": it.get("content")})
        elif t == "function_call":
            out.append({"role": "assistant", "content": None, "tool_calls": [{
                "id": it.get("call_id") or it.get("id") or "",
                "type": "function",
                "function": {"name": it.get("name") or "",
                             "arguments": it.get("arguments") or ""}}]})
        elif t == "function_call_output":
            out.append({"role": "tool",
                        "tool_call_id": it.get("call_id") or "",
                        "content": it.get("output")})
        elif t == "reasoning":
            continue
        elif t.endswith("_call"):        # local_shell_call / computer_call 等
            out.append({"role": "assistant", "content": None, "tool_calls": [{
                "id": it.get("call_id") or it.get("id") or "",
                "type": "function",
                "function": {"name": t,
                             "arguments": json.dumps(it.get("action") or {},
                                                     sort_keys=True,
                                                     ensure_ascii=False)}}]})
        elif t.endswith("_output"):      # local_shell_call_output 等
            out.append({"role": "tool",
                        "tool_call_id": it.get("call_id") or "",
                        "content": it.get("output")})
        else:
            # 未知 item 不丢: 用稳定序列化参与指纹, 至少不会让它每次
            # 都算成"新增内容"。
            out.append({"role": "user", "content": json.dumps(
                it, sort_keys=True, ensure_ascii=False)})
    return out


def _anthropic_parts(content):
    """把 Anthropic 的 content (str 或 block 列表) 归一成 chat 风格的 parts。

    为什么要转而不是原样塞: _scan_modalities / _msg_signature 认的是
    image_url 那一套, 而 Anthropic 的图片是 {"type":"image","source":...}。
    原样塞进去, 图片块在指纹里会被算成空 URL —— 两张不同的截图会被判成
    同一条消息, 会话和缓存诊断都会串。
    """
    if isinstance(content, str):
        return [{"type": "text", "text": content}]
    if not isinstance(content, list):
        return []
    out = []
    for b in content:
        if not isinstance(b, dict):
            continue
        t = b.get("type") or ""
        if t == "text":
            out.append({"type": "text", "text": b.get("text") or ""})
        elif t == "image":
            src = b.get("source") or {}
            url = src.get("url") or ""
            if not url and src.get("data"):
                url = "data:%s;base64,%s" % (
                    src.get("media_type") or "image/png", src.get("data"))
            out.append({"type": "image_url", "image_url": {"url": url}})
        elif t in ("thinking", "redacted_thinking"):
            # 与 responses 的 reasoning item 同理: 每轮都变且不可读
            continue
        else:
            out.append({"type": "text", "text": json.dumps(
                b, sort_keys=True, ensure_ascii=False)})
    return out


def _messages_view(body: dict) -> list:
    """把 Anthropic Messages 请求投影成 chat 形状的消息列表。

    和 _responses_view 一个用途: 复用会话识别、缓存诊断与模态统计。
    tool_use / tool_result 必须分别映射成 assistant.tool_calls 与 tool 消息,
    否则一轮工具回环在指纹里会看不出"上一轮调了什么"。
    """
    out = []
    sysb = body.get("system")
    if isinstance(sysb, str):
        sys_text = sysb
    else:
        sys_text = "".join(p.get("text") or ""
                           for p in _anthropic_parts(sysb))
    if sys_text.strip():
        out.append({"role": "system", "content": sys_text})

    msgs = body.get("messages")
    if not isinstance(msgs, list):
        return out
    for m in msgs:
        if not isinstance(m, dict):
            continue
        role = m.get("role") or "user"
        c = m.get("content")
        if isinstance(c, str):
            out.append({"role": role, "content": c})
            continue
        if not isinstance(c, list):
            continue
        parts, tool_calls, tool_results = [], [], []
        for b in c:
            if not isinstance(b, dict):
                continue
            t = b.get("type") or ""
            if t == "tool_use":
                tool_calls.append({
                    "id": b.get("id") or "",
                    "type": "function",
                    "function": {"name": b.get("name") or "",
                                 "arguments": json.dumps(
                                     b.get("input") if b.get("input") is not None
                                     else {}, sort_keys=True,
                                     ensure_ascii=False)}})
            elif t == "tool_result":
                tool_results.append(b)
            else:
                parts.extend(_anthropic_parts([b]))
        # 一条 user 消息里可以同时有多个 tool_result: 展开成多条 tool 消息,
        # 与 chat 协议的形状一致 (一条 tool_calls 一个结果)。
        for b in tool_results:
            out.append({"role": "tool",
                        "tool_call_id": b.get("tool_use_id") or "",
                        "content": _anthropic_parts(b.get("content"))})
        if tool_calls:
            out.append({"role": "assistant",
                        "content": parts or None, "tool_calls": tool_calls})
        elif parts:
            out.append({"role": role, "content": parts})
        elif tool_results:
            continue
        else:
            out.append({"role": role, "content": []})
    return out


def _msg_signature(m: dict, strip: bool) -> str:
    parts = [str(m.get("role", ""))]
    c = m.get("content")
    if isinstance(c, str):
        parts.append(_normalize(c, strip))
    elif isinstance(c, list):
        for item in c:
            if not isinstance(item, dict):
                parts.append(repr(item))
                continue
            if "text" in item and item.get("type") not in _IMAGE_TYPES:
                parts.append(_normalize(str(item.get("text", "")), strip))
            elif item.get("type") in _IMAGE_TYPES:
                iu = item.get("image_url")
                url = iu.get("url") if isinstance(iu, dict) else (iu or item.get("url") or "")
                parts.append("img:" + _media_digest(str(url)))
            elif item.get("type") in _AUDIO_TYPES:
                parts.append("aud:" + _media_digest(json.dumps(item, sort_keys=True)[:4096]))
            elif item.get("type") in _VIDEO_TYPES:
                parts.append("vid:" + _media_digest(json.dumps(item, sort_keys=True)[:4096]))
            else:
                parts.append("other:" + json.dumps(item, sort_keys=True, ensure_ascii=False))
    elif c is not None:
        parts.append(repr(c))

    tc = m.get("tool_calls")
    if tc:
        parts.append("tc:" + json.dumps(tc, sort_keys=True, ensure_ascii=False))
    for k in ("tool_call_id", "name"):
        v = m.get(k)
        if v is not None:
            parts.append(f"{k}={v}")
    return _sha("\x1f".join(parts), 24)


# ================================================================ 会话注册表

class CacheDiag:
    """缓存命中诊断。

    目的: 回答"这一轮为什么没命中缓存", 而不是只记一个命中率数字。
    判定依据是 upstream 返回的 cached_tokens 与上一轮同会话的比较:
      - cached 上升      -> 前缀被正常复用
      - cached 归零      -> 前缀在某处被破坏, 需要定位是哪条消息变了
      - cached 不增不减  -> 可能总量没到缓存块粒度, 或对话没变长

    定位方法: 记下上一轮每条消息的指纹, 与本轮逐条比对, 找出
    "第一次分叉"的位置。那个位置之前的部分还能命中,
    之后全部作废 —— 这就是要报给用户的结论。
    """

    # ---- 判定"同一段对话"的门槛 ----
    #
    # 为什么不能只看公共前缀长度: 第 0 条永远是同一段 system prompt
    # ("This conversation is powered by ..."), 所以任意两个请求的前缀
    # 至少有 1 条相同。只凭 k >= 1 就认定"这是同一段对话的后续",
    # 会把一个全新会话认成某个无关会话的延续 —— 首轮的 miss 于是被
    # 报成"前缀被破坏"。实测 8 条 MISS! 告警里 4 条都是这个原因。
    #
    # 为什么也不能只看比例: 新会话首轮往往只有 2 条消息, "重合 1 条 /
    # 共 2 条" = 50%, 任何比例门槛在分母这么小时都会放行。
    #
    # 为什么也不能只用绝对条数: 真正的小会话 (6 条) 追加一轮后重合 6 条,
    # 单看绝对数会把真异常挡在门外。
    #
    # 所以两个条件必须同时成立:
    #   重合条数 >= MIN_SHARED_MSGS  (排除"只有 system prompt 相同")
    #   重合占比 >= 2/3              (排除"只撞上零散几条")
    MIN_SHARED_MSGS = 3

    # 空闲多少分钟之后, "前缀完整但命中骤降"可以归因为上游 prompt cache
    # 过期。12-12 全天 5078 条明细的实测接缝: <=32 分钟续轮仍有 95%+,
    # 45 分钟掉到 0.7%, 82 分钟 0%。取 30 作为保守下界: 比它短的空隙
    # 不该拿 TTL 当解释, 那是真的缓存被破坏。
    IDLE_MIN_MINUTES = 30.0

    def __init__(self, verbose: bool = True):
        self.verbose = verbose
        self._lock = threading.Lock()
        self._last: dict[str, tuple] = {}      # sid -> 上轮原始指纹
        self._last_meta: dict[str, dict] = {}  # sid -> 上轮 {model, ts, cached}
        self.events: list[dict] = []
        self.max_events = 500
        self._raw: SessionRegistry | None = None
        # 回查库内上一轮 (sid -> {ts, prompt, cached, agent})。没有它的话,
        # 进程重启/基线淘汰之后的第一条请求只能报"首轮", 而它往往明明是
        # 第 485 轮, 真实原因是空闲太久上游缓存过期。
        self._prev_lookup = None

    def raw_sig(self, messages) -> tuple:
        """原始字节指纹 (不做时间归一化)。

        为什么诊断不能用会话指纹: 会话指纹为了"跨轮稳定"会把
        "当前时间 19:40:11" 这类易变文本归一成同一个值 —— 而
        上游缓存是按**原始字节**做前缀匹配的。于是上游明明 miss 了,
        诊断却认为前缀没变, 查不出原因 (实测: 只换时间戳时
        strip=True 指纹相同, strip=False 不同)。
        所以诊断必须用 strip=False 的那一套。
        """
        if self._raw is None:
            self._raw = SessionRegistry(max_entries=8, strip=False)
        return self._raw.build_sig(messages)

    @staticmethod
    def _preview(m: dict, n: int = 40) -> str:
        c = m.get("content")
        if isinstance(c, list):
            c = " ".join(str(x.get("text", "")) for x in c if isinstance(x, dict))
        c = (c or "").replace("\n", " ").strip()
        return c[:n] + ("…" if len(c) > n else "")

    def attach_prev_lookup(self, fn):
        """注入"查库内上一轮"的回调: fn(sid) -> {ts, prompt, cached, agent}。

        只读, 不参与定键; 查不到 (新会话 / 库异常) 就当没有。
        """
        self._prev_lookup = fn

    def compare(self, sid: str, sig: tuple, msgs: list, model: str) -> dict:
        """找出与本次请求共享最长前缀的历史轮次, 与它比对。

        为什么不能只看同 sid 的上一轮: 会话 ID 是靠前缀链算出来的,
        前缀一旦被改写 (比如 system prompt 里加了时间戳), sid 就变了,
        于是"同 sid 的上一轮"根本不存在, 诊断会误判成"首轮"而
        静默放过 —— 恰恰是最该报警的那种情况 (实测: 只改第 3 条消息,
        cached 从 1152 掉到 0, 但 sid 变了, 旧逻辑记成"首轮")。

        上游缓存的本质是"最长公共前缀"。所以诊断也必须这么找:
        在所有历史记录里挑公共前缀最长的那个, 它才是本轮真正
        应该复用 (却没复用成功) 的基准。
        """
        with self._lock:
            # 统一用"这段对话还能复用多少"来判断候选是否可信。
            # 前缀长度 k 与整体重合度 ov 是两件事: 第 1 条被改写时 k 会
            # 掉到 1, 但其余 160 条仍完全一致 —— 那种情况恰恰最该报警,
            # 不能因为 k 小就把候选整个丢掉。
            def _prefix_len(a: tuple, b: tuple) -> int:
                k = 0
                n = min(len(a), len(b))
                while k < n and a[k] == b[k]:
                    k += 1
                return k

            def _shared(a: tuple, b: tuple) -> int:
                return sum(1 for i in range(min(len(a), len(b)))
                           if a[i] == b[i])

            def _trust(shared: int, total: int) -> bool:
                """重合 shared 条 (共 total 条可比) 是否足以判定同一段对话。"""
                if shared < self.MIN_SHARED_MSGS:
                    return False
                return shared * 3 >= total * 2

            # 先按 sid 取: sid 是靠前缀链算出来的, 同 sid 说明前缀一路匹配,
            # 天然可信。但 sid 变了不代表换了对话 (首条被改写就会变 sid),
            # 所以后面还要兜底。
            cand: list[tuple[str, tuple, dict]] = []
            if sid in self._last:
                cand.append((sid, self._last[sid], self._last_meta.get(sid, {})))

            # 兜底一: 最长公共前缀。要求前缀够长才算数, 否则"只有
            # system prompt 相同"会被当成同一段对话。
            best_other, best_k = None, 0
            for k2, s2 in self._last.items():
                if k2 == sid or not s2:
                    continue
                k = _prefix_len(s2, sig)
                if k > best_k:
                    best_k, best_other = k, k2
            if best_other is not None and best_k >= self.MIN_SHARED_MSGS:
                cand.append((best_other, self._last[best_other],
                             self._last_meta.get(best_other, {})))

            # 兜底二: 第 0 条被改写导致公共前缀为 0 时, 前缀长度判断
            # 完全失效 (最坏情况: system prompt 里插了时间戳, 整条前缀作废,
            # 恰恰最该报警)。这时改用"整体重合度": 同一段对话被改了开头,
            # 其余消息仍会大量重合; 真正的新对话则只有 system prompt 重合。
            #
            # 这里的门槛就是修误报的关键。新会话首轮通常只有 2 条消息,
            # 与任意历史的重合数 = 1 (只有 system prompt), 必须判为不可信;
            # 而真实案例 166 条 vs 162 条能重合约 161 条, 必须判为可信。
            # MIN_SHARED_MSGS 同时挡住"2 条里中 1 条 = 50%"这种分母陷阱。
            if not cand:
                best_ov, best_ov_key, best_len = 0, None, 0
                for k2, s2 in self._last.items():
                    if not s2:
                        continue
                    ov = _shared(s2, sig)
                    if ov > best_ov:
                        best_ov, best_ov_key = ov, k2
                        best_len = min(len(s2), len(sig))
                if best_ov_key is not None and _trust(best_ov, best_len):
                    cand.append((best_ov_key, self._last[best_ov_key],
                                 self._last_meta.get(best_ov_key, {})))

            # 选公共前缀最长的那个候选; 前缀打平时取整体重合度更高的,
            # 否则会因为遍历顺序挑中一个关系更远的会话, prev_cached 跟着串号。
            chosen, chosen_k, chosen_ov = None, -1, -1
            for csid, csig, cmeta in cand:
                k = _prefix_len(csig, sig)
                ov = _shared(csig, sig)
                if k > chosen_k or (k == chosen_k and ov > chosen_ov):
                    chosen, chosen_k, chosen_ov = (csid, csig, cmeta), k, ov
            prev_sig = chosen[1] if chosen else None
            prev_meta = chosen[2] if chosen else {}
            base_sid = chosen[0] if chosen else None
            # 是否确认是同一段对话的后续。prev_sig 存在就说明找到了可信
            # 基准 (候选都是过了 _trust 门槛的), 否则本轮就是首轮。
            same_conv = prev_sig is not None

            # 内存里没有基线 (刚重启, 或该会话的基线被淘汰), 但库里还有它
            # 上一轮的记录。不查的话只能报"首轮", 于是 12-12 23:09 那条
            # "第 485 轮、空闲 45 分钟后缓存过期、单价贵 41 倍"会被写成
            # "首轮, miss 正常"——结论对不上, 而且 0 条匹配也跟着失去意义。
            prev_db = None
            if not same_conv and self._prev_lookup is not None:
                try:
                    prev_db = self._prev_lookup(sid)
                except Exception:
                    prev_db = None

            d = {"sid": sid, "model": model, "msgs": len(sig),
                 "prev_msgs": len(prev_sig) if prev_sig is not None else None,
                 "first_turn": not same_conv,
                 "same_conversation": same_conv,
                 "base_sid": base_sid,
                 "sid_changed": bool(base_sid and base_sid != sid),
                 "compressed": False,
                 "truncated": False,
                 "diverge_at": None, "diverge_reason": "", "diverge_text": "",
                 "model_switched": bool(prev_meta.get("model")
                                        and prev_meta["model"] != model)}
            if prev_db:
                # 这个会话在库里有过记录 —— 不管内存记不记得, 它都不是首轮。
                # 顺手把"空了多久"算出来, 那是判断上游缓存是否过期的唯一依据。
                d["first_turn"] = False
                d["prev_from_db"] = True
                d["db_prev_cached"] = prev_db.get("cached") or 0
                try:
                    d["idle_min"] = max(
                        0.0, (time.time() - float(prev_db.get("ts") or 0)) / 60.0)
                except (TypeError, ValueError):
                    d["idle_min"] = None
            elif prev_meta.get("ts"):
                # 内存基线还在, 也照样能算间隔 —— _last_meta 里存着上一轮的
                # 比对时刻。写进 idle_gap 而不是 idle_min: 后者是要落库、要
                # 上面板的一列, 每轮都填会让每一行都挂一个"闲 0m"。只有真
                # 判成空闲过期时, 才把它提升成 idle_min (见下方结论分支)。
                try:
                    d["idle_gap"] = max(
                        0.0, (time.time() - float(prev_meta["ts"])) / 60.0)
                except (TypeError, ValueError):
                    d["idle_gap"] = None
            if prev_sig is not None:
                k = chosen_k
                d["kept"] = k
                # 只有同一段对话才谈得上"分叉"。新会话与本轮的长度差
                # 不代表任何前缀关系, 报分叉位置只会制造噪音。
                if k == 0 and min(len(prev_sig), len(sig)) > 0:
                    # 公共前缀 0: 首条就被改写, 上游一个 token 都复用不到
                    d["diverge_at"] = 0
                    if msgs and isinstance(msgs[0], dict):
                        d["diverge_text"] = (f"role={msgs[0].get('role')} "
                                             f"{self._preview(msgs[0])!r}")
                        d["compressed"] = _is_compact_msg(msgs[0])
                    d["diverge_reason"] = "首条即分叉 (最坏: 整条前缀作废)"
                elif k < min(len(prev_sig), len(sig)):
                    d["diverge_at"] = k
                    # 找出是哪条消息变了, 给人看得懂的原因
                    if k < len(msgs) and isinstance(msgs[k], dict):
                        cur = msgs[k]
                        d["diverge_text"] = (f"role={cur.get('role')} "
                                             f"{self._preview(cur)!r}")
                        d["diverge_reason"] = "该条消息内容与上轮不同"
                        if k == 0:
                            d["diverge_reason"] = "首条即分叉 (最坏: 整条前缀作废)"
                        # 分叉点是压缩摘要 -> 客户端原地压缩, 不是缓存被破坏。
                        # 判据看完整消息而不是 _preview 的 40 字符截断。
                        d["compressed"] = _is_compact_msg(cur)
                else:
                    d["kept"] = k
                    if len(sig) > len(prev_sig):
                        d["diverge_reason"] = f"正常追加 {len(sig)-len(prev_sig)} 条"
                    elif len(sig) < len(prev_sig):
                        # 走到这里说明 k == min(...) == len(sig): 本轮的历史是
                        # 上轮的**完整前缀**, 只是变短了。这是回退/重开, 不是
                        # 缓存被破坏 —— 上游那一段前缀仍然有效, cached 变小
                        # 只是因为本轮 prompt 本身变小了。
                        d["truncated"] = True
                        d["diverge_reason"] = (f"消息变少 {len(prev_sig)-len(sig)} 条 "
                                               f"(会话回退/历史被截断)")
            # 更新基线。注意必须把上一轮的 cached 带过来:
            # record() 要靠它判断"cached 是从有到无, 还是一直没有",
            # 如果这里整个覆盖掉 (曾经就是这样), prev_c 恒为 None,
            # "缓存从有到无"和"cached 下降"两个分支永远不会触发,
            # 真正的缓存破坏会被误报成"持续 miss"。
            self._last[sid] = sig
            self._last_meta[sid] = {"model": model, "ts": time.time(),
                                    "cached": prev_meta.get("cached")}
            if len(self._last) > 512:
                old = sorted(self._last_meta.items(), key=lambda kv: kv[1]["ts"])[:128]
                for k2, _ in old:
                    self._last.pop(k2, None)
                    self._last_meta.pop(k2, None)
            return d

    def record(self, d: dict, usage: dict, ttft, dur):
        """拿到上游 usage 后补全诊断并决定是否告警。"""
        p = usage.get("prompt_tokens") or 0
        c = usage.get("cached_tokens") or 0
        d.update({"prompt": p, "cached": c,
                  "hit": (c / p) if p else 0.0,
                  "ttft_ms": ttft, "dur_ms": dur})
        # 上一轮的 cached 必须在锁内取: compare() 已经写入本轮基线,
        # 而并发的另一轮可能正好在这两步之间覆盖它。
        #
        # 但只有在确认"base_sid 是本轮同一段对话"时才允许回退。否则一个
        # 全新会话会继承无关会话的 cached, 报出"cached 下降 (107264->13056)"
        # 这种假跌幅 —— 数字看起来很具体, 反而比不报更误导。
        with self._lock:
            prev_c = self._last_meta.get(d["sid"], {}).get("cached")
            if prev_c is None:
                base = d.get("base_sid")
                if base and d.get("same_conversation"):
                    prev_c = self._last_meta.get(base, {}).get("cached")
        # 内存里没有 (重启/淘汰), 但库里查到了上一条 —— 用它, 别浪费。
        if prev_c is None and d.get("prev_from_db"):
            prev_c = d.get("db_prev_cached")
        d["prev_cached"] = prev_c
        # 结论。顺序很重要: 先排除"物理上不可能命中"的情形,
        # 剩下的 cached==0 才是真的异常。
        #
        # 注意 prev_c 为 None 时绝不能报"破坏"/"下降": 没有可比的上轮,
        # 就无从判断缓存是否变少了。这类请求只能是"首轮"或"持续 miss"。
        if d["first_turn"]:
            d["verdict"] = "首轮 (无可复用前缀, miss 正常)"
        elif d.get("truncated"):
            # 会话回退 / 上下文被压缩后重开: 本轮历史是上轮的完整前缀, 只是
            # 变短。cached 必然比上一轮小 (prompt 本身就小了), 这不是缓存
            # 失效, 更不该报"全额计费"。实测 12-12 21:04 一条 359->3 条的
            # 回退被报成"前缀失效", 实际命中 57.8% (省下的正是系统提示)。
            d["verdict"] = (f"会话回退 (历史 {d.get('prev_msgs')}->{d['msgs']} 条): "
                            f"前缀完整, cached 变小属正常")
        elif d.get("compressed"):
            # 客户端原地压缩: 历史被一条摘要替换, 但 X-Conversation-ID 没变,
            # 于是同一个缓存命名空间里的前缀被改写。压缩点之前的部分
            # (通常是那一大块 system prompt) 一般仍然命中, 之后全部要重算。
            # 这是客户端行为, 不是缓存被破坏 —— 单列一类, 免得混进 bug 账。
            if c > 0:
                d["verdict"] = (f"客户端原地压缩 (历史被摘要替换): "
                                f"命中 {c} token 是压缩点之前的部分, 其余重算")
            else:
                d["verdict"] = ("客户端原地压缩 (历史被摘要替换): "
                                "压缩点之前也未能命中, 整段重算")
        elif p <= 1024 and c == 0:
            d["verdict"] = "prompt 过短, 未达缓存块粒度 (预期 miss)"
        elif (prev_c and prev_c >= 1024 and c < prev_c * 0.9
              and d.get("diverge_at") is None
              and (d.get("idle_gap") or 0.0) >= self.IDLE_MIN_MINUTES):
            # 基线还在、前缀一条都没变、上一轮命中一大截, 本轮却几乎清零。
            # 消息链完整就排除了"客户端改写了历史", 唯一剩下的解释是上游把
            # 缓存块丢了 —— 上游 prompt cache 有 TTL, 空久了就会过期。
            # 这类之前会被报成"cached 下降 -> 前缀部分失效"(alert), 于是每次
            # 长会话来一轮都被当成 bug 查。单列一类。
            gap = d["idle_gap"]
            d["idle"] = True
            d["idle_min"] = round(gap, 1)
            d["verdict"] = (f"空闲 {gap:.1f} 分钟后上游缓存过期 "
                            f"(上轮命中 {prev_c}, 本轮 {c}; 前缀未变)")
        elif (d.get("prev_from_db") and prev_c and prev_c >= 1024
              and c < prev_c * 0.9):
            # 内存基线丢了, 库里上一轮还命中一大截, 本轮却几乎清零。
            # 上游 prompt cache 有 TTL: 12-12 实测 32 分钟内续轮仍 95%+,
            # 45 分钟就掉到 0.7%, 82 分钟 0% —— 这是物理规律, 不是前缀被
            # 改写, 也不是我们的键出了问题。单列一类, 免得跟真故障混账。
            d["idle"] = True
            d["verdict"] = (f"空闲 {d.get('idle_min') or 0:.1f} 分钟后上游缓存过期 "
                            f"(上轮命中 {prev_c}, 本轮 {c})")
        elif d.get("prev_from_db") and prev_c:
            # 同样丢了基线, 但缓存还在 —— 这时候不该报警, 也不该说"首轮"。
            d["verdict"] = (f"基线丢失但命中未降 (空闲 {d.get('idle_min') or 0:.1f} 分钟): "
                            f"前缀仍被复用")
        elif c == 0 and prev_c is None:
            d["verdict"] = "持续 miss (无可比上轮)"
        elif c == 0 and prev_c:
            d["verdict"] = "缓存从有到无 -> 前缀被破坏"
        elif c == 0 and d.get("diverge_at") is not None:
            d["verdict"] = "前缀被改写, 且本轮未能命中任何缓存块"
        elif c == 0:
            d["verdict"] = "持续 miss"
        elif prev_c is not None and c < prev_c:
            d["verdict"] = f"cached 下降 ({prev_c}->{c}) -> 前缀部分失效"
        elif d.get("diverge_at") is not None and c > 0:
            # 前缀被改了, 但改的位置在命中范围之后 -> 仍有部分命中
            d["verdict"] = (f"前缀在第 {d['diverge_at']} 条被改写, "
                            f"但前 {c} token 仍命中")
        elif prev_c is not None and c > prev_c:
            d["verdict"] = "cached 增长 -> 前缀正常复用"
        elif d.get("diverge_reason", "").startswith("正常追加"):
            d["verdict"] = "cached 持平 (追问太短, 未跨过下一缓存块)"
        else:
            d["verdict"] = "cached 持平 (对话未变长)"
        # 更新基线的 cached
        with self._lock:
            if d["sid"] in self._last_meta:
                self._last_meta[d["sid"]]["cached"] = c
            self.events.append(d)
            if len(self.events) > self.max_events:
                del self.events[:len(self.events) - self.max_events]
        return d

    def report(self) -> dict:
        """汇总: 全局 + 按 verdict 分类 + 最坏会话。"""
        with self._lock:
            ev = [dict(e) for e in self.events]
        if not ev:
            return {"total": 0}
        tot_p = sum(e["prompt"] for e in ev)
        tot_c = sum(e["cached"] for e in ev)
        vc: dict[str, int] = {}
        for e in ev:
            vc[e.get("verdict", "?")] = vc.get(e.get("verdict", "?"), 0) + 1
        # 各会话的命中情况
        per: dict[str, dict] = {}
        for e in ev:
            s = per.setdefault(e["sid"], {"turns": 0, "prompt": 0, "cached": 0,
                                          "miss_streak": 0, "worst": ""})
            s["turns"] += 1
            s["prompt"] += e["prompt"]
            s["cached"] += e["cached"]
            if e["cached"] == 0 and e["prompt"] > 1024:
                s["miss_streak"] += 1
            if "破坏" in e.get("verdict", ""):
                s["worst"] = e.get("diverge_text") or e.get("verdict", "")
        return {
            "total": len(ev),
            "prompt_tokens": tot_p,
            "cached_tokens": tot_c,
            "hit_rate": (tot_c / tot_p) if tot_p else 0.0,
            "verdicts": vc,
            "sessions": len(per),
            "worst_sessions": sorted(
                [{"sid": k, **v} for k, v in per.items() if v["miss_streak"] >= 2],
                key=lambda x: -x["miss_streak"])[:10],
        }


class SessionRegistry:
    def __init__(self, max_entries: int = 1024, strip: bool = True,
                 spool=None):
        self._lock = threading.Lock()
        # 记录 = (指纹元组, sid, 该前缀的滚动摘要)。摘要用于落盘后跨重启认人。
        self._records: list[tuple[tuple, str, str]] = []
        self._max = max(16, max_entries)
        self._strip = strip
        self.new_sessions = 0
        self.reused = 0
        self.recovered = 0
        # 可选: 提供 load_session_prefix() / save_session_prefix() 的对象
        # (实际是 Store)。没有它也能正常工作, 只是重启后认不回会话。
        self._spool = spool
        self._durable: dict[str, tuple[str, int]] = {}
        # conv 模式专用: sid -> (消息条数, 那条前缀链的滚动摘要)。
        # 与 _durable 方向相反 (这里是 sid 正查), 所以单独一份。
        self._conv_durable: dict[str, tuple[int, str]] = {}
        if spool is not None:
            try:
                for sid, n, dig in spool.load_session_prefix():
                    self._durable[dig] = (sid, int(n))
            except Exception as e:      # 恢复失败只能退化成"重启就忘", 不能挡启动
                sys.stderr.write(f"[proxy] 会话前缀恢复失败, 忽略: {e}\n")
            try:
                for sid, n, dig in spool.load_conv_prefix():
                    self._conv_durable[sid] = (int(n), dig)
            except Exception as e:
                sys.stderr.write(f"[proxy] conv 会话摘要恢复失败, 忽略: {e}\n")
        # 增量指纹缓存: 每轮请求都重算整段历史是纯 CPU 浪费,
        # 而历史前缀在绝大多数轮次里是不变的。
        # 实测 100 条 / 458KB 的对话, 全量 19ms vs 增量 0.19ms (100x)。
        # 受 GIL 约束, 这段 CPU 会直接吃掉并发, 必须削掉。
        self._sig_cache: dict[str, str] = {}
        self._sig_order: list[str] = []
        self._sig_cap = 20000
        self._sig_lock = threading.Lock()
        self._buckets: dict[str, list[int]] = {}

    def _sig_of(self, m: dict) -> str:
        """单条消息签名, 带缓存。

        成本实测 (见 docs 注释): json.dumps 建键 0.69ms vs 直接算签名 7.26ms
        @172KB, 净收益 ~10x; 小消息收益更大。所以不设长度上限,
        只对超大单条消息 (>256KB, 多为 base64 图片) 退化为直接计算。

        列表形态的 content 之前没有长度保护: 键是 json.dumps 的原文, 而
        缓存会留 20000 条 —— 一张 500KB 的截图就是一条 500KB 的键, 图片多
        的会话 (Claude Code 每轮都贴屏) 能把常驻内存顶到 GB 级。所以超过
        64KB 的内容只把**摘要**放进键: 键的作用只是"稳定区分不同的消息",
        用摘要区分得一样准, 而内存占用变成常数。
        """
        c = m.get("content")
        size = len(c) if isinstance(c, str) else 0
        if size > (256 << 10):
            return _msg_signature(m, self._strip)
        if isinstance(c, str):
            content_key = c
        else:
            content_key = json.dumps(c, sort_keys=True, ensure_ascii=False)
            if len(content_key) > (64 << 10):
                content_key = "sha:" + _sha(content_key, 32)
        # 键必须覆盖 _msg_signature 用到的全部字段, 否则 role+content 相同
        # 但 tool_calls/tool_call_id 不同的消息会被误判为同一条,
        # 导致会话 ID 串号 (用户此前指出过的碰撞问题会以另一种形式复现)。
        tc = m.get("tool_calls")
        key = "\x1e".join((
            str(m.get("role", "")),
            str(size),
            content_key,
            json.dumps(tc, sort_keys=True, ensure_ascii=False) if tc else "",
            str(m.get("tool_call_id") or ""),
            str(m.get("name") or ""),
        ))
        hit = self._sig_cache.get(key)      # dict 读无需加锁, 单次原子
        if hit is not None:
            return hit
        v = _msg_signature(m, self._strip)
        with self._sig_lock:
            if key in self._sig_cache:      # 并发下可能已被别的线程算好
                return self._sig_cache[key]
            self._sig_cache[key] = v
            self._sig_order.append(key)
            if len(self._sig_order) > self._sig_cap:
                n = self._sig_cap // 4
                drop, self._sig_order = self._sig_order[:n], self._sig_order[n:]
                for k in drop:
                    self._sig_cache.pop(k, None)
        return v

    def build_sig(self, messages) -> tuple:
        if not isinstance(messages, list):
            return ()
        return tuple(self._sig_of(m) for m in messages if isinstance(m, dict))

    def resolve(self, sig: tuple, model: str = "",
                affinity: str = "", persist: bool = True) -> tuple[str, int]:
        """会话 ID 必须跨模型稳定: 同一对话切换模型时, 前缀仍应复用。
        因此 model 不参与指纹, 只在完全空消息时用于兜底。

        affinity 是客户端的 X-Conversation-ID, 这里**故意不用** —— 本类就是
        "指纹即键"的老行为, 保留它是为了让 --session-mode prefix 继续可对照。
        需要用它的子类见 ConvRegistry。

        persist 只对"键由内容决定"的调用方有意义: 键是从客户端头派生的时候,
        落盘没有任何用处(重启本来就不会变), 关掉它可以省掉一次写库。

        性能: 原实现每请求在全局锁内线性扫全部记录, 1024 条时单次 0.17ms,
        锁内排队后放大到 2.69ms (实测)。改为按首消息哈希分桶:
        前缀链的第一条消息必然相同才能匹配成功, 所以只需扫同桶候选,
        比较次数从 O(全部会话) 降到 O(同首消息的会话)。
        """
        if not sig:
            return "ses_" + _sha("empty:" + model, 32), 0
        head = sig[0]
        with self._lock:
            bucket = self._buckets.get(head, ())
            best_pos, best_k = -1, 0
            for pos in bucket:
                if pos >= len(self._records):
                    continue
                rs = self._records[pos][0]
                k = min(len(rs), len(sig))
                if k > best_k and rs[:k] == sig[:k]:
                    best_k, best_pos = k, pos
            if best_pos >= 0:
                rs, sid, dig = self._records[best_pos]
                # 只保留更长的那个前缀, 并刷新 LRU 位置
                if len(sig) >= len(rs):
                    anchor = ""
                    if len(sig) > len(rs):
                        for i in range(len(rs), len(sig)):
                            dig = _chain_step(dig, sig[i])
                            if i == 1:
                                anchor = dig
                    self._records[best_pos] = (sig, sid, dig)
                    # 会话从"只有 1 条"长到"有完整前缀"时补记一次:
                    # 1 条消息就是 system prompt, 几乎人人相同, 不能当身份。
                    if len(rs) < 2 and persist:
                        self._spool_save(sid, len(sig), dig, anchor)
                self._records.append(self._records.pop(best_pos))
                self._reindex()
                self.reused += 1
                return sid, best_k

            # 内存里没有: 先看持久化里有没有"这段前缀的旧主人"。走到这里的
            # 典型场景是刚重启 (内存表空), 但它对"前缀中段被改写"同样有效。
            sid, mlen = None, 0
            dig = ""
            anchor = ""
            for i, item in enumerate(sig):
                dig = _chain_step(dig, item)
                if i == 1:
                    anchor = dig
                # i>=1: 至少两条消息才算证据, 单独一场 system prompt 说明不了
                # 是谁 —— 同一个客户端的每个会话开头都是一样的。
                if i >= 1:
                    got = self._durable.get(dig)
                    if got is not None:
                        sid, mlen = got[0], i + 1
            if sid is None:
                sid = "ses_" + _sha("|".join(sig), 32)
                self.new_sessions += 1
                mlen = 0
            else:
                self.recovered += 1
            self._records.append((sig, sid, dig))
            while len(self._records) > self._max:
                self._records.pop(0)
            self._reindex()
            if persist:
                self._spool_save(sid, len(sig), dig, anchor)
            return sid, mlen

    def _spool_save(self, sid: str, n: int, dig: str, anchor: str = ""):
        """把"这段前缀属于这个会话"记下来。没有 spool 时只更新内存副本。

        anchor 是长度为 2 时的摘要 (H(2)): 与长度无关的身份锚点。有了它,
        "会话退回到某个更早的点" 之后即使重启也能接回同一个命名空间 —— 否则
        库里只有最长那个前缀, 短的那一版永远匹配不上。代价是每条会话多一行。
        """
        if n < 2:
            return
        marks = [(n, dig)]
        if anchor and anchor != dig:
            marks.append((2, anchor))
        for k, d in marks:
            self._durable[d] = (sid, k)
            if len(self._durable) > 8192:       # 内存副本也要有界
                self._durable.pop(next(iter(self._durable)))
            if self._spool is None:
                continue
            try:
                self._spool.save_session_prefix(sid, k, d)
            except Exception as e:
                sys.stderr.write(f"[proxy] 会话前缀落盘失败: {e}\n")

    # ---- conv 模式的历史摘要 (跨重启算 match 用) ----

    # 攒够这么多条消息才重算一次全量摘要。每轮都算的话, 500 条的长会话
    # 就是每请求 500 次 sha256 —— 单次 ~1µs, 虽不致命, 但这段 CPU 在 GIL
    # 下会直接吃掉并发, 而它的产出只在"重启后"才被用到, 不值得每轮付。
    CONV_SAVE_STEP = 16

    def _chain(self, sig: tuple, upto: int | None = None) -> str:
        """前缀链摘要 H(k): 只有前 k 条逐条相同才相等。"""
        n = len(sig) if upto is None else min(upto, len(sig))
        dig = ""
        for i in range(n):
            dig = _chain_step(dig, sig[i])
        return dig

    def _conv_match(self, sid: str, sig: tuple) -> tuple[int, bool]:
        """用库里的摘要验证"这段历史还是上一轮那段吗"。

        返回 (匹配条数, 库里基线是否已失效)。第二个值决定要不要立刻重建
        基线: 前缀真被改写了就必须马上换掉旧摘要, 否则下一次重启还会拿它
        误判; 只是攒得不够多则不必算。
        """
        st = self._conv_durable.get(sid)
        if not st:
            return 0, False
        n, dig = st
        # n > len(sig): 本轮历史比上次记录的短 (会话回退过), 那条摘要对应
        # 更长的历史, 在这里验证不了 —— 报 0 并重建基线。
        if n < 2 or n > len(sig):
            return 0, True
        return (n, False) if self._chain(sig, n) == dig else (0, True)

    def _conv_touch(self, sid: str, sig: tuple, stale: bool):
        """维护 sid -> 最新历史摘要。"""
        n = len(sig)
        if n < 2:
            return
        st = self._conv_durable.get(sid)
        if st is not None and not stale:
            sn = st[0]
            # 没变, 或者只涨了几条 (还没攒到 CONV_SAVE_STEP) —— 不重算。
            # 变短 (会话回退) 必须重算: 旧摘要对应的是更长的那版历史,
            # 留着它只会让下一次重启拿错参照物。
            if n == sn or (n > sn and n - sn < self.CONV_SAVE_STEP):
                return
        self._conv_save(sid, n, self._chain(sig, n))

    def _conv_save(self, sid: str, n: int, dig: str):
        self._conv_durable[sid] = (n, dig)
        # 内存副本也要有界。淘汰必须容忍 key 已不在: 两个请求线程可能同时
        # 看到超限、取到同一个最老的 sid, 后一个 pop 会抛 KeyError, 而它在
        # resolve() 里, 一路冒到 do_POST 的兜底就是给客户端一个 500。
        while len(self._conv_durable) > 8192:
            self._conv_durable.pop(next(iter(self._conv_durable)), None)
        if self._spool is None:
            return
        save = getattr(self._spool, "save_conv_prefix", None)
        if save is None:
            return
        try:
            save(sid, n, dig)
        except Exception as e:
            sys.stderr.write(f"[proxy] conv 会话摘要落盘失败: {e}\n")

    def _reindex(self):
        """重建首消息 -> 位置列表。记录数 <= max(默认1024), 重建成本可忽略。"""
        b: dict[str, list[int]] = {}
        for i, rec in enumerate(self._records):
            rs = rec[0]
            if rs:
                b.setdefault(rs[0], []).append(i)
        self._buckets = b

    def size(self) -> int:
        with self._lock:
            return len(self._records)

    def stats(self) -> dict:
        with self._lock:
            return {"sessions": len(self._records),
                    "new_sessions": self.new_sessions,
                    "reused": self.reused,
                    "recovered": self.recovered}


class ConvRegistry(SessionRegistry):
    """按客户端会话 id (X-Conversation-ID) 定键: 键是 header 的纯函数。

    为什么需要这一档: 上游按 sid 分缓存命名空间, 而 sid 原来是"消息指纹
    算出来的" —— 于是重启 (内存表失忆) 和内容改写 (改图 / system-reminder
    改写 / 工具结果重排) 都会换键, 同一段对话被判成全新对话, 整段全价重读。
    实测账: 一次部署重启, 三个活跃会话就 $0.0446; 12-12 的 27 次冷启动里
    77% 属于"内容改写导致键漂移", 而不是真的换了对话。

    改成 conv 之后:
      - 重启不换键 (纯函数, 不查内存表);
      - 历史中间某条被改写也不换键, 上游缓存里没被改到的那段前缀仍然命中;
      - 子代理 / team / 压缩是新对话 (新 conv + 全新内容), 仍然冷 —— 那是
        内容本身的问题, 换键救不了, 也不该救。

    前缀匹配照旧跑: 它不再决定 sid, 但 match_len 是面板与诊断的口径。
    因此 new_sessions / reused 在模式下是"记录级"计数, 不等于命名空间数。
    摘要另存一份 (conv_prefix 表), 于是重启之后 match_len 仍然算得出来 ——
    否则每次重启后的第一条请求都会写"前缀匹配 0 条", 而 0 条既可能是历史
    被改写, 也可能只是空闲太久, 两者靠同一个 0 分不开。
    """

    def resolve(self, sig: tuple, model: str = "",
                affinity: str = "") -> tuple[str, int]:
        if not affinity:
            # 没带这个头的客户端 (原生 opencode / curl / 测试): 走指纹前缀,
            # 并且**保持落盘** —— 这样它们重启后也能把同一个会话说回来。
            return super().resolve(sig, model, affinity)
        # 键由 header 决定, 重启本来就不变, 所以**身份**不需要落盘
        # (persist=False 关掉的是 session_prefix 那一次写库)。
        # 落下的是另一份东西: 上一轮的历史摘要, 见 _conv_touch。
        _base_sid, mlen = super().resolve(sig, model, affinity, persist=False)
        sid = "ses_" + _sha("conv:" + affinity, 32)
        # 重启后内存基线为空, mlen 必然是 0 —— 但 0 条是个有歧义的信号:
        # 可能是历史被原地改写, 也可能只是空闲太久、上游缓存过期。
        # 库里存着上一轮的历史摘要, 拿它一验就能分开这两种情况。
        stale = False
        if mlen == 0 and sig:
            mlen, stale = self._conv_match(sid, sig)
        self._conv_touch(sid, sig, stale)
        return sid, mlen


class FirstUserRegistry(SessionRegistry):
    def resolve(self, sig: tuple, model: str = "",
                affinity: str = "") -> tuple[str, int]:
        head = sig[:3]
        if not head:
            return "ses_" + _sha("empty:" + model, 32), 0
        with self._lock:
            self.reused += 1
        return "ses_" + _sha("first:" + "|".join(head), 32), len(head)


class OffRegistry(SessionRegistry):
    def resolve(self, sig: tuple, model: str = "",
                affinity: str = "") -> tuple[str, int]:
        with self._lock:
            self.new_sessions += 1
        return "ses_" + _sha(str(time.time_ns()) + model, 32), 0


# ================================================================ 上游连接 (含代理)


def _recv_exact(sock: socket.socket, n: int) -> bytes:
    """SOCKS5 是长度前缀协议, 必须读满 n 字节才能继续解析。"""
    buf = b""
    while len(buf) < n:
        chunk = sock.recv(n - len(buf))
        if not chunk:
            break
        buf += chunk
    return buf


def _socks5_connect(proxy: UpstreamProxy, host: str, port: int,
                    timeout: float) -> socket.socket:
    """最小 SOCKS5 CONNECT 握手, 域名交给代理解析 (remote DNS)。

    只实现 RFC 1928 里本代理真正会用到的部分: no-auth / user-pass 两种
    认证、ATYP 1/3/4 三种地址。握手失败一律关 socket 再抛错, 免得连接
    被池子回收后拿着一个半通不通的 socket 发请求。
    """
    sock = socket.create_connection((proxy.host, proxy.port), timeout=timeout)
    sock.settimeout(timeout)
    try:
        has_auth = bool(proxy.user or proxy.password)
        greeting = b"\x05\x02\x00\x02" if has_auth else b"\x05\x01\x00"
        sock.sendall(greeting)
        reply = _recv_exact(sock, 2)
        if len(reply) < 2 or reply[0] != 0x05:
            raise OSError("SOCKS5: bad greeting")
        method = reply[1]
        if method == 0xFF:
            raise OSError("SOCKS5: no acceptable auth method")
        if method == 0x02:
            user = proxy.user.encode("utf-8")[:255]
            passwd = proxy.password.encode("utf-8")[:255]
            sock.sendall(b"\x01" + bytes([len(user)]) + user
                         + bytes([len(passwd)]) + passwd)
            auth_reply = _recv_exact(sock, 2)
            if len(auth_reply) < 2 or auth_reply[1] != 0:
                raise OSError("SOCKS5: authentication failed")
        try:
            addr = b"\x01" + socket.inet_aton(host)
        except OSError:
            try:
                addr = b"\x04" + socket.inet_pton(socket.AF_INET6, host)
            except OSError:
                hb = host.encode("idna", "replace")[:255]
                addr = b"\x03" + bytes([len(hb)]) + hb
        sock.sendall(b"\x05\x01\x00" + addr + struct.pack("!H", port))
        head = _recv_exact(sock, 4)
        if len(head) < 4 or head[0] != 0x05 or head[1] != 0x00:
            raise OSError("SOCKS5: connect rejected (reply=%r)" % (head[:2],))
        atyp = head[3]
        if atyp == 0x01:
            tail = 4
        elif atyp == 0x03:
            tail = _recv_exact(sock, 1)[0]
        elif atyp == 0x04:
            tail = 16
        else:
            raise OSError("SOCKS5: unknown address type %d" % atyp)
        _recv_exact(sock, tail + 2)   # 绑得的地址 + 端口, 本代理用不到
        return sock
    except Exception:
        try:
            sock.close()
        except Exception:
            pass
        raise


def _tune_socket(sock) -> None:
    """打开 TCP 保活, 并尽量把探测间隔调到分钟级。

    保活只解决一种失败: 连接已被中间设备 (NAT / 防火墙) 静默丢掉, 本地
    却还以为它活着。系统默认的 2 小时等于没有, 弱网环境下尤其致命。

    任何一步失败都静默跳过 —— 保活是优化项, 不能因为它让连接建不起来。
    Windows 的 SO_KEEPALIVE 只是开关, 时间参数得走 ioctl(SIO_KEEPALIVE_VALS),
    参数是 (启用, 空闲毫秒, 间隔毫秒)。
    """
    if sock is None or not UPSTREAM_TCP_KEEPALIVE:
        return
    try:
        sock.setsockopt(socket.SOL_SOCKET, socket.SO_KEEPALIVE, 1)
    except OSError:
        return
    idle, interval, count = 60, 10, 3
    try:
        # Linux: TCP_KEEPIDLE / TCP_KEEPINTVL / TCP_KEEPCNT 三个都能单独设。
        # macOS: 只有 TCP_KEEPALIVE (空闲秒数) + TCP_KEEPCNT, 没有 INT
        # 之前判断必须用 hasattr, 直接引用不存在的常量会 AttributeError。
        if hasattr(socket, "TCP_KEEPIDLE"):
            sock.setsockopt(socket.IPPROTO_TCP, socket.TCP_KEEPIDLE, idle)
        elif hasattr(socket, "TCP_KEEPALIVE"):
            sock.setsockopt(socket.IPPROTO_TCP, socket.TCP_KEEPALIVE, idle)
        if hasattr(socket, "TCP_KEEPINTVL"):
            sock.setsockopt(socket.IPPROTO_TCP, socket.TCP_KEEPINTVL, interval)
        if hasattr(socket, "TCP_KEEPCNT"):
            sock.setsockopt(socket.IPPROTO_TCP, socket.TCP_KEEPCNT, count)
    except OSError:
        pass
    if os.name == "nt":
        try:
            sock.ioctl(socket.SIO_KEEPALIVE_VALS,
                       (1, idle * 1000, interval * 1000))
        except (OSError, AttributeError):
            pass


class _PlainHTTPConnection(http.client.HTTPConnection):
    """普通直连 (含 HTTP 代理隧道), 建连后打开 TCP 保活。"""

    def connect(self):
        super().connect()
        _tune_socket(self.sock)


class _PlainHTTPSConnection(http.client.HTTPSConnection):
    """TLS 直连, 握手完成后打开 TCP 保活 (作用于底层 socket)。"""

    def connect(self):
        super().connect()
        _tune_socket(self.sock)


class _SocksHTTPConnection(http.client.HTTPConnection):
    """把 connect() 换成 SOCKS5 握手, 其余 (request/getresponse) 原样。"""

    def __init__(self, host, port, proxy, timeout=None, **kwargs):
        self._socks_proxy = proxy
        self._socks_dest = (host, port)
        if timeout is None:
            timeout = UPSTREAM_TIMEOUT_CONNECT
        super().__init__(host, port, timeout=timeout, **kwargs)

    def connect(self):
        if self.sock is not None:
            return
        self.sock = _socks5_connect(
            self._socks_proxy, self._socks_dest[0], self._socks_dest[1],
            self.timeout)
        _tune_socket(self.sock)


class _SocksHTTPSConnection(http.client.HTTPSConnection):
    """SOCKS5 握手之后再包一层 TLS, SNI 仍是真正的目标主机。"""

    def __init__(self, host, port, proxy, timeout=None, context=None, **kwargs):
        self._socks_proxy = proxy
        self._socks_dest = (host, port)
        if timeout is None:
            timeout = UPSTREAM_TIMEOUT_CONNECT
        super().__init__(host, port, timeout=timeout, context=context, **kwargs)

    def connect(self):
        if self.sock is not None:
            return
        raw = _socks5_connect(
            self._socks_proxy, self._socks_dest[0], self._socks_dest[1],
            self.timeout)
        context = self._context or ssl.create_default_context()
        self.sock = context.wrap_socket(raw, server_hostname=self._socks_dest[0])
        _tune_socket(self.sock)


def _new_upstream_connection(url: str, timeout: float = None,
                             proxy: UpstreamProxy = None):
    """按目标 URL 与代理配置造一条未连接的 http.client 连接。

    这里的 timeout 是**建连超时** (DNS + TCP + 代理握手 + TLS), 不是
    整个请求的预算 —— 后者由调用方在建连后按阶段切换, 见 _send_upstream。

    HTTP 代理复用标准库的 set_tunnel(): 先 CONNECT 到目标, 之后 Host / SNI
    仍是目标主机 —— 这一点很关键, 否则上游看到的是代理地址, 虚拟主机路由
    会直接 404。SOCKS5 则用上面的两个子类。
    """
    if timeout is None:
        timeout = UPSTREAM_TIMEOUT_CONNECT
    parts = urllib.parse.urlsplit(url)
    https = parts.scheme == "https"
    host = parts.hostname or ""
    port = parts.port or (443 if https else 80)
    ctx = ssl.create_default_context() if https else None
    px = proxy if (proxy is not None and proxy.enabled) else None

    if px is None:
        if https:
            return _PlainHTTPSConnection(host, port, timeout=timeout,
                                         context=ctx)
        return _PlainHTTPConnection(host, port, timeout=timeout)
    if px.is_socks:
        if https:
            return _SocksHTTPSConnection(host, port, px, timeout=timeout,
                                         context=ctx)
        return _SocksHTTPConnection(host, port, px, timeout=timeout)
    if https:
        conn = _PlainHTTPSConnection(px.host, px.port, timeout=timeout,
                                     context=ctx)
    else:
        conn = _PlainHTTPConnection(px.host, px.port, timeout=timeout)
    conn.set_tunnel(host, port, headers=px.auth_headers() or None)
    return conn


class _UpstreamHTTPError(OSError):
    """上游回了非 2xx。

    单独一个类型是为了让调用方拿到 status: 只有 5xx 才算"这台上游不行",
    4xx (尤其是 401/402/403/429) 是 key 或请求本身的问题, 拿去喂熔断器
    会把一个还活着的上游误判成死的。
    """

    def __init__(self, status: int, detail: bytes):
        self.status = status
        self.detail = detail[:200].decode("utf-8", "replace")
        super().__init__("HTTP %d: %s" % (status, self.detail))


def _fetch_upstream_json(url: str, key: str, connect_timeout: float = None,
                         read_timeout: float = None) -> bytes:
    """走同一套代理配置发一次 GET (模型目录用)。

    不用 urllib.request.ProxyHandler: 它不认 socks5, 而且会让 GET 和 POST
    两套代码走不同的网络路径, 出问题时难排查。这里统一用上面的连接工厂。

    超时和 POST 路径一样分两段: 建连用 connect 超时, 连上之后再切到 ttft
    超时。原来只有一个 30s 值同时管两件事, 结果是 DNS 卡住要等满 30s 才
    报错, 而弱网下建连失败恰恰是最常见的。
    """
    ct = UPSTREAM_TIMEOUT_CONNECT if connect_timeout is None else connect_timeout
    rt = UPSTREAM_TIMEOUT_TTFT if read_timeout is None else read_timeout
    conn = _new_upstream_connection(url, timeout=ct, proxy=UPSTREAM_PROXY)
    parts = urllib.parse.urlsplit(url)
    path = parts.path + (("?" + parts.query) if parts.query else "")
    try:
        conn.connect()          # 这一段吃 connect 超时 (DNS + TCP + TLS)
        if conn.sock is not None:
            conn.sock.settimeout(rt)   # 往后是等上游回话, 用 ttft 超时
        conn.request("GET", path, headers={
            "Authorization": f"Bearer {key}",
            "User-Agent": UA,
            "Accept-Encoding": "identity",
            "Accept": "application/json",
        })
        resp = conn.getresponse()
        data = resp.read()
        if not (200 <= resp.status < 300):
            raise _UpstreamHTTPError(resp.status, data)
        return data
    finally:
        conn.close()


# ================================================================ 上游连接池

# 3.10 之前 socket.timeout 和 TimeoutError 是两个独立的类 (都继承 OSError),
# 3.10 起前者才变成后者的别名。所以 `except TimeoutError` 在 3.8 上抓不到
# socket 超时 —— CI 的 py3.8 job 就是这样把"流内 idle 超时"漏进通用分支,
# 结果 504 没记、超时计数为 0。所有超时判断统一走这个元组。
_TIMEOUT_ERRORS = (TimeoutError, socket.timeout)


class _UpstreamTimeout(TimeoutError):
    """上游在某一段超时。kind 区分 connect / ttft / idle / body。

    继承 TimeoutError 而不是自造基类: 现有流式分支里已经有
    `except TimeoutError`, 包一层之后不用改动那条路径就能继续生效。
    """

    def __init__(self, kind: str, msg: str = ""):
        super().__init__(msg or ("upstream %s timeout" % kind))
        self.kind = kind


def _reusable(resp) -> bool:
    """这条连接还能不能放回池。

    上游回 `Connection: close`(或 HTTP/1.0) 时 http.client 会把
    `will_close` 置真。此时把连接放回池, 下次取出必然是死连接, 只能靠
    send 失败后再重连 —— 平白多一次 RTT, 弱网下很显眼。
    """
    try:
        return not getattr(resp, "will_close", False)
    except Exception:
        return True


class UpstreamBreaker:
    """按上游主机计的熔断器 (closed / open / half_open)。

    为什么按主机而不是全局: 三个协议端点常落在同一台网关上, 它挂了就该
    整体快速失败; 但用户可能把 messages 指到另一台机器, 一台坏不该连累
    另一台 —— 每台一个连接池, 也就每台一个熔断器。

    只把"上游整体不可用"的信号算作失败: 建连/读取失败、超时、502/503/504。
    401/402/403/429 是 key 或请求本身的问题, 交给 key 池淘汰 —— 一个号被
    限流不代表整台上游挂了, 在这里记会误伤。

    冷却是必要的: 不设上限时, 上游抖一下就会把所有并发请求同时打到
    "必然失败"的路径上, 每次都等满超时, 下游体感比直接报错还差。
    """

    def __init__(self, threshold: int = 5, open_seconds: float = 15.0):
        # threshold <= 0 表示显式关闭熔断: 不能把 0 静默改成 1, 那会让
        # "一次失败就熔断" 这种最激进的配置悄悄生效。
        self.disabled = int(threshold) <= 0
        self.threshold = max(1, int(threshold))
        self.open_seconds = max(0.1, float(open_seconds))
        self._lock = threading.Lock()
        self.fails = 0
        self._state = "closed"          # closed | open | half_open
        self._open_until = 0.0
        self._probing = False
        self.opened = 0                 # 进入 open 的累计次数

    def allow(self) -> tuple[bool, float]:
        """这次能否打上游。返回 (放行, 剩余冷却秒数)。"""
        if self.disabled:
            return True, 0.0
        with self._lock:
            now = time.time()
            if self._state == "closed":
                return True, 0.0
            if self._state == "open":
                if now < self._open_until:
                    return False, self._open_until - now
                # 冷却到期 -> 半开, 只放一个探测请求出去。
                self._state = "half_open"
                self._probing = True
                return True, 0.0
            # half_open: 探测还在飞时, 其余请求继续快速失败, 免得上游
            # 刚恢复就被并发打满、又被判一次 open。
            if self._probing:
                return False, max(0.0, self._open_until - now)
            self._probing = True
            return True, 0.0

    def record_success(self):
        with self._lock:
            self.fails = 0
            self._state = "closed"
            self._open_until = 0.0
            self._probing = False

    def record_failure(self):
        if self.disabled:
            return
        with self._lock:
            self.fails += 1
            self._probing = False
            if self._state == "half_open" or self.fails >= self.threshold:
                self._state = "open"
                self._open_until = time.time() + self.open_seconds
                self.opened += 1

    def state(self) -> dict:
        with self._lock:
            left = max(0.0, self._open_until - time.time())
            return {"state": self._state, "fails": self.fails,
                    "open_left": round(left, 1), "opened": self.opened}


class UpstreamPool:
    """复用 HTTPS 连接。

    为什么必须做: 实测每次新建 TLS 握手 ~370ms, 而请求本身的 TTFB 常在此量级,
    握手开销直接把首字延迟翻倍, 也让并发吞吐被握手吞吐卡死。
    复用容量受"同时在飞的流式请求数"限制 —— 流式响应结束前连接不可归还,
    所以池容量按需增长, 不设硬上限, 空闲超时回收。
    """

    def __init__(self, url: str, idle_timeout: float = None,
                 max_idle: int = None):
        self.url = url
        p = urllib.parse.urlsplit(url)
        self.https = p.scheme == "https"
        self.host = p.hostname or ""
        self.port = p.port or (443 if self.https else 80)
        self.path = p.path + (("?" + p.query) if p.query else "")
        self.idle_timeout = (UPSTREAM_POOL_IDLE_SECONDS if idle_timeout is None
                             else idle_timeout)
        self.max_idle = (UPSTREAM_POOL_MAX_IDLE if max_idle is None
                         else max_idle)
        self._idle: list[tuple[float, http.client.HTTPConnection]] = []
        self._lock = threading.Lock()
        self.reused = 0
        self.created = 0
        self.requests = 0
        self.failures = 0
        self.retries = 0
        self.timeouts = {"connect": 0, "ttft": 0, "idle": 0, "body": 0}
        self.breaker = UpstreamBreaker(
            UPSTREAM_BREAKER_THRESHOLD, UPSTREAM_BREAKER_OPEN_SECONDS)

    def _new(self) -> http.client.HTTPConnection:
        # 代理配置在运行时 (命令行) 可能改过, 所以这里读模块级变量而不是
        # 在构造时快照 —— 池子是在解析完命令行之后才建的, 顺序刚好。
        # timeout 只覆盖建连; 建连后按阶段切换, 见 _send_upstream。
        c = _new_upstream_connection(self.url, UPSTREAM_TIMEOUT_CONNECT,
                                     UPSTREAM_PROXY)
        with self._lock:
            self.created += 1
        return c

    # -- 指标 -----------------------------------------------------
    # 全部在池锁内累加。requests 的口径是"发出的上游请求次数",
    # 与 reused/created 同尺度, 这样复用率 = reused / requests 才有意义。
    def note_request(self):
        with self._lock:
            self.requests += 1

    def note_retry(self):
        with self._lock:
            self.retries += 1

    def note_timeout(self, kind: str):
        with self._lock:
            self.timeouts[kind] = self.timeouts.get(kind, 0) + 1

    def note_failure(self):
        with self._lock:
            self.failures += 1
        # 熔断器自带锁, 这里不在池锁里调, 免得两把锁嵌套。
        self.breaker.record_failure()

    def note_success(self):
        self.breaker.record_success()

    def acquire(self) -> http.client.HTTPConnection:
        now = time.time()
        while True:
            with self._lock:
                if not self._idle:
                    break
                ts, c = self._idle.pop()
                if now - ts > self.idle_timeout:
                    try:
                        c.close()
                    except Exception:
                        pass
                    continue
                self.reused += 1
            # 归还回来的连接可能已被对端关闭, 发之前无法预检,
            # 由调用方在 send 失败时重试一次全新连接 (见 request())
            c._from_pool = True
            return c
        c = self._new()
        c._from_pool = False
        return c

    def release(self, c: http.client.HTTPConnection, ok: bool = True):
        if not ok:
            try:
                c.close()
            except Exception:
                pass
            return
        with self._lock:
            if len(self._idle) < self.max_idle:
                self._idle.append((time.time(), c))
                return
        try:
            c.close()
        except Exception:
            pass

    def stats(self) -> dict:
        with self._lock:
            req = self.requests
            return {
                "idle": len(self._idle),
                "reused": self.reused,
                "created": self.created,
                "requests": req,
                "failures": self.failures,
                "retries": self.retries,
                "timeouts": dict(self.timeouts),
                "reuse_rate": round(self.reused / req, 4) if req else 0.0,
                "failure_rate": round(self.failures / req, 4) if req else 0.0,
                "breaker": self.breaker.state(),
            }

    def close(self):
        with self._lock:
            idle, self._idle = self._idle, []
        for _ts, c in idle:
            try:
                c.close()
            except Exception:
                pass


def _upstream_host_key(url: str) -> tuple:
    """(host, port) 规范化成可比较的键。

    port 缺省时按 scheme 补默认端口。只比 hostname 是不够的: 写
    `https://h` 和 `http://h` 时 port 都是 None, 会被判成同一台机器而
    复用 chat 的池 —— 但那个池的 https 标志来自 chat 的 scheme, 拿它去
    连 http 端点要么 TLS 握手失败, 要么明文发到 443。补上默认端口就
    分开了。
    """
    p = urllib.parse.urlsplit(url)
    return ((p.hostname or "").lower(),
            p.port or (443 if p.scheme == "https" else 80))


def _upstream_route(chat_url: str, chat_pool, url: str):
    """给额外协议端点算 (pool, path)。

    同 host:port -> 复用 chat 那个池, 带一个 path 覆盖; 不同主机 ->
    单独开池。返回的 path 为 None 表示直接用池自己的 path。
    """
    b = urllib.parse.urlsplit(url)
    if _upstream_host_key(chat_url) == _upstream_host_key(url):
        return chat_pool, (b.path + (("?" + b.query) if b.query else ""))
    return UpstreamPool(url), None


def _endpoint_breaker(chat_url: str, chat_pool, url: str):
    """给不经过连接池的端点 (模型目录) 找熔断器。

    和 chat 同 host:port 就复用 chat 池里那个: 同一台机器挂了两条路径
    都该快速失败, 各记一个 breaker 只会让两边都慢半拍才打开。不同主机
    才单独发一个。
    """
    if (chat_pool is not None
            and _upstream_host_key(chat_url) == _upstream_host_key(url)):
        return chat_pool.breaker
    return UpstreamBreaker(UPSTREAM_BREAKER_THRESHOLD,
                           UPSTREAM_BREAKER_OPEN_SECONDS)


# ================================================================ SQLite 存储

SCHEMA = """
CREATE TABLE IF NOT EXISTS requests (
  id             INTEGER PRIMARY KEY AUTOINCREMENT,
  rid            TEXT    NOT NULL,
  ts             REAL    NOT NULL,
  model          TEXT    NOT NULL DEFAULT '',
  stream         INTEGER NOT NULL DEFAULT 0,
  protocol       TEXT    DEFAULT 'chat',
  status         INTEGER,
  sid            TEXT    DEFAULT '',
  match_len      INTEGER DEFAULT 0,
  ttft_ms        REAL,
  duration_ms    REAL,
  gen_ms         REAL,
  speed_tps      REAL,
  cost_usd       REAL,
  list_cost_usd  REAL,
  allowance_usd  REAL,
  billing_source TEXT    DEFAULT '',
  prompt_tokens  INTEGER DEFAULT 0,
  cached_tokens  INTEGER DEFAULT 0,
  output_tokens  INTEGER DEFAULT 0,
  reasoning_tokens INTEGER DEFAULT 0,
  image_count    INTEGER DEFAULT 0,
  audio_count    INTEGER DEFAULT 0,
  video_count    INTEGER DEFAULT 0,
  modalities     TEXT    DEFAULT 'text',
  error          TEXT    DEFAULT '',
  in_flight      INTEGER DEFAULT 1,
  key_id         TEXT    DEFAULT '',
  -- 客户端的 X-Agent-Type: main / subagent / team / compacting。
  -- 这决定了一次请求的形态 (子代理只有 2 条消息, team 首轮会灌整份
  -- transcript, compacting 要读全文), 是拆账的唯一线索。
  agent          TEXT    DEFAULT '',
  -- 该会话的第一条请求。它必然 cached=0, 用来把"首轮本来就 miss"
  -- 和"该命中却没命中"区分开 —— 混在一起看会让 miss 率虚高。
  first_turn     INTEGER DEFAULT 0,
  -- 本轮历史比同会话上一轮短 (回退/截断)。这种 cached 变小是正常的,
  -- 前缀并没有被破坏, 不该算 miss。
  truncated      INTEGER DEFAULT 0,
  -- 客户端原地压缩: 历史被一条 compact-summary 摘要替换, 但会话 id 没变,
  -- 于是同一命名空间里的前缀被改写。压缩点之前的部分仍然命中。
  compressed     INTEGER DEFAULT 0,
  -- 与服务端上一轮之间的空闲分钟数。只在"内存里没有可比基线"时回查
  -- 库内上一条才有值, 平时为 0。上游 prompt cache 有 TTL, 空闲太久
  -- 过期属于物理规律, 不该和"前缀被破坏"混在一张账上。
  idle_min       REAL    DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_req_ts    ON requests(ts DESC);
CREATE INDEX IF NOT EXISTS idx_req_model ON requests(model);
CREATE INDEX IF NOT EXISTS idx_req_stat  ON requests(status);
-- 会话前缀摘要: 重启后靠它把"同一个会话"认回来。
-- 存的不是消息本身, 而是一条前缀链的滚动摘要 —— 只有前缀逐条一致才相等,
-- 所以既能精确识别, 又只占 ~60 字节/条 (整个表几 MB 上限)。
CREATE TABLE IF NOT EXISTS session_prefix (
  digest   TEXT PRIMARY KEY,
  sid      TEXT NOT NULL,
  n        INTEGER NOT NULL,
  seen_ts  REAL NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_sp_seen ON session_prefix(seen_ts DESC);
-- conv 模式的会话摘要: 键由 X-Conversation-ID 决定, 重启不会变, 所以这里
-- 存的不是身份而是**上一轮历史的滚动摘要** —— 只为重启后还能算出"前缀
-- 匹配了多少条"。
-- 没有它的话, 进程一重启 CacheDiag 的内存基线就空了, 面板上每条都会写成
-- "前缀匹配 0 条", 而 0 条既可能是"空闲太久上游缓存过期", 也可能是"历史
-- 真的被改写", 两者靠同一个 0 分不开。
-- 与 session_prefix 分开建表, 不用 digest 当主键: 那张表靠"摘要 -> sid"
-- 反查身份, 这里靠 sid 正查; 混在一张表里会让 content 派生 sid 与 conv sid
-- 争同一个主键, 相同内容直接撞车。
CREATE TABLE IF NOT EXISTS conv_prefix (
  sid      TEXT PRIMARY KEY,
  n        INTEGER NOT NULL,
  digest   TEXT NOT NULL,
  seen_ts  REAL NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_cp_seen ON conv_prefix(seen_ts DESC);
-- 注意: idx_req_key 不在这里建。老库的 requests 表还没有 key_id 列,
-- SCHEMA 是先于 _migrate() 执行的, 在这里建索引会直接报 no such column,
-- 整个启动就挂了。放到 _migrate() 补完列之后。

CREATE TABLE IF NOT EXISTS keys (
  kid         TEXT PRIMARY KEY,
  label       TEXT DEFAULT '',
  state       TEXT DEFAULT 'active',
  until       REAL DEFAULT 0,
  fails       INTEGER DEFAULT 0,
  last_error  TEXT DEFAULT '',
  last_status INTEGER DEFAULT 0,
  updated_at  REAL
);

CREATE TABLE IF NOT EXISTS models (
  id            TEXT PRIMARY KEY,
  name          TEXT,
  context       INTEGER,
  max_output    INTEGER,
  efforts       TEXT,
  input_mods    TEXT,
  supports_tools INTEGER,
  supports_image INTEGER,
  family        TEXT,
  go_limit      INTEGER,
  fetched_at    REAL
);
"""


class Store:
    """SQLite 指标库。

    并发设计:
      - 写: 单连接 + 锁 (SQLite 本身只允许一个写者), 但**不再每次 commit**。
        commit 是 fsync, 每请求两次 commit 会把写入路径锁死在 ~3.5k op/s
        (实测), 远低于收益。改为 dirty 标记 + 可被任意读/写路径顺带 flush,
        外加后台每秒兜底 flush, 崩溃最多丢 1 秒指标 (不影响代理功能)。
      - 读: 每线程独立只读连接。WAL 下读不阻塞写、写不阻塞读,
        面板每秒 3 次轮询不会再和请求热路径抢同一把锁。
        实测面板轮询会把写入吞吐从 3033 打到 561 op/s, 这是必须解决的。
    """

    FLUSH_INTERVAL = 1.0        # 后台兜底刷盘间隔 (秒)
    MAX_DIRTY_AGE = 0.5         # 脏数据超过这个年龄, 读路径也会先刷一次

    def __init__(self, path: str = DEFAULT_DB):
        self.path = path
        self._lock = threading.Lock()
        self._conn = sqlite3.connect(path, check_same_thread=False, timeout=30)
        self._conn.row_factory = sqlite3.Row
        self._dirty = False
        self._dirty_since = 0.0
        self._sp_writes = 0
        self._cp_writes = 0
        self._local = threading.local()
        with self._lock:
            self._conn.execute("PRAGMA journal_mode=WAL")
            self._conn.execute("PRAGMA synchronous=NORMAL")
            self._conn.executescript(SCHEMA)
            self._migrate()
            self._conn.commit()
            # 见过的会话 id, 用来判定"这轮是不是该会话的首条请求"。
            # 放内存而不是每个请求查一次库: 会话总数很小 (实测每天几十个),
            # 而请求是每秒级别的。启动时一次性载入, 所以重启后判定的仍是
            # **真实**首轮, 不会因为内存清空把老会话误判。
            self._sids = self._load_seen_sids()
        self._stop = threading.Event()
        self._flusher = threading.Thread(target=self._flush_loop, daemon=True,
                                         name="store-flusher")
        self._flusher.start()

    def _flush_loop(self):
        while not self._stop.wait(self.FLUSH_INTERVAL):
            try:
                self.flush(force=True)
            except Exception as e:
                sys.stderr.write(f"[proxy] flush 失败: {e}\n")

    def flush(self, force: bool = False):
        """把未提交的写落盘。force=True 无视年龄阈值 (后台线程/关闭时用)。"""
        with self._lock:
            if not self._dirty:
                return
            if not force and (time.time() - self._dirty_since) < self.MAX_DIRTY_AGE:
                return
            self._conn.commit()
            self._dirty = False

    def _mark_dirty(self):
        """必须在持有 self._lock 时调用。"""
        if not self._dirty:
            self._dirty = True
            self._dirty_since = time.time()

    # ---- 会话前缀摘要: 重启后把"同一个会话"认回来 ----

    def load_session_prefix(self) -> list:
        """把最近的前缀摘要捞回内存, 供 SessionRegistry 恢复会话身份。

        单条只有 ~60 字节 (摘要 + sid + 长度), 4096 条不过几百 KB。换成
        "把消息本身存下来"会是几十 MB 且要序列化, 所以这里只存滚动摘要。
        """
        with self._lock:
            try:
                return [(r["sid"], r["n"], r["digest"]) for r in self._conn.execute(
                    "SELECT sid, n, digest FROM session_prefix "
                    "ORDER BY seen_ts DESC LIMIT 4096")]
            except sqlite3.Error as e:
                sys.stderr.write(f"[proxy] 会话前缀读取失败, 按空表继续: {e}\n")
                return []

    def save_session_prefix(self, sid: str, n: int, digest: str):
        """记下"某段前缀属于哪个会话"。调用频率很低: 只在会话第一次成形
        (或重启后第一次认回) 时写一次, 不是每轮都写。"""
        with self._lock:
            try:
                self._conn.execute(
                    "INSERT OR REPLACE INTO session_prefix(digest, sid, n, seen_ts) "
                    "VALUES(?,?,?,?)", (digest, sid, n, time.time()))
                self._mark_dirty()
            except sqlite3.Error as e:
                sys.stderr.write(f"[proxy] 会话前缀写入失败: {e}\n")
                return
            self._sp_writes += 1
            if self._sp_writes % 256 == 0:
                try:
                    self._conn.execute(
                        "DELETE FROM session_prefix WHERE digest NOT IN "
                        "(SELECT digest FROM session_prefix "
                        " ORDER BY seen_ts DESC LIMIT 4096)")
                except sqlite3.Error:
                    pass

    # ---- conv 会话摘要: 重启后还能算出"前缀匹配了多少条" ----

    def load_conv_prefix(self) -> list:
        """捞回 conv 模式各会话的上一轮历史摘要。

        conv 的 sid 是 header 的纯函数, 重启后身份不会变, 所以这份数据
        不参与定键 —— 它只回答一个诊断问题: 这段历史还是原来那段吗?
        """
        with self._lock:
            try:
                return [(r["sid"], r["n"], r["digest"]) for r in self._conn.execute(
                    "SELECT sid, n, digest FROM conv_prefix "
                    "ORDER BY seen_ts DESC LIMIT 4096")]
            except sqlite3.Error as e:
                sys.stderr.write(f"[proxy] conv 会话摘要读取失败, 按空表继续: {e}\n")
                return []

    def save_conv_prefix(self, sid: str, n: int, digest: str):
        """写回某个 conv 会话的最新历史摘要。

        调用频率受 SessionRegistry.CONV_SAVE_STEP 约束: 每涨 16 条消息才写
        一次, 不是每轮都写。一轮 500 条的长会话总共十几次写。
        """
        with self._lock:
            try:
                self._conn.execute(
                    "INSERT OR REPLACE INTO conv_prefix(sid, n, digest, seen_ts) "
                    "VALUES(?,?,?,?)", (sid, n, digest, time.time()))
                self._mark_dirty()
            except sqlite3.Error as e:
                sys.stderr.write(f"[proxy] conv 会话摘要写入失败: {e}\n")
                return
            self._cp_writes += 1
            if self._cp_writes % 256 == 0:
                try:
                    self._conn.execute(
                        "DELETE FROM conv_prefix WHERE sid NOT IN "
                        "(SELECT sid FROM conv_prefix "
                        " ORDER BY seen_ts DESC LIMIT 4096)")
                except sqlite3.Error:
                    pass

    def prev_of_sid(self, sid: str) -> dict | None:
        """该会话在库里最近一条请求的摘要 (给空闲过期诊断用)。

        只查已提交的数据: 本次请求的行还没 INSERT (诊断发生在 begin 之前),
        所以拿到的必然是上一轮。

        prompt_tokens > 0 是必须的: 用户中途取消 (499) 或连接断掉的那一轮
        会留下 prompt=0/cached=0 的行。它没有任何缓存信息, 拿它当"上一轮"
        有两个坏处 —— 空闲时长会从取消那一刻算起 (比真实间隔短), 而
        prev_c=0 又让"上轮命中多少"归零, 于是真正的中断后过期反而判不出来。
        """
        if not sid:
            return None
        try:
            r = self._reader().execute(
                "SELECT ts, prompt_tokens, cached_tokens, agent FROM requests "
                "WHERE sid=? AND prompt_tokens > 0 ORDER BY ts DESC LIMIT 1",
                (sid,)).fetchone()
        except sqlite3.Error:
            return None
        if r is None:
            return None
        return {"ts": r["ts"], "prompt": r["prompt_tokens"] or 0,
                "cached": r["cached_tokens"] or 0, "agent": r["agent"] or ""}

    def _reader(self) -> sqlite3.Connection:
        """每线程一个只读连接, 避免与写锁争用。"""
        c = getattr(self._local, "conn", None)
        if c is None:
            c = sqlite3.connect(f"file:{self.path}?mode=ro", uri=True,
                                check_same_thread=False, timeout=10)
            c.row_factory = sqlite3.Row
            try:
                c.execute("PRAGMA query_only=1")
            except Exception:
                pass
            self._local.conn = c
        return c

    def close_reader(self):
        c = getattr(self._local, "conn", None)
        if c is not None:
            try:
                c.close()
            except Exception:
                pass
            self._local.conn = None

    def _migrate(self):
        """老库补列。SQLite 不支持 ADD COLUMN IF NOT EXISTS, 手工判断。"""
        have = {r["name"] for r in self._conn.execute("PRAGMA table_info(requests)")}
        for col, ddl in (("gen_ms", "REAL"), ("speed_tps", "REAL"),
                         ("cost_usd", "REAL"), ("list_cost_usd", "REAL"),
                         ("allowance_usd", "REAL"),
                         ("billing_source", "TEXT DEFAULT ''"),
                         # 调用方身份: 启用访问鉴权后按访问口令的哈希归类,
                         # 便于给不同的人/项目分别发口令、分开看账
                         ("caller", "TEXT DEFAULT 'default'"),
                         # 实际服务这次请求的上游 key (池里的 kid)。
                         # 面板按它过滤/统计。老库里可能是 caller 短码
                         # (旧版允许客户端自带上游 key 时留下的)。
                         ("key_id", "TEXT DEFAULT ''"),
                         # 下游用的是哪套协议: chat / responses。
                         # 同一模型可能两种协议都能进, 但只有 responses
                         # 路径能把工具结果原样交给上游, 排障时要能区分。
                         ("protocol", "TEXT DEFAULT 'chat'"),
                         # 下面三列是面板上的分类标签, 见 SCHEMA 里的注释。
                         ("agent", "TEXT DEFAULT ''"),
                         ("first_turn", "INTEGER DEFAULT 0"),
                         ("truncated", "INTEGER DEFAULT 0"),
                         ("compressed", "INTEGER DEFAULT 0"),
                         ("idle_min", "REAL DEFAULT 0")):
            if col not in have:
                self._conn.execute(f"ALTER TABLE requests ADD COLUMN {col} {ddl}")
        self._conn.execute(
            "CREATE INDEX IF NOT EXISTS idx_req_key ON requests(key_id)")
        self._conn.execute(
            "CREATE INDEX IF NOT EXISTS idx_req_sid ON requests(sid)")

    # -- 写入 -----------------------------------------------------
    # "首轮"判定的取数窗口。只认最近这么多天出现过的会话: 标签只对活跃会话
    # 有意义, 而 requests 表是只增不减的 (实测 ~4200 行/天), 全量 DISTINCT
    # 会让启动耗时和内存随时间线性上涨。30 天前的对话重启后再回来, 会被标成
    # 首轮 —— 那种情况本身也几乎不会发生, 且代价只是多一个标记。
    SID_WINDOW_DAYS = 30

    def _load_seen_sids(self) -> set:
        """载入窗口内见过的会话 id。

        失败就当"一个都没见过": 标签是纯展示功能, 指标库出问题绝不该让整个
        代理起不来 (面板少个标记是可以接受的, 服务不可用不是)。
        """
        since = time.time() - self.SID_WINDOW_DAYS * 86400
        try:
            return {r[0] for r in self._conn.execute(
                "SELECT DISTINCT sid FROM requests WHERE sid<>'' AND ts>=?",
                (since,))}
        except sqlite3.Error as e:
            sys.stderr.write(f"[proxy] 载入会话 id 失败, 首轮标签将偏保守: {e}\n")
            return set()

    def touch_sid(self, sid: str) -> bool:
        """登记会话 id; 返回 True 表示第一次见到 (= 该会话的首条请求)。

        begin() 内部已经做到了同一件事 (同一个临界区, 见下), 所以请求路径
        不再单独调用它 —— 那是白白多一次加锁。保留这个入口是给测试和
        离线脚本用的。
        """
        if not sid:
            return False
        with self._lock:
            if sid in self._sids:
                return False
            self._sids.add(sid)
            return True

    def begin(self, **kw) -> int:
        cols = ["rid", "ts", "model", "stream", "protocol", "sid", "match_len",
                "image_count", "audio_count", "video_count", "modalities",
                "caller", "key_id", "agent", "first_turn", "truncated",
                "compressed", "idle_min"]
        vals = [kw.get("rid", uuid.uuid4().hex[:10]), kw.get("ts", time.time()),
                kw.get("model", ""), 1 if kw.get("stream") else 0,
                kw.get("protocol", PROTO_CHAT),
                kw.get("sid", ""), kw.get("match_len", 0),
                kw.get("image_count", 0), kw.get("audio_count", 0),
                kw.get("video_count", 0), kw.get("modalities", "text"),
                kw.get("caller", "default"), kw.get("key_id", ""),
                kw.get("agent", ""), 1 if kw.get("first_turn") else 0,
                1 if kw.get("truncated") else 0,
                1 if kw.get("compressed") else 0,
                kw.get("idle_min") or 0]
        sql = f"INSERT INTO requests ({','.join(cols)}) VALUES ({','.join('?'*len(cols))})"
        with self._lock:
            # "首轮"在这里判定, 和写入放在同一个临界区: 少一次加锁, 也免掉
            # "调用方必须在 begin 之前调 touch_sid"这种一改就容易忘的约定
            # (忘了就永远是首轮, 而首轮标签的意义正是"cached=0 属正常")。
            idx = cols.index("first_turn")
            sid0 = kw.get("sid", "")
            if not kw.get("first_turn") and sid0 and sid0 not in self._sids:
                vals[idx] = 1
            if sid0:
                self._sids.add(sid0)
            cur = self._conn.execute(sql, vals)
            self._mark_dirty()
            return cur.lastrowid

    def finish(self, rowid: int, **kw):
        allowed = ("status", "ttft_ms", "duration_ms", "gen_ms", "speed_tps",
                   "prompt_tokens", "cached_tokens", "output_tokens",
                   "reasoning_tokens", "cost_usd", "list_cost_usd",
                   "allowance_usd", "billing_source", "error", "stream",
                   "key_id")
        sets, vals = ["in_flight=0"], []
        for k, v in kw.items():
            if k in allowed:
                if k == "stream":
                    v = 1 if v else 0
                sets.append(f"{k}=?")
                vals.append(v)

        # 速度统一在存储层兜底计算, 两条路径都覆盖:
        #   流式   gen_ms = 首字后到结束的纯生成耗时
        #   非流式 gen_ms 未提供 -> 用 duration 近似 (TTFT 与总时长大致同位)
        #
        # 生成耗时过短时不记速度, 记 NULL。
        # 原因是实测踩到过: 上游把整个响应塞进一个 TCP 包发完, 首字与结尾
        # 同一瞬间被观测到, gen 只有 0.4ms, 141 tokens 于是算出 141000 t/s。
        # 这个数字会污染面板的算术平均 (实测把它从 122 拉到 484, 虚高 4 倍),
        # 而且它看起来"像个正常数值", 比明显异常更难发现。
        # 6ms 以下已小于一个缓存块/一个 token 的合理解码时间, 属测量盲区,
        # 宁可不报, 也不要报一个假数。
        MIN_GEN_MS_FOR_TPS = 6.0
        if "speed_tps" not in kw:
            out = kw.get("output_tokens") or 0
            if out:
                gen = kw.get("gen_ms")
                if gen is None:
                    gen = kw.get("duration_ms")
                if gen and gen >= MIN_GEN_MS_FOR_TPS:
                    sets.append("speed_tps=?")
                    vals.append(out / (gen / 1000.0))

        vals.append(rowid)
        with self._lock:
            self._conn.execute(f"UPDATE requests SET {','.join(sets)} WHERE id=?", vals)
            self._mark_dirty()

    def set_key(self, rowid: int, key_id: str):
        """只改这一行的归属 key, 不动 in_flight / status。

        换 key 重试时用。不能复用 finish(): 它会把 in_flight 置 0, 于是
        面板在请求还在跑的时候就已经把它当成"已结束", summary 的进行中
        计数也会少一个。
        """
        with self._lock:
            self._conn.execute(
                "UPDATE requests SET key_id=? WHERE id=?", (key_id, rowid))
            self._mark_dirty()

    def mark_stale(self):
        """进程异常退出会留下 in_flight=1 的僵尸行, 启动时收尾。"""
        with self._lock:
            self._conn.execute(
                "UPDATE requests SET in_flight=0, error=CASE WHEN error='' "
                "THEN 'interrupted' ELSE error END WHERE in_flight=1")
            self._conn.commit()
            self._dirty = False

    # -- 模型目录 -------------------------------------------------
    def upsert_models(self, items: list):
        now = time.time()
        rows = []
        for m in items:
            caps = m.get("capabilities") or {}
            lim = m.get("limit") or {}
            mods = (m.get("modalities") or {}).get("input") or ["text"]
            mods = [("image" if x.startswith("image") else
                     "audio" if x.startswith("audio") else
                     "video" if x.startswith("video") else "text") for x in mods]
            mods = sorted(set(mods))
            rows.append((
                m.get("id", ""), m.get("name") or m.get("id", ""),
                lim.get("context"), lim.get("output"),
                json.dumps((caps.get("reasoning") or {}).get("effort") or []),
                "+".join(mods),
                1 if (caps.get("tools") or {}).get("supported") else 0,
                1 if "image" in mods else 0,
                m.get("family") or "",
                ((m.get("go") or {}).get("monthly_usage") or {}).get("go"),
                now,
            ))
        if not rows:
            return 0
        with self._lock:
            self._conn.executemany(
                "INSERT INTO models (id,name,context,max_output,efforts,input_mods,"
                "supports_tools,supports_image,family,go_limit,fetched_at) "
                "VALUES (?,?,?,?,?,?,?,?,?,?,?) "
                "ON CONFLICT(id) DO UPDATE SET "
                "name=excluded.name, context=excluded.context, max_output=excluded.max_output,"
                "efforts=excluded.efforts, input_mods=excluded.input_mods,"
                "supports_tools=excluded.supports_tools, supports_image=excluded.supports_image,"
                "family=excluded.family, go_limit=excluded.go_limit, fetched_at=excluded.fetched_at",
                rows)
            # 必须立即提交: 面板的 /api/models 走的是独立的只读连接
            # (mode=ro), 读不到未提交的事务。只 _mark_dirty 会让启动后
            # 的模型下拉在一段时间内是空的, 直到下一个请求顺带 commit。
            # 目录同步是低频操作 (启动一次 + 手动刷新), 这点提交成本可忽略。
            self._conn.commit()
            self._dirty = False
        return len(rows)

    def models(self) -> list:
        rs = self._reader().execute(
            "SELECT * FROM models ORDER BY family, id").fetchall()
        out = []
        for r in rs:
            d = dict(r)
            try:
                d["efforts"] = json.loads(d.get("efforts") or "[]")
            except Exception:
                d["efforts"] = []
            d["input_mods"] = (d.get("input_mods") or "text").split("+")
            out.append(d)
        return out

    # -- 查询 -----------------------------------------------------
    def period_stats(self, start_ts: float, end_ts: float | None = None,
                     model: str = "") -> dict:
        """任意时间区间的聚合。start/end 是绝对时间戳。

        口径:
          total_tokens = prompt + output (与上游 total_tokens 一致)
          cached_tokens 是 prompt 的子集, 不重复计入 total
          预估费用优先用 allowance (Go 实际额度消耗), 缺失时退化到 list_cost
        """
        sql = ("SELECT COUNT(*) total,"
               " SUM(CASE WHEN status BETWEEN 200 AND 299 THEN 1 ELSE 0 END) ok,"
               " SUM(CASE WHEN status BETWEEN 200 AND 299 THEN prompt_tokens ELSE 0 END) prompt,"
               " SUM(CASE WHEN status BETWEEN 200 AND 299 THEN cached_tokens ELSE 0 END) cached,"
               " SUM(CASE WHEN status BETWEEN 200 AND 299 THEN output_tokens ELSE 0 END) output,"
               " SUM(CASE WHEN status BETWEEN 200 AND 299 THEN reasoning_tokens ELSE 0 END) reasoning,"
               " SUM(CASE WHEN status BETWEEN 200 AND 299 THEN allowance_usd ELSE 0 END) allowance,"
               " SUM(CASE WHEN status BETWEEN 200 AND 299 THEN list_cost_usd ELSE 0 END) list_cost,"
               " SUM(CASE WHEN status BETWEEN 200 AND 299 THEN cost_usd ELSE 0 END) cost,"
               " COUNT(CASE WHEN status BETWEEN 200 AND 299 AND allowance_usd IS NOT NULL"
               "            THEN 1 END) allow_rows,"
               " COUNT(CASE WHEN status BETWEEN 200 AND 299 AND list_cost_usd IS NOT NULL"
               "            THEN 1 END) list_rows"
               " FROM requests WHERE ts >= ?")
        params: list = [start_ts]
        if end_ts is not None:
            sql += " AND ts < ?"
            params.append(end_ts)
        if model:
            sql += " AND model = ?"
            params.append(model)
        self.flush()            # 脏数据可能还没落盘, 读之前先刷
        r = self._reader().execute(sql, params).fetchone()

        prompt = r["prompt"] or 0
        cached = r["cached"] or 0
        output = r["output"] or 0
        allow_rows = r["allow_rows"] or 0
        list_rows = r["list_rows"] or 0
        allowance = r["allowance"] or 0.0
        list_cost = r["list_cost"] or 0.0

        # Go 订阅下 cost 恒为 0, 用它做预估会永远显示 0, 所以分优先级
        if allow_rows:
            estimate, basis = allowance, "allowance"
        elif list_rows:
            estimate, basis = list_cost, "list_cost"
        else:
            estimate, basis = 0.0, "none"

        return {
            "requests": r["total"] or 0,
            "ok": r["ok"] or 0,
            "total_tokens": prompt + output,
            "prompt_tokens": prompt,
            "cached_tokens": cached,
            "output_tokens": output,
            "reasoning_tokens": r["reasoning"] or 0,
            "cache_rate": (cached / prompt) if prompt else 0.0,
            "cost_usd": r["cost"] or 0.0,
            "list_cost_usd": list_cost,
            "allowance_usd": allowance,
            "est_cost_usd": estimate,
            "est_basis": basis,
            "cost_coverage": (max(allow_rows, list_rows) / (r["ok"] or 1)),
        }

    @staticmethod
    def day_bounds(offset_days: int = 0) -> tuple[float, float]:
        """本地自然日 [00:00, 次日00:00)。offset_days=-1 即昨天。"""
        lt = time.localtime()
        y, m, d = lt.tm_year, lt.tm_mon, lt.tm_mday
        start = time.mktime((y, m, d + offset_days, 0, 0, 0, 0, 0, -1))
        end = time.mktime((y, m, d + offset_days + 1, 0, 0, 0, 0, 0, -1))
        return start, end

    @staticmethod
    def month_bounds(offset_months: int = 0) -> tuple[float, float]:
        """本地自然月 [1日00:00, 次月1日00:00)。"""
        lt = time.localtime()
        y, m = lt.tm_year, lt.tm_mon + offset_months
        while m <= 0:
            m += 12
            y -= 1
        while m > 12:
            m -= 12
            y += 1
        start = time.mktime((y, m, 1, 0, 0, 0, 0, 0, -1))
        ny, nm = (y + 1, 1) if m == 12 else (y, m + 1)
        end = time.mktime((ny, nm, 1, 0, 0, 0, 0, 0, -1))
        return start, end

    def periods(self, model: str = "") -> dict:
        """今日 / 昨日 / 本月 / 上月 四组累计, 供面板顶部展示。"""
        d0, d1 = self.day_bounds(0)
        y0, y1 = self.day_bounds(-1)
        m0, m1 = self.month_bounds(0)
        lm0, lm1 = self.month_bounds(-1)
        return {
            "today": {"label": time.strftime("%m-%d", time.localtime(d0)),
                      **self.period_stats(d0, d1, model)},
            "yesterday": {"label": time.strftime("%m-%d", time.localtime(y0)),
                          **self.period_stats(y0, y1, model)},
            "month": {"label": time.strftime("%Y-%m", time.localtime(m0)),
                      **self.period_stats(m0, m1, model)},
            "last_month": {"label": time.strftime("%Y-%m", time.localtime(lm0)),
                           **self.period_stats(lm0, lm1, model)},
            "month_elapsed_days": time.localtime().tm_mday,
        }

    def summary(self, hours: float = 24, model: str = "") -> dict:
        since = time.time() - hours * 3600
        where, params = "WHERE ts >= ?", [since]
        if model:
            where += " AND model = ?"
            params.append(model)
        self.flush()            # 面板要看到最新数据
        rd = self._reader()
        r = rd.execute(f"""
                SELECT COUNT(*) total,
                       SUM(CASE WHEN status BETWEEN 200 AND 299 THEN 1 ELSE 0 END) ok,
                       SUM(CASE WHEN in_flight=1 THEN 1 ELSE 0 END) active,
                       SUM(CASE WHEN status BETWEEN 200 AND 299 THEN prompt_tokens ELSE 0 END) prompt,
                       SUM(CASE WHEN status BETWEEN 200 AND 299 THEN cached_tokens ELSE 0 END) cached,
                       SUM(CASE WHEN status BETWEEN 200 AND 299 THEN output_tokens ELSE 0 END) output,
                       SUM(CASE WHEN status BETWEEN 200 AND 299 THEN reasoning_tokens ELSE 0 END) reasoning,
                       SUM(CASE WHEN status BETWEEN 200 AND 299 THEN image_count ELSE 0 END) images,
                       AVG(CASE WHEN status BETWEEN 200 AND 299 AND ttft_ms IS NOT NULL THEN ttft_ms END) ttft,
                       AVG(CASE WHEN status BETWEEN 200 AND 299 AND duration_ms IS NOT NULL THEN duration_ms END) dur,
                       -- 端到端吞吐: 输出 token / 总耗时, 含着首字的等待,
                       -- 与"我等了多久"同量纲。面板上与解码并列成列, 不再当主数字。
                       -- 分子分母必须取同一组行; 旧写法分子是全量 output,
                       -- 分母只统计 gen_ms>0 的行, 有 token 却没计入时间的请求
                       -- 就把平均值抬高, 且抬多少随数据分布漂移。
                       SUM(CASE WHEN status BETWEEN 200 AND 299 AND output_tokens > 0
                                 AND duration_ms >= 6
                                THEN output_tokens ELSE 0 END)
                         / NULLIF(SUM(CASE WHEN status BETWEEN 200 AND 299 AND output_tokens > 0
                                            AND duration_ms >= 6
                                           THEN duration_ms ELSE 0 END) / 1000.0, 0) tps_e2e,
                       -- 解码吞吐: 输出 token / (总耗时 - 首字), 反映模型吐字能力,
                       -- 去掉首字后必然高于端到端。行集沿用写入侧的门槛:
                       -- speed_tps IS NULL 的行生成期太短、测不准, 旧库里的异常值
                       -- 再由 5000 挡掉。分子分母同样取同一组行。
                       SUM(CASE WHEN status BETWEEN 200 AND 299 AND gen_ms >= 6
                                 AND speed_tps IS NOT NULL AND speed_tps < 5000
                                THEN output_tokens ELSE 0 END)
                         / NULLIF(SUM(CASE WHEN status BETWEEN 200 AND 299 AND gen_ms >= 6
                                            AND speed_tps IS NOT NULL AND speed_tps < 5000
                                           THEN gen_ms ELSE 0 END) / 1000.0, 0) tps_dec,
                       AVG(CASE WHEN status BETWEEN 200 AND 299 AND speed_tps IS NOT NULL
                                AND speed_tps < 5000 THEN speed_tps END) tps_avg,
                       SUM(CASE WHEN status BETWEEN 200 AND 299 AND stream=1 THEN 1 ELSE 0 END) streams,
                       SUM(CASE WHEN status BETWEEN 200 AND 299 THEN cost_usd ELSE 0 END) cost,
                       SUM(CASE WHEN status BETWEEN 200 AND 299 THEN list_cost_usd ELSE 0 END) list_cost,
                       SUM(CASE WHEN status BETWEEN 200 AND 299 THEN allowance_usd ELSE 0 END) allowance,
                       COUNT(CASE WHEN status BETWEEN 200 AND 299 AND list_cost_usd IS NOT NULL THEN 1 END) cost_rows,
                       MIN(ts) first_ts
                FROM requests {where}""", params).fetchone()
        total_all = rd.execute(
            "SELECT COUNT(*) c FROM requests").fetchone()["c"]
        db_size = 0
        try:
            db_size = os.path.getsize(self.path)
        except OSError:
            pass
        prompt = r["prompt"] or 0
        cached = r["cached"] or 0
        return {
            "window_hours": hours,
            "total": r["total"] or 0,
            "ok": r["ok"] or 0,
            "failed": (r["total"] or 0) - (r["ok"] or 0),
            "active": r["active"] or 0,
            "prompt_tokens": prompt,
            "cached_tokens": cached,
            "output_tokens": r["output"] or 0,
            "reasoning_tokens": r["reasoning"] or 0,
            "image_count": r["images"] or 0,
            "cache_rate": (cached / prompt) if prompt else 0.0,
            "avg_ttft_ms": r["ttft"],
            "avg_duration_ms": r["dur"],
            # 两个口径, 别混用:
            #   speed_e2e_tps = 输出 / 总耗时, 含首字等待 —— 体感
            #   speed_tps     = 输出 / 纯生成耗时 —— 模型解码能力, 数值必然更高
            # 面板把两者并列成列: 卡片给解码(主)+端到端(副), 两张表各一列。
            "speed_e2e_tps": r["tps_e2e"],
            "speed_tps": r["tps_dec"] if r["tps_dec"] is not None else r["tps_avg"],
            "speed_tps_avg": r["tps_avg"],
            # 费用: cost=实扣 (Go 额度内恒 0), list_cost=牌价,
            #       allowance=Go 额度消耗, 这才是"额度用了多少"的真实指标
            "cost_usd": r["cost"] or 0.0,
            "list_cost_usd": r["list_cost"] or 0.0,
            "allowance_usd": r["allowance"] or 0.0,
            "cost_rows": r["cost_rows"] or 0,
            "streams": r["streams"] or 0,
            "rows_all_time": total_all,
            "db_bytes": db_size,
            "db_path": self.path,
            "periods": self.periods(model),
        }

    def breakdown(self, hours: float = 24) -> list:
        since = time.time() - hours * 3600
        self.flush()
        rs = self._reader().execute("""
                SELECT model,
                       COUNT(*) total,
                       SUM(CASE WHEN status BETWEEN 200 AND 299 THEN 1 ELSE 0 END) ok,
                       SUM(prompt_tokens) prompt,
                       SUM(cached_tokens) cached,
                       SUM(output_tokens) output,
                       SUM(image_count) images,
                       AVG(ttft_ms) ttft,
                       AVG(duration_ms) dur,
                       SUM(CASE WHEN output_tokens > 0 AND duration_ms >= 6
                                THEN output_tokens ELSE 0 END) / NULLIF(
                         SUM(CASE WHEN output_tokens > 0 AND duration_ms >= 6
                                  THEN duration_ms ELSE 0 END) / 1000.0, 0) tps_e2e,
                       SUM(CASE WHEN gen_ms >= 6 AND speed_tps IS NOT NULL
                                 AND speed_tps < 5000
                                THEN output_tokens ELSE 0 END) / NULLIF(
                         SUM(CASE WHEN gen_ms >= 6 AND speed_tps IS NOT NULL
                                   AND speed_tps < 5000
                                  THEN gen_ms ELSE 0 END) / 1000.0, 0) tps_dec,
                       AVG(CASE WHEN speed_tps < 5000 THEN speed_tps END) tps_avg,
                       SUM(cost_usd) cost,
                       SUM(list_cost_usd) list_cost,
                       SUM(allowance_usd) allowance
                FROM requests WHERE ts >= ?
                GROUP BY model ORDER BY total DESC""", [since]).fetchall()
        out = []
        for r in rs:
            p, c = r["prompt"] or 0, r["cached"] or 0
            out.append({
                "model": r["model"] or "(空)",
                "total": r["total"] or 0,
                "ok": r["ok"] or 0,
                "prompt_tokens": p,
                "cached_tokens": c,
                "output_tokens": r["output"] or 0,
                "image_count": r["images"] or 0,
                "cache_rate": (c / p) if p else 0.0,
                "avg_ttft_ms": r["ttft"],
                "avg_duration_ms": r["dur"],
                "speed_e2e_tps": r["tps_e2e"],
                "speed_tps": r["tps_dec"] if r["tps_dec"] is not None else r["tps_avg"],
                "cost_usd": r["cost"] or 0.0,
                "list_cost_usd": r["list_cost"] or 0.0,
                "allowance_usd": r["allowance"] or 0.0,
            })
        return out

    def callers(self, hours: float = 24) -> list:
        """按调用方聚合。

        多人共用一个代理时, '谁在用、用了多少' 是最先要回答的问题。
        caller 是访问口令的哈希短码, 不存明文; 未启用鉴权时全部是 default。
        """
        since = time.time() - hours * 3600
        self.flush()
        rs = self._reader().execute("""
                SELECT COALESCE(NULLIF(caller, ''), 'default') caller,
                       COUNT(*) total,
                       SUM(CASE WHEN status BETWEEN 200 AND 299 THEN 1 ELSE 0 END) ok,
                       SUM(prompt_tokens) prompt,
                       SUM(cached_tokens) cached,
                       SUM(output_tokens) output,
                       SUM(allowance_usd) allowance,
                       MAX(ts) last_ts,
                       COUNT(DISTINCT model) models,
                       COUNT(DISTINCT sid) sessions
                FROM requests WHERE ts >= ?
                GROUP BY caller ORDER BY total DESC""", [since]).fetchall()
        return [{
            "caller": r["caller"],
            "total": r["total"] or 0,
            "ok": r["ok"] or 0,
            "prompt_tokens": r["prompt"] or 0,
            "cached_tokens": r["cached"] or 0,
            "output_tokens": r["output"] or 0,
            "cache_rate": ((r["cached"] or 0) / r["prompt"]) if r["prompt"] else 0.0,
            "allowance_usd": r["allowance"] or 0.0,
            "last_ts": r["last_ts"],
            "models": r["models"] or 0,
            "sessions": r["sessions"] or 0,
        } for r in rs]

    def requests(self, limit: int = 200, model: str = "",
                 status: str = "", key_id: str = "",
                 hours: float = 0.0, offset: int = 0) -> list:
        """最近的逐请求明细, 面板表格用。

        这个方法是面板 /api/requests 的唯一数据来源。它曾经在一次重构中
        被 callers() 覆盖掉, 而路由仍然在调它 —— 结果是 AttributeError
        在 handler 里抛出、响应直接断开, 浏览器看到的是
        net::ERR_EMPTY_RESPONSE 而不是任何可读的错误。所以这里没有做
        "静默返回空列表" 的降级: 方法不存在就该在 CI 里被抓到, 而不是
        表现成"面板没数据"。

        status 过滤只认 ok / err 两种粗粒度:
            ok   -> 2xx
            err  -> 非 2xx, 或尚未落库完成 (NULL)
        NULL 归到 err 是有意的: in_flight 的请求或中途崩溃留下的记录,
        对排查的人来说都属于"没成功"。

        key_id 过滤: 传具体 kid 精确匹配。老库里可能还有 `caller_*` 的
        历史行 (旧版允许客户端自带上游 key), 现在只可能被"全部 Key"包含。

        分页: offset 配合 limit 翻页。面板默认 50 条一页 —— 只有 limit 时
        早期记录会被最近几百条挤出去(实际踩过: eco 模型的 19 条记录全在
        最近 200 条之外, 看起来像"没记录")。
        """
        clause, params = self._request_filter(model, status, key_id, hours)
        sql = "SELECT * FROM requests"
        if clause:
            sql += " WHERE " + clause
        sql += " ORDER BY id DESC LIMIT ? OFFSET ?"
        # 上限 2000: 面板一次最多画这么多行, 再多也没人看, 但请求体
        # 会线性变大。
        params.append(max(1, min(2000, limit)))
        params.append(max(0, offset))
        self.flush()
        rs = self._reader().execute(sql, params).fetchall()
        out = []
        for r in rs:
            d = dict(r)
            d["time"] = time.strftime("%H:%M:%S", time.localtime(d["ts"]))
            # 面板的"复制排查信息"按钮要把时间粘进 cache.log 里 grep, 而日志行的
            # 时间列是 %m-%d %H:%M:%S (不带年份)。这里直接按同一格式下发, 免得
            # 前端用浏览器时区去拼 —— 面板可能从别的时区的机器上打开。
            d["stamp"] = time.strftime("%m-%d %H:%M:%S", time.localtime(d["ts"]))
            p = d.get("prompt_tokens") or 0
            d["cache_rate"] = ((d.get("cached_tokens") or 0) / p) if p else 0.0
            # 端到端 = 输出 / 总耗时。与 speed_tps(纯解码) 并列下发, 由面板
            # 决定显示哪个 —— 单次请求里首字常占总耗时一半, 两个数差一倍很正常。
            dur = d.get("duration_ms") or 0
            outn = d.get("output_tokens") or 0
            d["speed_e2e_tps"] = (outn / (dur / 1000.0)) if (dur >= 6 and outn) else None
            out.append(d)
        return out

    def count_requests(self, model: str = "", status: str = "",
                       key_id: str = "", hours: float = 0.0) -> int:
        """同一套筛选条件下的总条数, 给面板分页用。

        必须和 requests() 共用 _request_filter: 两边条件一旦不一致,
        页码就会和实际行数对不上, 表现成"翻到第 3 页是空的"这种怪事。
        """
        clause, params = self._request_filter(model, status, key_id, hours)
        sql = "SELECT COUNT(*) FROM requests"
        if clause:
            sql += " WHERE " + clause
        self.flush()
        row = self._reader().execute(sql, params).fetchone()
        return int(row[0] or 0)

    @staticmethod
    def _request_filter(model: str = "", status: str = "",
                        key_id: str = "", hours: float = 0.0) -> tuple[str, list]:
        """把面板的筛选条件翻译成 SQL。明细、总数和 CSV 共用, 免得口径漂移。

        hours > 0 才加时间条件: 0 表示"不限时间", 这样老的调用方
        (不传 hours) 行为一字不变。
        """
        where, params = [], []
        if model:
            where.append("model = ?")
            params.append(model)
        if status == "err":
            where.append("(status IS NULL OR status NOT BETWEEN 200 AND 299)")
        elif status == "ok":
            where.append("status BETWEEN 200 AND 299")
        if key_id:
            where.append("key_id = ?")
            params.append(key_id)
        if hours and hours > 0:
            where.append("ts >= ?")
            params.append(time.time() - hours * 3600.0)
        return " AND ".join(where), params

    def key_stats(self, hours: float = 24.0) -> list:
        """按 key 聚合, 给面板的 key 状态表用。

        这里只算"这个 key 服务了多少", 不代表上游的剩余额度 ——
        剩余额度上游不提供接口, 只能靠错误码间接判断 (见 KeyPool.report)。
        """
        since = time.time() - hours * 3600
        self.flush()
        rs = self._reader().execute("""
                SELECT COALESCE(key_id, '') key_id,
                       COUNT(*) total,
                       SUM(CASE WHEN status BETWEEN 200 AND 299 THEN 1 ELSE 0 END) ok,
                       SUM(CASE WHEN status BETWEEN 200 AND 299 THEN prompt_tokens ELSE 0 END) prompt,
                       SUM(CASE WHEN status BETWEEN 200 AND 299 THEN cached_tokens ELSE 0 END) cached,
                       SUM(CASE WHEN status BETWEEN 200 AND 299 THEN output_tokens ELSE 0 END) output,
                       SUM(CASE WHEN status BETWEEN 200 AND 299 THEN allowance_usd ELSE 0 END) allowance,
                       MAX(ts) last_ts
                FROM requests WHERE ts >= ?
                GROUP BY key_id""", [since]).fetchall()
        out = []
        for r in rs:
            p, c = r["prompt"] or 0, r["cached"] or 0
            out.append({
                "key_id": r["key_id"] or "",
                "total": r["total"] or 0,
                "ok": r["ok"] or 0,
                "prompt_tokens": p,
                "cached_tokens": c,
                "output_tokens": r["output"] or 0,
                "cache_rate": (c / p) if p else 0.0,
                "allowance_usd": r["allowance"] or 0.0,
                "last_ts": r["last_ts"],
            })
        return out

    # -- key 状态持久化 -------------------------------------------
    def load_key_states(self) -> list:
        try:
            rs = self._reader().execute(
                "SELECT * FROM keys").fetchall()
            return [dict(r) for r in rs]
        except sqlite3.Error:
            return []

    def save_key_states(self, rows: list):
        """整表覆盖写入。key 数量是个位数, 简单比增量可靠。"""
        now = time.time()
        with self._lock:
            self._conn.execute("DELETE FROM keys")
            self._conn.executemany(
                "INSERT INTO keys (kid,label,state,until,fails,last_error,"
                "last_status,updated_at) VALUES (?,?,?,?,?,?,?,?)",
                [(r.get("kid", ""), r.get("label", ""), r.get("state", "active"),
                  r.get("until") or 0.0, r.get("fails") or 0,
                  (r.get("last_error") or "")[:200], r.get("last_status") or 0,
                  now) for r in rows if r.get("kid")])
            self._mark_dirty()

    def export_csv(self, hours: float = 24, key_id: str = "") -> bytes:
        since = time.time() - hours * 3600
        clause, params = self._request_filter("", "", key_id)
        sql = "SELECT * FROM requests WHERE ts >= ?"
        params = [since] + params
        if clause:
            sql += " AND " + clause
        sql += " ORDER BY id DESC"
        self.flush()
        rs = self._reader().execute(sql, params).fetchall()
        buf = io.StringIO()
        w = csv.writer(buf)
        w.writerow(["时间", "模型", "流式", "协议", "Agent", "首轮", "回退", "压缩",
                    "空闲min",
                    "状态", "Key", "首字ms", "持续ms",
                    "生成ms", "解码t/s", "端到端t/s", "输入", "缓存命中", "命中率", "输出",
                    "推理", "实扣USD", "牌价USD", "额度USD", "计费来源",
                    "图片", "模态", "会话", "匹配", "错误"])
        for r in rs:
            p, c = r["prompt_tokens"] or 0, r["cached_tokens"] or 0
            w.writerow([
                time.strftime("%Y-%m-%d %H:%M:%S", time.localtime(r["ts"])),
                r["model"], "是" if r["stream"] else "否",
                r["protocol"] or "chat",
                r["agent"] or "",
                "是" if r["first_turn"] else "",
                "是" if r["truncated"] else "",
                "是" if r["compressed"] else "",
                (round(r["idle_min"], 1) if r["idle_min"] else ""),
                r["status"] or "",
                r["key_id"] or "",
                None if r["ttft_ms"] is None else round(r["ttft_ms"], 1),
                None if r["duration_ms"] is None else round(r["duration_ms"], 1),
                None if r["gen_ms"] is None else round(r["gen_ms"], 1),
                None if r["speed_tps"] is None else round(r["speed_tps"], 2),
                # 端到端 = 输出 / 总耗时, 与面板 / /api/requests 同口径同门槛:
                # 总耗时不足 6ms 时测不出真实吞吐, 留空而不是编一个数。
                (round((r["output_tokens"] or 0) / (r["duration_ms"] / 1000.0), 2)
                 if (r["duration_ms"] or 0) >= 6 and (r["output_tokens"] or 0)
                 else None),
                p, c, f"{(c / p * 100):.1f}%" if p else "",
                r["output_tokens"],
                r["reasoning_tokens"],
                r["cost_usd"], r["list_cost_usd"], r["allowance_usd"],
                r["billing_source"],
                r["image_count"], r["modalities"],
                r["sid"], r["match_len"], r["error"],
            ])
        return ("\ufeff" + buf.getvalue()).encode("utf-8")  # BOM 让 Excel 正确识别中文

    def close(self):
        self._stop.set()
        try:
            self.flush(force=True)
        except Exception:
            pass
        self.close_reader()
        with self._lock:
            self._conn.close()


# ================================================================ 模型目录同步

class ModelCatalog:
    """从上游拉模型目录并落库; 失败不阻塞服务。"""

    def __init__(self, store: Store, pool=None):
        self.store = store
        self.pool = pool            # KeyPool | None
        self.last_error = ""
        self.last_sync = 0.0

    def sync(self, key: str = "") -> int:
        """同步模型目录。key 为空时从 key 池里挑一个可用 key。

        池子空 (服务端没配 key) 时这里拉到东西才奇怪, 所以静默返回 0,
        不打扰用户 —— 真正影响可用性的是 /v1 请求, 那里会明确报 503。
        """
        k = (key or "").strip()
        if not k and self.pool is not None:
            e = self.pool.pick("")
            k = e.key if e else ""
        if not k:
            self.last_error = "no key"
            return 0
        try:
            data = json.loads(_fetch_upstream_json(UPSTREAM_MODELS, k))
            items = data.get("data") or []
            n = self.store.upsert_models(items)
            self.last_sync = time.time()
            self.last_error = ""
            return n
        except Exception as e:
            self.last_error = str(e)
            sys.stderr.write(f"[proxy] 模型目录同步失败: {e}\n")
            return 0


# ================================================================ 面板

DASHBOARD = r"""<!DOCTYPE html>
<html lang="zh-CN"><head>
<meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="color-scheme" content="dark">
<title>OpenCode Go 转发面板</title>
<style>
:root{
  color-scheme:dark;
  --bg:#0b0e14; --panel:#12161f; --panel2:#181d28; --line:#232a36; --line2:#1a212d;
  --fg:#e8edf5; --dim:#8b95a8; --faint:#606b7e;
  --accent:#5aa2ff; --ok:#3ecf8e; --warn:#f2a93b; --err:#f2565b; --violet:#a78bfa;
  --mono:ui-monospace,SFMono-Regular,"JetBrains Mono","Cascadia Code",Consolas,monospace;
  --sans:-apple-system,BlinkMacSystemFont,"Segoe UI","PingFang SC","Microsoft YaHei",sans-serif;
}
*,*::before,*::after{box-sizing:border-box}
body{margin:0;color:var(--fg);background:var(--bg);
  background-image:radial-gradient(900px 420px at 12% -8%,#16233a66,transparent 70%);
  background-repeat:no-repeat;
  font:13.5px/1.5 var(--sans);-webkit-font-smoothing:antialiased}
:focus-visible{outline:2px solid var(--accent);outline-offset:2px;border-radius:6px}
.sr-only{position:absolute;width:1px;height:1px;margin:-1px;padding:0;overflow:hidden;
  clip:rect(0 0 0 0);white-space:nowrap;border:0}

/* ---------- 顶栏 ---------- */
header{position:sticky;top:0;z-index:20;display:flex;align-items:center;gap:10px;
  flex-wrap:wrap;padding:11px 20px;border-bottom:1px solid var(--line);
  background:rgba(11,14,20,.86);-webkit-backdrop-filter:blur(12px);backdrop-filter:blur(12px)}
.brand{display:flex;align-items:center;gap:9px;min-width:0}
.dot{width:7px;height:7px;border-radius:50%;flex:none;background:var(--err);
  box-shadow:0 0 0 3px #f2565b22,0 0 9px #f2565b99;transition:background .3s,box-shadow .3s}
.dot.on{background:var(--ok);box-shadow:0 0 0 3px #3ecf8e22,0 0 9px #3ecf8e99}
h1{margin:0;font-size:14.5px;font-weight:600;letter-spacing:.2px;white-space:nowrap}
h1 span{color:var(--faint);font-weight:500}
.chips{margin-left:auto;display:flex;align-items:center;gap:6px;flex-wrap:wrap}
.chip{display:inline-flex;align-items:center;gap:4px;padding:2.5px 9px;border-radius:99px;
  border:1px solid var(--line);background:#0e131c;white-space:nowrap;
  font:11px/1.55 var(--mono);color:var(--dim)}
.chip b{font-weight:600;color:var(--fg)}

/* ---------- 工具栏 ---------- */
.toolbar{display:flex;align-items:center;gap:8px;flex-wrap:wrap;padding:12px 20px 0}
.toolbar .sep{width:1px;height:20px;background:var(--line);margin:0 2px}
.toolbar .grow{flex:1 1 0}
select,.btn{height:32px;border-radius:8px;border:1px solid var(--line);background:var(--panel2);
  color:var(--fg);font:12px var(--sans);
  transition:background-color .16s,border-color .16s,color .16s}
select{appearance:none;-webkit-appearance:none;cursor:pointer;padding:0 28px 0 10px;
  background-repeat:no-repeat;background-position:right 9px center;background-size:11px;
  background-image:url("data:image/svg+xml;utf8,%3Csvg xmlns='http://www.w3.org/2000/svg' width='12' height='12' viewBox='0 0 12 12'%3E%3Cpath d='M3 4.5 6 7.5 9 4.5' fill='none' stroke='%238b95a8' stroke-width='1.5' stroke-linecap='round' stroke-linejoin='round'/%3E%3C/svg%3E")}
select:hover,.btn:hover{background-color:#1e2533;border-color:#394354}
.btn{display:inline-flex;align-items:center;gap:6px;padding:0 12px;cursor:pointer;
  font-weight:500;white-space:nowrap}
.btn svg{width:14px;height:14px;flex:none}
.btn:active{background-color:#161c27}
.btn:disabled{opacity:.55;cursor:progress}

/* ---------- 今日 / 本月 ---------- */
.periods{display:grid;grid-template-columns:repeat(2,minmax(0,1fr));
  gap:10px;padding:12px 20px 0}
@media (max-width:800px){.periods{grid-template-columns:1fr}}
.pcard{position:relative;overflow:hidden;border:1px solid var(--line);border-radius:12px;
  padding:12px 15px 11px;background:linear-gradient(180deg,#141a25,#11151d)}
.pcard::before{content:"";position:absolute;left:0;right:0;top:0;height:1px;
  background:linear-gradient(90deg,transparent,#3a4763,transparent)}
.ph{display:flex;align-items:center;gap:8px;margin-bottom:10px}
.ptitle{font-size:12.5px;font-weight:600;letter-spacing:.3px}
.pdate{margin-left:auto;font:11px var(--mono);color:var(--faint)}
.pgrid{display:grid;grid-template-columns:repeat(3,minmax(0,1fr));gap:10px}
.pk{font-size:10.5px;color:var(--dim);letter-spacing:.02em;white-space:nowrap}
.pv{margin-top:2px;white-space:nowrap;font:600 17.5px/1.3 var(--mono);
  font-variant-numeric:tabular-nums;letter-spacing:-.01em}
.pv.money{color:var(--ok)}
.pdeltas{display:flex;flex-wrap:wrap;gap:5px;margin-top:9px}
.delta{display:inline-flex;align-items:center;gap:3px;padding:3px 7px;border-radius:99px;
  border:1px solid var(--line);background:#0e131c;
  font:10.5px/1 var(--mono);color:var(--dim);white-space:nowrap}
.delta svg{width:9px;height:9px;flex:none}
.delta.down svg{transform:rotate(180deg)}
.delta.down{color:var(--faint)}
.delta .dl{color:var(--faint);margin-left:1px}
.pbar{height:3px;margin-top:10px;border-radius:2px;background:#1b222e;overflow:hidden}
.pbar i{display:block;height:100%;width:0;border-radius:2px;
  background:linear-gradient(90deg,#2f6fb8,var(--accent));transition:width .4s ease}
.pfoot{display:flex;flex-wrap:wrap;gap:3px 6px;margin-top:9px;padding-top:8px;
  border-top:1px dashed var(--line);font:10.5px/1.7 var(--mono);color:var(--dim)}
.pfoot>span+span::before{content:"·";color:#4a5468;margin:0 7px 0 1px}
.pfoot b{color:var(--fg);font-weight:600}
.pfoot .pf-basis{color:var(--faint)}

/* ---------- KPI ---------- */
.kpis{display:grid;grid-template-columns:repeat(4,minmax(0,1fr));
  gap:10px;padding:10px 20px 0}
@media (max-width:1180px){.kpis{grid-template-columns:repeat(2,minmax(0,1fr))}}
@media (max-width:560px){.kpis{grid-template-columns:1fr}}
.kpi-group{border:1px solid var(--line);border-radius:12px;padding:9px 9px 10px;
  background:linear-gradient(180deg,#131822,#10141c)}
.kg-head{display:flex;align-items:center;gap:6px;margin:2px 0 8px 3px;
  font-size:10px;font-weight:600;letter-spacing:.12em;text-transform:uppercase;color:var(--faint)}
.kg-head i{display:block;width:5px;height:5px;border-radius:2px;flex:none;background:var(--accent)}
.kpi-group[data-tone="ok"] .kg-head i{background:var(--ok)}
.kpi-group[data-tone="warn"] .kg-head i{background:var(--warn)}
.kpi-group[data-tone="violet"] .kg-head i{background:var(--violet)}
.kg-body{display:flex;gap:6px}
.kpi{flex:1 1 0;min-width:0;padding:8px 9px 9px;border:1px solid #1c2330;border-radius:8px;
  background:#0d1219;overflow:hidden;
  transition:border-color .16s,background-color .16s}
.kpi:hover{border-color:#2c3747;background:#0f1520}
.kpi .k{font-size:10.5px;color:var(--dim);white-space:nowrap;overflow:hidden;text-overflow:ellipsis}
.kpi .v{margin-top:3px;white-space:nowrap;font:600 16.5px/1.25 var(--mono);
  font-variant-numeric:tabular-nums;letter-spacing:-.02em}
.kpi .sub{margin-top:1px;font:10px/1.35 var(--mono);color:var(--dim);
  white-space:nowrap;overflow:hidden;text-overflow:ellipsis}
.kpi .sub .u{font-size:9.5px}
.u{font-size:11px;font-weight:500;color:var(--dim);margin-left:1px;letter-spacing:0}

/* ---------- 表格 ---------- */
section{padding:0 20px 18px}
h2{display:flex;align-items:baseline;gap:8px;margin:18px 0 8px;
  font-size:11px;font-weight:600;letter-spacing:.1em;text-transform:uppercase;color:var(--dim)}
h2 em{font:11px var(--mono);font-style:normal;letter-spacing:0;text-transform:none;color:var(--faint)}
.twrap{overflow-x:auto;border:1px solid var(--line);border-radius:10px;background:var(--panel);
  scrollbar-width:thin}
.twrap::-webkit-scrollbar{height:9px}
.twrap::-webkit-scrollbar-thumb{background:#2a3342;border-radius:5px}
.twrap::-webkit-scrollbar-track{background:transparent}
.twrap:focus-visible{outline-offset:-2px}
.twrap[hidden]{display:none}
/* 可折叠模块: 标题本身就是按钮。箭头只是 aria-expanded 的视觉反映,
   键盘 (button 自带 Enter/Space) 和读屏走的是同一份状态。 */
h2 .h2btn{display:flex;flex:1 1 auto;align-items:baseline;gap:8px;min-width:0;
  margin:0;padding:0;border:0;background:none;color:inherit;font:inherit;
  letter-spacing:inherit;text-transform:inherit;text-align:left;cursor:pointer}
h2 .h2btn:hover{color:var(--fg)}
.pager{margin-left:auto;display:flex;align-items:center;gap:6px;
  text-transform:none;letter-spacing:0}
.pager button{font:11px var(--mono);padding:2px 9px;border:1px solid var(--line);
  border-radius:6px;background:var(--panel);color:var(--dim);cursor:pointer}
.pager button:hover:not(:disabled){color:var(--fg);border-color:var(--dim)}
.pager button:disabled{opacity:.35;cursor:default}
h2 .h2btn .cv{width:9px;height:9px;flex:none;color:var(--faint);
  transition:transform .16s ease}
h2 .h2btn[aria-expanded="false"] .cv{transform:rotate(-90deg)}
h2 .h2btn:focus-visible{outline:2px solid var(--accent);outline-offset:3px;border-radius:4px}
table{width:100%;border-collapse:collapse;font:12px/1.55 var(--mono)}
table.wide{min-width:920px}
th{padding:8px 11px;border-bottom:1px solid var(--line);background:var(--panel2);
  color:var(--dim);font-size:11px;font-weight:600;letter-spacing:.04em;
  text-align:right;white-space:nowrap}
th.l,td.l{text-align:left}
th.g,td.g{border-left:1px solid #1e2532}
td{padding:7px 11px;border-bottom:1px solid var(--line2);text-align:right;
  white-space:nowrap;font-variant-numeric:tabular-nums}
tbody tr:last-child td{border-bottom:0}
tbody tr:hover td{background:#151b26}
.num{color:var(--fg)} .dim{color:var(--faint)}
.ok{color:var(--ok)} .warn{color:var(--warn)} .err{color:var(--err)}
.pill{display:inline-block;padding:1px 7px;border-radius:99px;font-size:11px;
  border:1px solid var(--line)}
.pill.s{color:var(--accent);border-color:#2b4a73;background:#16243a}
.pill.n{color:var(--dim)}
.pill.mm{color:var(--violet);border-color:#4c3070;background:#241a33}
.pill.ok{color:var(--ok);border-color:#2a5d47;background:#12261d}
.pill.warn{color:var(--warn);border-color:#5e4720;background:#241d10}
.pill.err{color:var(--err);border-color:#5c2c30;background:#241315}
.pill.off{color:var(--faint)}
/* agent 类型: 主会话不作噪音, 其余三种各自一色, 一眼能扫出"这轮是谁发的" */
.pill.ag{color:var(--faint);border-color:#333940;background:#1a1d22}
.pill.sub{color:var(--accent);border-color:#2b4a73;background:#16243a}
.pill.team{color:var(--violet);border-color:#4c3070;background:#241a33}
.pill.cmp{color:var(--warn);border-color:#5e4720;background:#241d10}
/* 首轮 / 回退 / 压缩: 三个都不算故障, 但都会让命中率看起来很难看 */
.pill.ft{color:var(--faint);border-color:#333940;background:transparent}
.pill.bk{color:#7fc4d8;border-color:#26485a;background:#101f26}
.pill.cp{color:#d9a3f5;border-color:#4a2f63;background:#211530}
.pill.idl{color:#e8b86d;border-color:#5c4526;background:#241c10}
.klabel{color:var(--fg);font-weight:600}
.kmask{color:var(--faint);font-size:11px}
.small{font-size:11px}
.bar{display:inline-block;vertical-align:middle;width:52px;height:4px;margin-right:6px;
  border-radius:2px;background:var(--line);overflow:hidden}
.bar i{display:block;height:100%;background:var(--ok)}
/* 明细行尾的复制按钮: 常驻但很淡, 悬停才提亮 —— 200 行里放一列高对比图标,
   注意力会从数字上被抢走; 而完全不显示又会让人以为没这功能。 */
td.act{width:34px;padding:2px 8px 2px 4px;text-align:center}
.cpbtn{display:inline-flex;align-items:center;justify-content:center;
  width:22px;height:22px;padding:0;border:1px solid transparent;border-radius:6px;
  background:none;color:var(--faint);cursor:pointer;vertical-align:middle;
  transition:color .16s,border-color .16s,background-color .16s}
.cpbtn svg{width:12px;height:12px;display:block}
tbody tr:hover .cpbtn{color:var(--dim);border-color:var(--line)}
.cpbtn:hover{color:var(--accent);border-color:#2b4a73;background:#16243a}
.cpbtn:active{background:#1b2c46}
.cpbtn.done{color:var(--ok);border-color:#2a5d47;background:#12261d}
.empty{padding:28px 0;text-align:center;color:var(--faint);font:12.5px var(--sans)}
.flash td{animation:flash .7s ease-out}
@keyframes flash{from{background-color:#15311f}to{background-color:transparent}}

@media (max-width:640px){
  header,.toolbar,section{padding-left:13px;padding-right:13px}
  .periods,.kpis{padding-left:13px;padding-right:13px}
  .kpis{grid-template-columns:1fr}
  h1 span{display:none}
}
@media (max-width:420px){
  .pv{font-size:16px}
  .kg-body{flex-wrap:wrap}
  .kg-body .kpi{flex:1 1 82px}
}
@media (prefers-reduced-motion:reduce){
  *,*::before,*::after{animation-duration:.001ms !important;transition-duration:.001ms !important}
  .delta.down svg{transform:rotate(180deg)}
}
</style></head><body>

<header>
  <div class="brand">
    <span class="dot" id="dot" aria-hidden="true"></span>
    <h1>OpenCode Go <span>· 转发面板</span></h1>
  </div>
  <div class="chips" id="meta"><span class="chip">连接中…</span></div>
</header>

<div class="toolbar">
  <label class="sr-only" for="f-hours">时间范围</label>
  <select id="f-hours">
    <option value="1">最近 1 小时</option>
    <option value="6">最近 6 小时</option>
    <option value="24" selected>最近 24 小时</option>
    <option value="168">最近 7 天</option>
    <option value="8760">全部</option>
  </select>
  <label class="sr-only" for="f-model">模型筛选</label>
  <select id="f-model"><option value="">全部模型</option></select>
  <label class="sr-only" for="f-status">状态筛选</label>
  <select id="f-status">
    <option value="">全部状态</option>
    <option value="ok">仅成功</option>
    <option value="err">仅失败</option>
  </select>
  <label class="sr-only" for="f-key">Key 筛选</label>
  <select id="f-key"><option value="">全部 Key</option></select>
  <span class="sep" aria-hidden="true"></span>
  <button class="btn" id="btn-refresh" type="button">
    <svg viewBox="0 0 16 16" aria-hidden="true"><path d="M13.4 8a5.4 5.4 0 1 1-1.6-3.8M13.6 2.6V5.2h-2.6" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"/></svg>
    刷新
  </button>
  <span class="grow"></span>
  <button class="btn" id="btn-csv" type="button">
    <svg viewBox="0 0 16 16" aria-hidden="true"><path d="M8 2.4v7.2m0 0 2.6-2.6M8 9.6 5.4 7M3 11.6v1.9h10v-1.9" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"/></svg>
    导出 CSV
  </button>
  <button class="btn" id="btn-sync" type="button">
    <svg viewBox="0 0 16 16" aria-hidden="true"><path d="M3 8a5 5 0 0 1 8.6-3.5M13 8a5 5 0 0 1-8.6 3.5M3.3 2.9v2.6h2.6M12.7 13.1v-2.6h-2.6" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"/></svg>
    同步模型目录
  </button>
</div>

<div class="periods">
  <div class="pcard">
    <div class="ph"><span class="ptitle">今日</span><span class="pdate" id="p-today-date"></span></div>
    <div class="pgrid">
      <div><div class="pk">请求</div><div class="pv" id="p-today-req">0</div></div>
      <div><div class="pk">Token 总数</div><div class="pv" id="p-today-tok">0</div></div>
      <div><div class="pk">预估费用</div><div class="pv money" id="p-today-cost">—</div></div>
    </div>
    <div class="pdeltas" id="p-today-delta"></div>
    <div class="pfoot" id="p-today-foot"></div>
  </div>
  <div class="pcard">
    <div class="ph"><span class="ptitle">本月</span><span class="pdate" id="p-month-date"></span></div>
    <div class="pgrid">
      <div><div class="pk">请求</div><div class="pv" id="p-month-req">0</div></div>
      <div><div class="pk">Token 总数</div><div class="pv" id="p-month-tok">0</div></div>
      <div><div class="pk">预估费用</div><div class="pv money" id="p-month-cost">—</div></div>
    </div>
    <div class="pdeltas" id="p-month-delta"></div>
    <div class="pbar" aria-hidden="true"><i id="p-month-bar"></i></div>
    <div class="pfoot" id="p-month-foot"></div>
  </div>
</div>

<div class="kpis">
  <div class="kpi-group">
    <div class="kg-head"><i></i>请求量</div>
    <div class="kg-body">
      <div class="kpi"><div class="k">窗口请求</div><div class="v" id="c-total">0</div></div>
      <div class="kpi"><div class="k">进行中</div><div class="v" id="c-active">0</div></div>
      <div class="kpi"><div class="k">图片数</div><div class="v" id="c-img">0</div></div>
    </div>
  </div>
  <div class="kpi-group" data-tone="ok">
    <div class="kg-head"><i></i>Token</div>
    <div class="kg-body">
      <div class="kpi"><div class="k">输出</div><div class="v" id="c-out">0</div></div>
      <div class="kpi"><div class="k">命中缓存</div><div class="v" id="c-cached">0</div></div>
      <div class="kpi"><div class="k">命中率</div><div class="v" id="c-rate">0.0<span class="u">%</span></div></div>
    </div>
  </div>
  <div class="kpi-group" data-tone="warn">
    <div class="kg-head"><i></i>性能</div>
    <div class="kg-body">
      <div class="kpi" title="主数字: 解码速度 = 输出 token / 生成耗时(总耗时减首字), 反映模型吐字能力。副行: 端到端速度 = 输出 token / 总耗时, 含首字等待, 反映体感 —— 首字越长, 两个数差得越多。"><div class="k">解码速度</div><div class="v" id="c-tps">—</div>
        <div class="sub" id="c-tps-sub"></div></div>
      <div class="kpi"><div class="k">平均首字</div><div class="v" id="c-ttft">—</div></div>
      <div class="kpi"><div class="k">平均持续</div><div class="v" id="c-dur">—</div></div>
    </div>
  </div>
  <div class="kpi-group" data-tone="violet">
    <div class="kg-head"><i></i>费用</div>
    <div class="kg-body">
      <div class="kpi"><div class="k">额度消耗</div><div class="v" id="c-allow">0<span class="u">$</span></div></div>
      <div class="kpi"><div class="k">牌价总额</div><div class="v" id="c-list">0<span class="u">$</span></div></div>
    </div>
  </div>
</div>

<section>
  <h2>上游 Key <em id="h-keys"></em></h2>
  <div class="twrap" role="region" aria-label="上游 Key 状态" tabindex="0">
    <table class="wide">
      <caption class="sr-only">各上游 Key 的可用状态、模式与用量</caption>
      <thead><tr>
        <th class="l" scope="col">Key</th><th class="l" scope="col">状态</th>
        <th class="l" scope="col">模式</th>
        <th scope="col">请求</th><th scope="col">成功</th>
        <th class="g" scope="col">输出</th><th scope="col">命中率</th>
        <th class="g" scope="col">额度$</th>
        <th class="l" scope="col">最近使用</th>
        <th class="l" scope="col">最近错误</th>
        <th scope="col">操作</th>
      </tr></thead>
      <tbody id="rows-key"><tr><td colspan="11" class="empty">加载中…</td></tr></tbody>
    </table>
  </div>
</section>

<section>
  <h2><button class="h2btn" type="button" data-fold="model" aria-expanded="true"
      aria-controls="body-model"><svg class="cv" viewBox="0 0 10 10" aria-hidden="true"
      ><path d="M2 4l3 3 3-3" fill="none" stroke="currentColor" stroke-width="1.6"
      stroke-linecap="round" stroke-linejoin="round"/></svg>逐模型汇总
      <em id="h-break"></em></button></h2>
  <div class="twrap" id="body-model" role="region" aria-label="逐模型汇总" tabindex="0">
    <table>
      <caption class="sr-only">按模型聚合的请求量、Token、缓存命中与费用</caption>
      <thead><tr>
        <th class="l" scope="col">模型</th><th scope="col">请求</th><th scope="col">成功</th>
        <th class="g" scope="col" title="解码: 输出 token / 生成耗时(不含首字) —— 模型吐字能力">解码 t/s</th>
        <th class="g" scope="col" title="端到端: 输出 token / 总耗时(含首字等待) —— 体感速度">端到端 t/s</th>
        <th class="g" scope="col">输出</th><th scope="col">命中</th>
        <th scope="col">命中率</th><th scope="col">输入</th>
        <th class="g" scope="col">额度$</th><th scope="col">牌价$</th>
        <th class="g" scope="col">图片</th>
        <th class="g" scope="col">首字</th><th scope="col">持续</th>
      </tr></thead>
      <tbody id="rows-model"><tr><td colspan="13" class="empty">暂无数据</td></tr></tbody>
    </table>
  </div>
</section>

<section>
  <h2>请求明细 <em id="h-req"></em>
    <span class="pager">
      <button id="pg-prev" type="button" disabled>‹ 上一页</button>
      <button id="pg-next" type="button" disabled>下一页 ›</button>
    </span>
  </h2>
  <div class="twrap" role="region" aria-label="请求明细" tabindex="0">
    <table class="wide">
      <caption class="sr-only">请求明细，按时间倒序分页显示</caption>
      <thead><tr>
        <th class="l" scope="col">时间</th><th class="l" scope="col">模型</th>
        <th class="l" scope="col">Key</th>
        <th class="l" scope="col">模式</th><th class="l" scope="col"
            title="X-Agent-Type: main / subagent / team / compacting。首轮=该会话第一条请求; 回退=历史比上轮短">Agent</th>
        <th scope="col">状态</th>
        <th class="g" scope="col">首字</th><th scope="col">持续</th>
        <th scope="col" title="解码: 输出 token / 生成耗时(不含首字) —— 模型吐字能力。非流式没有可观测的首字时刻, 这一列与端到端相同">解码 t/s</th>
        <th scope="col" title="端到端: 输出 token / 总耗时(含首字等待) —— 体感速度">端到端 t/s</th>
        <th class="g" scope="col">输出</th><th scope="col">命中</th>
        <th scope="col">命中率</th><th scope="col">输入</th><th scope="col">推理</th>
        <th class="g" scope="col">额度$</th>
        <th class="g" scope="col">模态</th><th class="l" scope="col">会话/匹配</th>
        <th scope="col"><span class="sr-only">复制排查信息</span></th>
      </tr></thead>
      <tbody id="rows"><tr><td colspan="19" class="empty">等待请求…</td></tr></tbody>
    </table>
  </div>
</section>

<script>
const $ = id => document.getElementById(id);

/* ---------------- 可折叠模块 ---------------- */
// 状态记在 localStorage, 刷新后保持; 默认展开。
// 读数先取 localStorage 再落地, 避免"先画开、再跳成收起"的闪烁。
document.querySelectorAll('[data-fold]').forEach(function (btn) {
  const key = 'wb.fold.' + btn.dataset.fold;
  const body = document.getElementById(btn.getAttribute('aria-controls'));
  function apply(open) {
    btn.setAttribute('aria-expanded', open ? 'true' : 'false');
    if (body) body.hidden = !open;
  }
  let saved = null;
  try { saved = localStorage.getItem(key); } catch (e) {}
  apply(saved === null ? true : saved === '1');
  btn.addEventListener('click', function () {
    const open = btn.getAttribute('aria-expanded') !== 'true';
    apply(open);
    try { localStorage.setItem(key, open ? '1' : '0'); } catch (e) {}
  });
});

/* ---------------- 数字与单位 ---------------- */
// Token 数量按量级选单位: 小于 1000 用「个数」, 之后 K / M / B / T。
// 每个量级保持最多 3 位有效数字 (1.23K / 12.3K / 123K), 并去掉末尾多余的 0,
// 这样 8 万 和 8 亿 在同一个宽度里都读得出来, 不用先数有几个零。
const UNITS = [[1e12,'T'],[1e9,'B'],[1e6,'M'],[1e3,'K'],[1,'']];
function tokParts(n){
  const v = Number(n);
  if(!isFinite(v) || v <= 0) return ['0',''];
  let i = 0;
  while(i < UNITS.length - 1 && v < UNITS[i][0]) i++;
  let scaled = v / UNITS[i][0];
  let dec = scaled < 10 ? 2 : scaled < 100 ? 1 : 0;
  // 999.6K 四舍五入后是 1000K, 该进位成 1M 而不是显示「1000K」
  if(i > 0 && parseFloat(scaled.toFixed(dec)) >= 1000){
    i--; scaled = v / UNITS[i][0];
    dec = scaled < 10 ? 2 : scaled < 100 ? 1 : 0;
  }
  let s = scaled.toFixed(dec);
  if(s.indexOf('.') >= 0) s = s.replace(/0+$/,'').replace(/\.$/,'');
  return [s, UNITS[i][1]];
}
// 带单位渲染; withTitle 时把精确值放进 title, 需要抠到个位时悬停即可
const tok = (n, withTitle) => {
  const [v,u] = tokParts(n);
  const t = withTitle ? ` title="${num(n)}"` : '';
  return `<span${t}>${v}${u?`<span class="u">${u}</span>`:''}</span>`;
};
const num = n => (Number(n)||0).toLocaleString('en-US');
const pct = v => (Number(v)*100 || 0).toFixed(1);
const durParts = n => n==null ? ['—',''] : (n>=1000 ? [(n/1000).toFixed(2),'s'] : [String(Math.round(n)),'ms']);
// 速度显示: 把不可能的吞吐当成"没测到"。
// 上游偶尔把整个响应用一个 TCP 包发完, 首字与结尾同一瞬间, 生成耗时
// 只有零点几毫秒, 于是算出十几万 t/s。老库里已经存了这种值, 前端也要拦。
// 5000 t/s 远高于任何真实解码速度, 只拦明显不可能的, 不误伤正常值。
// 卡片和两张表共用 tpsBad 这一个判定, 免得改阈值时漏掉其中一处。
const tpsBad = v => v==null || v>=5000;
const tpsTxt = v => tpsBad(v) ? '—' : v.toFixed(1);
// 两列并列显示, 不再用一个数去代表"速度":
//   解码   = 输出 / 生成耗时, 去掉首字等待 —— 模型吐字能力, 数值必然更高
//   端到端 = 输出 / 总耗时, 含首字等待 —— 用户真正等的那个时间
// 首字常占总耗时一半, 两个数差一倍很正常; 只显示一个就会误判慢在哪。
const tpsCell = dec => tpsBad(dec) ? '<span class="dim">—</span>' : dec.toFixed(1);
const e2eCell = e2e => tpsBad(e2e) ? '<span class="dim">—</span>' : e2e.toFixed(1);
// 美元金额: 定点小数, 最多 5 位, 去掉末位的 0。
//   不用科学计数法: 单次成本常在 1e-5 量级, "1.3e-5" 与 "2.1e-5" 哪个大
//   要靠心算, 而 "0.000013" 与 "0.000021" 一眼就能比。
//   唯一例外是低于 1e-5 的值 —— 5 位会四舍五入成 0.00000, 那是把收费
//   显示成免费, 比不美观严重得多; 实测库里有 6.12e-06 这样的记录。
//   这类值补到第一位有效数字为止。
const money = v => {
  if(v==null) return '—';
  if(v===0) return '0';
  const a=Math.abs(v);
  let d=5;
  while(d<9 && a<Math.pow(10,-d)) d++;
  let s=v.toFixed(d);
  if(s.indexOf('.')>=0) s=s.replace(/0+$/,'').replace(/\.$/,'');
  return s; };
const esc = s => String(s??'').replace(/[&<>"']/g,c=>({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]));

const ARROW = '<svg viewBox="0 0 12 12" aria-hidden="true"><path d="M6 9.4V2.6M2.9 5.7 6 2.6l3.1 3.1" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"/></svg>';

/* ---------------- 明细行的复制按钮 ---------------- */
// 用途: 把一条请求的关键信息整理成一段能直接粘给 agent 的文字, 让它去查
// 这次为什么没命中缓存。所以内容按"agent 缺什么"来选, 不是把整行照搬:
//   · 会话 sid + 日志里实际打出来的 16 位前缀 -> 能在 cache.log 里定位到结论行
//   · 时间用 %m-%d %H:%M:%S, 与日志行的时间列逐字一致 (见 requests() 的 stamp)
//   · prompt / cached / 命中率 -> 与日志行的数字对得上
//   · 成本、耗时 -> 判断这次值不值得追
const ICON_COPY = '<svg viewBox="0 0 12 12" aria-hidden="true"><rect x="2.2" y="2.2" width="5.6" height="5.6" rx="1.2" fill="none" stroke="currentColor" stroke-width="1.25"/><path d="M4.6 9.5h4.2a1.2 1.2 0 0 0 1.2-1.2V4.6" fill="none" stroke="currentColor" stroke-width="1.25" stroke-linecap="round"/></svg>';
const ICON_OK = '<svg viewBox="0 0 12 12" aria-hidden="true"><path d="M2.6 6.3 4.9 8.6l4.5-5.2" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round"/></svg>';

// rid -> 复制成功的时刻。表格每秒整块重绘, 按钮节点会被换掉, 所以"已复制"
// 不能只写在 class 上, 要留在数据里, 由下一轮重绘重新贴上去。
const copiedAt = {};
let rowById = new Map();
let pressAt = 0;   // 鼠标按在明细表上的时刻, 用来压住那一秒的重绘

function rowText(x){
  const n = v => Number(v) || 0;
  const prompt = n(x.prompt_tokens), cached = n(x.cached_tokens);
  const rate = prompt ? cached / prompt * 100 : 0;
  const proto = x.protocol === 'responses' ? 'responses'
              : x.protocol === 'messages' ? 'messages' : 'chat';
  const stamp = x.stamp || '';
  const out = [];
  out.push(`[opencode-go-proxy] 缓存排查 ${stamp} · rid=${x.rid}`);
  out.push(`模型  ${x.model} (${proto}, ${x.stream ? '流式' : '非流式'})`);
  out.push(`状态  ${x.in_flight === 1 ? '进行中' : (x.status ?? '—')}`);
  // 来源形态 + 两个"看起来像 miss 但不是"的标记。agent 直接决定这轮
  // 该花多少钱 (compacting 一发 388k, subagent 只有 25k), 不给的话
  // agent 看到一个 0% 命中没法判断值不值得查。
  const ag = (x.agent || '').toLowerCase();
  const mark = [];
  if(x.first_turn) mark.push('会话首轮 (cached=0 属正常)');
  if(x.truncated) mark.push('历史回退 (cached 变小属正常)');
  // 原地压缩是这一轮命中率骤降最常见的原因, 而且完全看不出来 —— 内容真被
  // 摘要替换了, 但会话 id 没变, 所以面板上只有"命中率掉到 15%"。
  if(x.compressed) mark.push('客户端原地压缩 (历史被摘要替换, 命中只到压缩点之前)');
  // 空闲过期: 内容和键都没变, 是上游把缓存丢了。不写出来的话, agent 会
  // 把这条 0.7% 当成前缀被破坏, 白查一遍。
  // 门槛 30 分钟与后端 IDLE_MIN_MINUTES 对齐: 更短的间隔不足以说明缓存
  // 过期, 那时候该查的是前缀有没有被改写。
  if(x.idle_min>=30) mark.push(`空闲 ${Math.round(x.idle_min)} 分钟后上游缓存已过期 (内容未变, 再发一轮即重新预热)`);
  if(ag || mark.length) out.push(`来源  ${ag || '未标注'}${mark.length ? ' · ' + mark.join(' · ') : ''}`);
  if(x.sid) out.push(`会话  ${x.sid}   前缀匹配 ${n(x.match_len)} 条`);
  // 上游直接 429/断流时三样 token 都是 0, 这时候还印"命中率 0.0%"只会让
  // agent 以为这是一次真 miss。整行略过, 由下面的错误行交代发生了什么。
  const used = prompt || cached || n(x.output_tokens) || n(x.reasoning_tokens);
  if(used) out.push(`用量  prompt ${num(prompt)} / cached ${num(cached)}`
    + ` (${prompt ? rate.toFixed(1) + '%' : '—'})`
    + ` / output ${num(x.output_tokens)} / 推理 ${num(x.reasoning_tokens)}`
    + (n(x.image_count) ? ` / 图片 ${n(x.image_count)}` : ''));
  const cost = [];
  if(x.allowance_usd != null) cost.push(`额度 $${money(x.allowance_usd)}`);
  if(x.list_cost_usd != null) cost.push(`牌价 $${money(x.list_cost_usd)}`);
  if(x.billing_source) cost.push(`计费 ${x.billing_source}`);
  if(cost.length) out.push('成本  ' + cost.join(' · '));
  const t = [];
  if(x.ttft_ms != null) t.push(`首字 ${Math.round(x.ttft_ms)}ms`);
  if(x.duration_ms != null) t.push(`总 ${Math.round(x.duration_ms)}ms`);
  if(!tpsBad(x.speed_tps)) t.push(`解码 ${x.speed_tps.toFixed(1)} t/s`);
  if(!tpsBad(x.speed_e2e_tps)) t.push(`端到端 ${x.speed_e2e_tps.toFixed(1)} t/s`);
  if(t.length) out.push('耗时  ' + t.join(' · '));
  // label 和 kid 可能相同 (没配置 label 时), 那就别印两遍。
  const kn = keyName(x.key_id);
  out.push(`Key   ${kn}${x.key_id && x.key_id !== kn ? ` (${x.key_id})` : ''}`);
  // 日志行印的是 sid[:16], 所以给的是能直接 grep 的前缀; 再叠一层分钟级
  // 过滤是因为同一个会话会连着几十轮, 光 sid 会匹配出一堆。
  out.push(x.sid
    ? `日志  grep "sid=${x.sid.slice(0, 16)}" cache.log | grep "${stamp.slice(0, 11)}"`
    : `日志  该请求无 sid, 按时间 grep "${stamp.slice(0, 11)}" cache.log`);
  if(x.error) out.push(`错误  ${x.error}`);
  return out.join('\n');
}

// 面板常从局域网 http://192.168.x.x 打开, 那不是安全上下文,
// navigator.clipboard 直接是 undefined。不留退役的 execCommand 这条路,
// 这个按钮在真实部署里会 100% 失败 (本机 localhost 测不出来)。
function legacyCopy(text){
  const ta = document.createElement('textarea');
  ta.value = text;
  ta.setAttribute('readonly', '');
  ta.style.cssText = 'position:fixed;top:0;left:-9999px;opacity:0';
  document.body.appendChild(ta);
  let ok = false;
  try{
    ta.select();
    ta.setSelectionRange(0, text.length);
    ok = document.execCommand('copy');
  }catch(e){ ok = false; }
  document.body.removeChild(ta);
  return ok;
}

function copyText(text){
  if(navigator.clipboard && window.isSecureContext){
    return navigator.clipboard.writeText(text)
      .then(()=>true).catch(()=>legacyCopy(text));
  }
  return Promise.resolve(legacyCopy(text));
}

// 按钮本身。重绘时靠 copiedAt 把「刚复制过」的样子贴回去, 所以点完不会
// 因为下一秒的刷新而闪回未复制态。
function cpCell(x){
  const done = copiedAt[x.rid] && Date.now() - copiedAt[x.rid] < 1600;
  return `<button class="cpbtn${done ? ' done' : ''}" type="button"`
    + ` data-copy="${esc(x.rid)}"`
    + ` title="复制这条的排查信息 (时间 / 会话 / token / 成本)"`
    + ` aria-label="复制这条请求的排查信息">${done ? ICON_OK : ICON_COPY}</button>`;
}

// 环比角标。上期没有数据时返回空串, 而不是显示一个假的 0% 或 ∞。
function delta(label, cur, prev){
  if(!prev) return '';
  const d = (cur - prev) / prev * 100;
  const dir = d >= 0 ? 'up' : 'down';
  const a = Math.abs(d);
  const txt = a >= 100 ? Math.round(a) + '%' : a >= 10 ? a.toFixed(0) + '%' : a.toFixed(1) + '%';
  return `<span class="delta ${dir}" title="${label} 较上期 ${d>=0?'+':'-'}${txt}">`
       + `${ARROW}${txt}<span class="dl">${label}</span></span>`;
}

let lastTop = null, modelList = [], busy = false, keyMap = {}, keyMode = 'serial', keyOptSig = '';
// 请求明细分页。PAGE 是每页条数, page 从 0 开始, lastTotal 是上一轮拿到的
// 总条数 —— 用它把 page 夹在合法范围内, 免得筛掉数据后停在空白的末页。
const PAGE = 50;
let page = 0, lastTotal = 0, pendingTick = false;

// 开启下游鉴权后, /api/* 需要凭据。浏览器没法自己加 Authorization 头,
// 所以: 打开面板时可以在 URL 上带 ?key=xxx, 存进 localStorage 后清掉地址栏,
// 之后所有请求自动带上。没带过又被打回 401 时, 提示用户输入。
let ACCESS = (()=>{
  const u = new URL(location.href);
  const k = u.searchParams.get('key');
  if(k){
    localStorage.setItem('proxy_key', k);
    u.searchParams.delete('key');
    history.replaceState(null,'',u.pathname + (u.search||'') + u.hash);
    return k;
  }
  return localStorage.getItem('proxy_key') || '';
})();

let authPrompted = false;
function afetch(url, opt){
  opt = opt || {};
  opt.headers = Object.assign({}, opt.headers,
    ACCESS ? {'Authorization': 'Bearer ' + ACCESS} : {});
  return fetch(url, opt).then(r=>{
    if(r.status === 401){
      ACCESS = ''; localStorage.removeItem('proxy_key');
      if(!authPrompted){
        authPrompted = true;
        const k = prompt('该代理启用了访问鉴权, 请输入访问口令:');
        if(k){ ACCESS = k.trim(); localStorage.setItem('proxy_key', ACCESS);
               authPrompted = false; return afetch(url, opt); }
      }
    }
    return r;
  });
}

function q(){ return {
  hours: $('f-hours').value,
  model: $('f-model').value,
  status: $('f-status').value,
  key: $('f-key').value }; }

// key_id -> 展示名。池里的 key 用它的 label。老库里可能还有 caller_* 行
// (旧版允许客户端自带上游 key 时留下的), 标注成"旧版自带"而不是当成现役 key。
function keyName(kid){
  if(!kid) return '—';
  if(keyMap[kid]) return keyMap[kid];
  if(kid.indexOf('caller_')===0) return '旧版自带';
  return kid;
}

// 上游 key 状态表。状态与用量来自后端: 可用性由错误码判定 (见 KeyPool),
// 用量来自 requests 表按 key_id 聚合 —— 两件事都不在前端猜。
function renderKeys(d){
  keyMode = d.mode || 'serial';
  const ks = d.keys || [];
  keyMap = {};
  ks.forEach(k=>{ keyMap[k.kid] = k.label || k.kid; });

  // 过滤下拉: 只列配置里的 key
  // 选项集合没变就不重建 —— 每秒重建一次会把用户正在操作的 select 关掉。
  const sel = $('f-key'), cur = sel.value;
  const optSig = ks.map(k=>k.kid+':'+(k.label||'')+':'+k.state_label).join('|');
  if(optSig !== keyOptSig){
    keyOptSig = optSig;
    sel.innerHTML = '<option value="">全部 Key</option>'
      + ks.map(k=>`<option value="${esc(k.kid)}">${esc(k.label||k.kid)} · ${esc(k.state_label)}</option>`).join('');
    if(cur && [...sel.options].some(o=>o.value===cur)) sel.value = cur;
  }

  $('h-keys').textContent = !ks.length ? '未配置'
    : `${ks.length} 个 · ${d.available} 可用 · ${keyMode==='serial'?'串行':'负载均衡'}`;

  const tone = st => st==='active' ? 'ok'
    : st==='cooling' ? 'warn'
    : (st==='exhausted'||st==='invalid') ? 'err' : 'off';
  const modeCell = `<span class="pill ${keyMode==='serial'?'n':'s'}">`
    + `${keyMode==='serial'?'串行':'均衡'}</span>`;

  let rows = ks.map(k=>{
    const t = tone(k.state);
    const left = k.retry_in_s ? ` · ${k.retry_in_s}s` : '';
    const err = k.last_error
      ? `<span class="small" title="${esc(k.last_error)}">`
        + `${esc(String(k.last_status||''))} ${esc(k.last_error.slice(0,42))}</span>`
      : '<span class="dim">—</span>';
    const action = k.state === 'disabled'
      ? `<button class="btn" data-kid="${esc(k.kid)}" data-act="enable" type="button">启用</button>`
      : `<button class="btn" data-kid="${esc(k.kid)}" data-act="${k.state==='active'?'disable':'enable'}" type="button">${k.state==='active'?'停用':'启用'}</button>`;
    return `<tr>
      <td class="l"><span class="klabel">${esc(k.label||k.kid)}</span>
        <span class="kmask">${esc(k.masked)}</span></td>
      <td class="l"><span class="pill ${t}">${esc(k.state_label)}${left}</span></td>
      <td class="l">${modeCell}</td>
      <td>${num(k.total)}</td>
      <td class="ok">${num(k.ok)}</td>
      <td class="g">${tok(k.output_tokens, true)}</td>
      <td class="${k.cache_rate>0?'ok':'dim'}">${(k.cache_rate*100).toFixed(1)}%</td>
      <td class="g dim">${k.allowance_usd?money(k.allowance_usd):'—'}</td>
      <td class="l dim">${k.last_ts?new Date(k.last_ts*1000).toLocaleTimeString('zh-CN',{hour12:false}):'—'}</td>
      <td class="l">${err}</td>
      <td>${action}</td>
    </tr>`;
  });
  $('rows-key').innerHTML = rows.length ? rows.join('')
    : '<tr><td colspan="11" class="empty">未配置上游 key，请先在 .env 里设置 UPSTREAM_API_KEYS</td></tr>';
}

// 启用/停用走事件委托 —— 每次 tick 都会重画表格, 直接绑在按钮上会丢。
$('rows-key').addEventListener('click', async ev=>{
  const b = ev.target.closest('button[data-kid]');
  if(!b) return;
  b.disabled = true;
  try{
    await afetch('/api/keys', {method:'POST',
      headers:{'Content-Type':'application/json'},
      body: JSON.stringify({kid: b.dataset.kid, action: b.dataset.act})});
    await tick();
  }catch(e){ b.disabled = false; }
});

async function loadModels(){
  try{
    const ms = await afetch('/api/models').then(r=>r.json());
    modelList = ms;
    const sel = $('f-model');
    const cur = sel.value;
    sel.innerHTML = '<option value="">全部模型</option>' + ms.map(m=>{
      const vis = (m.input_mods||[]).includes('image') ? ' · 视觉' : '';
      return `<option value="${esc(m.id)}">${esc(m.name||m.id)}${vis}</option>`;
    }).join('');
    sel.value = cur;
  }catch(e){}
}

const setDur = (id,v)=>{
  if(v==null || !isFinite(v)){ $(id).innerHTML='<span class="dim">—</span>'; return; }
  const [a,u] = durParts(v);
  $(id).innerHTML = a + (u?`<span class="u">${u}</span>`:'');
};

function fillPeriod(P, key, prevKey, id){
  const p = P[key];
  if(!p) return;
  $('p-'+id+'-req').innerHTML  = num(p.requests);
  $('p-'+id+'-tok').innerHTML  = tok(p.total_tokens, true);
  $('p-'+id+'-cost').innerHTML = p.est_basis==='none'
    ? '<span class="dim">—</span>'
    : money(p.est_cost_usd)+'<span class="u">$</span>';
  const basis = p.est_basis==='allowance' ? '按 Go 额度实际消耗'
              : p.est_basis==='list_cost' ? '按模型牌价估算' : '无费用数据';
  $('p-'+id+'-foot').innerHTML = !p.requests
    ? '<span class="pf-basis">该区间暂无请求</span>'
    : `<span>输入 <b>${num(p.prompt_tokens)}</b></span>` +
      `<span>输出 <b>${num(p.output_tokens)}</b></span>` +
      `<span>命中率 <b>${pct(p.cache_rate)}%</b></span>` +
      `<span class="pf-basis">${basis}${p.cost_coverage<0.999?` (${Math.round(p.cost_coverage*100)}% 请求有费用数据)`:''}</span>`;
  const pv = P[prevKey];
  $('p-'+id+'-delta').innerHTML = pv
    ? delta('请求', p.requests, pv.requests)
      + delta('Token', p.total_tokens, pv.total_tokens)
      + delta('费用', p.est_cost_usd, pv.est_cost_usd)
    : '';
}

async function tick(){
  if(busy) return;          // 上一轮还没回来就跳过, 否则慢请求会把队排爆
  busy = true;
  const {hours,model,status,key} = q();
  // 筛选条件变了(或数据变少了)可能让 page 越界, 先按上一轮的总数夹一下,
  // 否则会停在一页空表上, 看起来像"没数据"。
  const maxPage = Math.max(0, Math.ceil(lastTotal / PAGE) - 1);
  if(page > maxPage) page = maxPage;
  try{
    const qs = `hours=${hours}&model=${encodeURIComponent(model)}`;
    const [s,b,req,k] = await Promise.all([
      afetch('/api/summary?'+qs).then(x=>x.json()),
      afetch('/api/breakdown?hours='+hours).then(x=>x.json()),
      afetch(`/api/requests?limit=${PAGE}&offset=${page*PAGE}&hours=${hours}`
             + `&model=${encodeURIComponent(model)}&status=${status}`
             + `&key=${encodeURIComponent(key)}`)
        .then(async x=>({rows: await x.json(),
                         total: +(x.headers.get('X-Total-Count') || 0)})),
      afetch('/api/keys?hours='+hours).then(x=>x.json())
    ]);
    const r = req.rows || [];
    lastTotal = req.total || 0;
    renderKeys(k);
    $('dot').classList.add('on');
    const POOL = s.pool || {};
    const breaker = POOL.breaker || {};
    const poolChip = POOL.requests ? (
      `<span class="chip" title="连接池: 复用率 / 失败率 / 超时分类 / 熔断状态`
      + (POOL.timeouts ? ` &#10;超时: 建连${POOL.timeouts.connect||0} 首字${POOL.timeouts.ttft||0} 流内${POOL.timeouts.idle||0} 读体${POOL.timeouts.body||0}` : '')
      + `">池 <b>${Math.round((POOL.reuse_rate||0)*100)}%</b> 复用`
      + (POOL.failure_rate ? ` · <b class="err">${Math.round(POOL.failure_rate*100)}%</b> 失败` : '')
      + (breaker.state && breaker.state !== 'closed'
          ? ` · <b class="${breaker.state==='open'?'err':'warn'}">`
            + (breaker.state==='open' ? '熔断中' : '半开') + `</b>` : '')
      + `</span>`
    ) : '';
    $('meta').innerHTML =
      `<span class="chip">成功 <b class="ok">${num(s.ok)}</b></span>`
    + `<span class="chip">失败 <b class="${s.failed?'err':'dim'}">${num(s.failed)}</b></span>`
    + poolChip
    + `<span class="chip">库 <b>${(s.db_bytes/1048576).toFixed(2)}</b> MB</span>`
    + `<span class="chip">累计 <b>${num(s.rows_all_time)}</b> 条</span>`
    + `<span class="chip">${new Date().toLocaleTimeString('zh-CN',{hour12:false})}</span>`;

    // ---- 今日 / 本月 ----
    const P = s.periods || {};
    if(P.today){
      $('p-today-date').textContent = P.today.label + ' · 对比昨日';
      fillPeriod(P, 'today', 'yesterday', 'today');
    }
    if(P.month){
      const parts = String(P.month.label).split('-');
      const yy = Number(parts[0]), mm = Number(parts[1]);
      const dim = (yy && mm) ? new Date(yy, mm, 0).getDate() : 0;
      const elapsed = P.month_elapsed_days || 0;
      $('p-month-date').textContent = `${P.month.label} · 第 ${elapsed}${dim?'/'+dim:''} 天`;
      fillPeriod(P, 'month', 'last_month', 'month');
      if(dim) $('p-month-bar').style.width = Math.min(100, elapsed/dim*100).toFixed(1) + '%';
    }

    // ---- KPI ----
    $('c-total').textContent = num(s.total);
    $('c-active').textContent = num(s.active);
    $('c-img').textContent = num(s.image_count);
    $('c-out').innerHTML = tok(s.output_tokens, true);
    $('c-cached').innerHTML = tok(s.cached_tokens, true);
    $('c-rate').innerHTML = pct(s.cache_rate)+'<span class="u">%</span>';
    $('c-tps').innerHTML = tpsBad(s.speed_tps) ? '<span class="dim">—</span>'
      : `${s.speed_tps.toFixed(1)}<span class="u">t/s</span>`;
    // 主数字是解码速度(模型吐字能力), 副行是端到端速度(含首字, 体感)。
    // 两个都要有, 不然只看到一个数就分不清"慢在首字"还是"慢在吐字"。
    $('c-tps-sub').innerHTML = tpsBad(s.speed_e2e_tps) ? ''
      : `端到端 ${tpsTxt(s.speed_e2e_tps)}<span class="u">t/s</span>`;
    $('c-allow').innerHTML = money(s.allowance_usd)+'<span class="u">$</span>';
    $('c-list').innerHTML  = money(s.list_cost_usd)+'<span class="u">$</span>';
    setDur('c-ttft', s.avg_ttft_ms);
    setDur('c-dur',  s.avg_duration_ms);

    // ---- 逐模型 ----
    $('h-break').textContent = b.length ? b.length + ' 个模型' : '';
    const mb = $('rows-model');
    mb.innerHTML = b.length ? b.map(x=>{
      const rate = x.cache_rate*100;
      const [t1,u1] = durParts(x.avg_ttft_ms);
      const [t2,u2] = durParts(x.avg_duration_ms);
      return `<tr>
        <td class="l">${esc(x.model)}</td>
        <td>${num(x.total)}</td><td class="ok">${num(x.ok)}</td>
        <td class="g ${tpsBad(x.speed_tps)?'dim':'ok'}">${tpsCell(x.speed_tps)}</td>
        <td class="${tpsBad(x.speed_e2e_tps)?'dim':'ok'}">${e2eCell(x.speed_e2e_tps)}</td>
        <td class="g">${tok(x.output_tokens, true)}</td>
        <td class="${x.cached_tokens?'ok':'dim'}">${tok(x.cached_tokens, true)}</td>
        <td class="${rate>0?'ok':'dim'}"><span class="bar"><i style="width:${Math.min(100,rate)}%"></i></span>${rate.toFixed(1)}%</td>
        <td class="dim">${tok(x.prompt_tokens, true)}</td>
        <td class="g dim">${x.allowance_usd?money(x.allowance_usd):'—'}</td>
        <td class="dim">${x.list_cost_usd?money(x.list_cost_usd):'—'}</td>
        <td class="g ${x.image_count?'':'dim'}">${num(x.image_count)}</td>
        <td class="g">${t1}${u1}</td>
        <td>${t2}${u2}</td>
      </tr>`;}).join('') : '<tr><td colspan="14" class="empty">暂无数据</td></tr>';

    // ---- 明细 ----
    // ---- 明细分页 ----
    const pages = Math.max(1, Math.ceil(lastTotal / PAGE));
    $('h-req').textContent = lastTotal
      ? `第 ${page + 1} / ${pages} 页 · 共 ${num(lastTotal)} 条` : '';
    $('pg-prev').disabled = page <= 0;
    $('pg-next').disabled = page >= pages - 1;
    const tb = $('rows');
    if(!r.length){
      tb.innerHTML = '<tr><td colspan="19" class="empty">'
        + (lastTotal ? '本页没有记录' : '暂无记录') + '</td></tr>';
      return;
    }
    // 鼠标按在表上时不重绘这张表: 整块 innerHTML 换掉会让 mousedown 与
    // mouseup 落在不同节点上, 浏览器便在 <tbody> 上派发 click —— 复制按钮
    // 于是"点不动", 而且只在手慢的时候复现。松开 (或 5 秒兜底) 后再正常刷。
    if(pressAt && Date.now() - pressAt < 5000) return;
    rowById = new Map(r.map(x=>[x.rid, x]));
    const isNew = lastTop && r[0] && r[0].rid !== lastTop;
    tb.innerHTML = r.map((x,i)=>{
      const inflight = x.in_flight===1;
      const cls = inflight?'warn':(x.status>=200&&x.status<300?'ok':'err');
      const st = inflight?'···':(x.status??'—');
      const rate = x.cache_rate*100;
      const mm = (x.modalities||'text');
      const multi = mm!=='text';
      // agent / 首轮 / 回退。后两个都不是故障, 但它们让命中率看起来毫无
      // 理由地难看 (首轮必然 cached=0, 回退时 cached 绝对量必然下降),
      // 不标出来就得每次翻日志才知道这是不是真问题。
      const ag = (x.agent||'').toLowerCase();
      const agCls = ag==='subagent'?'sub':(ag==='team'?'team':(ag.indexOf('compact')===0?'cmp':'ag'));
      const agLabel = ag.length>12 ? ag.slice(0,12)+'…' : ag;
      const tags = (ag?`<span class="pill ${agCls}" title="X-Agent-Type: ${esc(x.agent)}">${esc(agLabel)}</span>`:'<span class="dim">—</span>')
        + (x.first_turn?'<span class="pill ft" title="该会话的第一条请求, cached=0 是必然, 不算 miss">首</span>':'')
        + (x.truncated?'<span class="pill bk" title="历史比同会话上一轮短 (回退/截断), 前缀仍然完整">回退</span>':'')
        + (x.compressed?'<span class="pill cp" title="客户端原地压缩: 历史被摘要替换, 同会话前缀被改写。命中部分只到压缩点之前">压缩</span>':'')
        + (x.idle_min>=30?'<span class="pill idl" title="与上一轮相隔 '+x.idle_min+' 分钟, 上游 prompt cache 已过期。内容没变, 重发一次就重新预热">闲 '+(x.idle_min>=60?Math.round(x.idle_min/6)/10+'h':Math.round(x.idle_min)+'m')+'</span>':'');
      return `<tr class="${i===0&&isNew?'flash':''}">
        <td class="l dim">${esc(x.time)}</td>
        <td class="l">${esc(x.model)}</td>
        <td class="l dim" title="${esc(x.key_id||'')}">${esc(keyName(x.key_id))}</td>
        <td class="l"><span class="pill ${x.stream?'s':'n'}">${x.stream?'流式':'普通'}</span>${x.protocol==='responses'?'<span class="pill mm" title="/v1/responses">resp</span>':(x.protocol==='messages'?'<span class="pill mm" title="/v1/messages">msg</span>':'')}</td>
        <td class="l">${tags}</td>
        <td class="${cls}">${st}</td>
        <td class="g ${x.ttft_ms==null?'dim':''}">${x.ttft_ms==null?'—':durParts(x.ttft_ms).join('')}</td>
        <td>${inflight?'<span class="warn">进行中</span>':durParts(x.duration_ms).join('')}</td>
        <td class="${tpsBad(x.speed_tps)?'dim':'ok'}">${inflight?'<span class="dim">…</span>':tpsCell(x.speed_tps)}</td>
        <td class="${tpsBad(x.speed_e2e_tps)?'dim':'ok'}">${inflight?'<span class="dim">…</span>':e2eCell(x.speed_e2e_tps)}</td>
        <td class="g">${x.output_tokens?tok(x.output_tokens,true):'<span class="dim">0</span>'}</td>
        <td class="${x.cached_tokens?'ok':'dim'}">${x.cached_tokens?tok(x.cached_tokens,true):'0'}</td>
        <td class="${rate>0?'ok':'dim'}"><span class="bar"><i style="width:${Math.min(100,rate)}%"></i></span>${rate.toFixed(1)}%</td>
        <td class="dim">${tok(x.prompt_tokens, true)}</td>
        <td class="dim">${tok(x.reasoning_tokens, true)}</td>
        <td class="g ${x.allowance_usd?'':'dim'}">${x.allowance_usd?money(x.allowance_usd):(x.list_cost_usd?money(x.list_cost_usd):'—')}</td>
        <td class="g l">${multi?`<span class="pill mm">${esc(mm)}</span>`:'<span class="dim">text</span>'}</td>
        <td class="l dim">${x.sid?esc(x.sid.slice(4,14)):''}<span class="dim"> / ${x.match_len??0}</span></td>
        <td class="act">${cpCell(x)}</td>
      </tr>`;}).join('');
    if(r[0]) lastTop = r[0].rid;
  }catch(e){
    $('dot').classList.remove('on');
    $('meta').innerHTML = '<span class="chip err">连接中断，重试中…</span>';
  }finally{
    busy = false;
  }
}

/* 复制按钮: 事件委托。行是每秒重绘的, 逐个绑监听会在重绘后全部失效,
   而委托挂在不会换掉的 <tbody> 上。 */
$('rows').addEventListener('click', ev=>{
  const b = ev.target.closest ? ev.target.closest('button[data-copy]') : null;
  if(!b) return;
  const x = rowById.get(b.dataset.copy);
  if(!x) return;
  const text = rowText(x);
  copyText(text).then(ok=>{
    if(!ok){                      // 两条路都被拦 (例如浏览器禁了脚本复制) 时别假装成功
      window.prompt('自动复制被浏览器拦下了, 请手动复制:', text);
      return;
    }
    copiedAt[x.rid] = Date.now();
    b.classList.add('done');
    b.innerHTML = ICON_OK;
    setTimeout(()=>{
      delete copiedAt[x.rid];
      b.classList.remove('done');
      b.innerHTML = ICON_COPY;
    }, 1600);
  });
});
$('rows').addEventListener('pointerdown', ()=>{ pressAt = Date.now(); });
window.addEventListener('pointerup',      ()=>{ pressAt = 0; });
window.addEventListener('pointercancel',  ()=>{ pressAt = 0; });

$('btn-refresh').onclick = () => { page = 0; tick(); };
// 分页: 翻页只改 page。tick 每秒跑一次, 万一这次撞上 busy 被跳过,
// 最多一秒后自动带着新页码刷新, 不需要额外的重试队列。
$('pg-prev').onclick = () => { if(page > 0){ page--; tick(); } };
$('pg-next').onclick = () => {
  const pages = Math.max(1, Math.ceil(lastTotal / PAGE));
  if(page < pages - 1){ page++; tick(); }
};
$('btn-csv').onclick = () => {
  location.href = '/api/export.csv?hours=' + q().hours
    + '&key=' + encodeURIComponent(q().key);
};
$('btn-sync').onclick = async () => {
  const b = $('btn-sync'); const label = b.innerHTML;
  b.innerHTML = '同步中…'; b.disabled = true;
  try{
    const r = await afetch('/api/sync-models',{method:'POST'}).then(x=>x.json());
    b.innerHTML = r.ok ? `已同步 ${r.count}` : '同步失败';
    await loadModels();
  }catch(e){ b.innerHTML = '同步失败'; }
  setTimeout(()=>{ b.innerHTML = label; b.disabled = false; }, 1500);
};

// 筛选条件一改就回到第 1 页: 否则在新条件下还停在旧页码上, 十有八九是空表
['f-hours','f-model','f-status','f-key'].forEach(id=>{
  $(id).addEventListener('change', ()=>{ page = 0; tick(); });
});

// 标签页不可见时不轮询 —— 后台标签每秒烧三次查询没有意义
loadModels().then(tick);
setInterval(()=>{ if(!document.hidden) tick(); }, 1000);
document.addEventListener('visibilitychange', ()=>{ if(!document.hidden) tick(); });
</script>
</body></html>"""


# ================================================================ HTTP

class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    # 上游 key 池。单 key 配置时池里也只有一个元素, 行为与旧版一致。
    key_pool: KeyPool | None = None
    # 下游鉴权白名单。空 = 不启用 (默认), 保持老行为。
    access_keys: list = []
    registry: SessionRegistry | None = None
    store: Store | None = None
    catalog: ModelCatalog | None = None
    cache_diag: CacheDiag | None = None
    # 协议 -> (连接池, path)。path 为 None 表示"用池自己的 path"。
    # 额外端点默认与 chat 同主机 (只换 path), 因此共用一个连接池;
    # 只有主机真的不同才会各自开池。
    pool = None
    route = {}
    # 模型目录端点 (/v1/models) 的熔断器。它不走连接池(一次 GET 用完即关),
    # 但同样要受"上游整体挂了就快速失败"的保护。与 chat 同主机时直接指向
    # 池里那个 breaker, 所以面板上看到的是同一份状态。
    models_breaker = None
    debug = False

    def log_message(self, fmt, *a):
        if self.debug:
            sys.stderr.write("[proxy] " + (fmt % a) + "\n")

    def handle(self):
        """吞掉客户端断连。

        基类 handle() 会让 ConnectionResetError 冒到 socketserver,
        每个断连打印 ~15 行 traceback。客户端取消请求、超时、流式读到一半
        关页面都会触发, 并发下 stderr 会被刷屏, 且格式化本身要耗 CPU。
        这里静默忽略 —— 断连是正常现象, 不是错误。
        """
        try:
            super().handle()
        except (ConnectionResetError, ConnectionAbortedError,
                BrokenPipeError, TimeoutError, socket.timeout):
            pass
        except Exception as e:
            if self.debug:
                sys.stderr.write(f"[proxy] handler 异常: {e!r}\n")

    def _log_diag(self, diag, usage: dict, ttft, dur, status: int,
                  timing: dict | None = None, rid: str = ""):
        """缓存诊断落日志。格式一行一条, 便于 grep 与事后统计。

        每行都带 verdict 标签, 直接回答"这轮为什么没命中":
          [CACHE] ok      sid=.. hit=92% prompt=1394 cached=1280 | cached 增长
          [CACHE] MISS!   sid=.. hit=0%  prompt=2399 cached=0    | 缓存从有到无
          [CACHE] back    sid=.. hit=58% prompt=66183 cached=38272 | 会话回退
                          ^ 历史变短, 但前缀是完整的 —— 不是故障, 也不算 MISS
                          ^ 分叉@0 role=system '当前时间: 19:16…'

        timing 只在 debug 模式下用到, 输出逐阶段耗时; prod 模式下这一整段
        都不产生输出 (由 _emit 的 level 过滤掉)。
        """
        if timing:
            self._log_timing(rid, usage, ttft, dur, timing)
        if diag is None or self.cache_diag is None:
            return
        try:
            d = self.cache_diag.record(diag, usage, ttft, dur)
        except Exception:
            return
        hit = d["hit"]
        v = d["verdict"]
        # 分级: 只有"本该命中却没命中"才算故障。
        # 首轮和短 prompt 的 miss 是物理规律, 不是 bug —— 曾经它们
        # 也被打成 MISS! 加双重告警, 导致真故障被自己的噪音淹没。
        if d.get("truncated"):
            # 回退/截断既不是故障, 也不是"首轮", 单独一个 tag 便于统计。
            severity = "back"
        elif d.get("compressed"):
            # 客户端原地压缩: 内容真的变了, 谁也救不了 —— 但也不是 bug。
            # 单独一类, 否则每次压缩都制造一条 MISS! 把真故障淹掉。
            severity = "compress"
        elif d.get("idle"):
            # 空闲过期: 内容没变, 是上游把它们丢了。既不是 bug 也不是
            # 客户端的错, 单独一个 tag 才能在统计里一眼看出来。
            severity = "idle"
        elif "破坏" in v or "下降" in v or "前缀被改写" in v:
            severity = "alert"
        elif d["first_turn"] or d["prompt"] <= 1024:
            severity = "info"
        elif d["cached"] == 0:
            severity = "warn"          # 持续 miss, 值得看但不一定是 bug
        else:
            severity = "ok"
        tag = {"alert": "MISS!", "back": "back", "compress": "compact",
               "idle": "idle", "info": "init", "warn": "MISS!", "ok": "ok"}[severity]
        line = (f"[CACHE] {tag:<5} sid={d['sid'][:16]} "
                f"hit={hit*100:5.1f}% prompt={d['prompt']:<6} "
                f"cached={d['cached']:<6} msgs={d['msgs']}"
                f"({d.get('prev_msgs') if d.get('prev_msgs') is not None else '-'}) ")
        if d.get("diverge_at") is not None:
            line += f"分叉@{d['diverge_at']} {d['diverge_text']} "
        elif d.get("diverge_reason"):
            line += f"{d['diverge_reason']} "
        if d.get("sid_changed"):
            line += "[sid已变] "
        # 结论行一律输出 (prod 也要): 这是复盘缓存的最低成本信息。
        self._emit(line + f"| {v}")
        # 只有确认是缓存被破坏时才额外打醒目告警。
        if severity == "alert":
            prev_c = d.get("prev_cached")
            # "全额计费" 只在 cached 真的是 0 时成立。实测 12-12 22:11 一条
            # 原地压缩后的请求被打了"全额计费", 而它实际命中 33,536 token
            # (压缩点之前的系统提示), 只付了 85% —— 数字这么具体的假话,
            # 比不报还误导人。
            if d["cached"] > 0:
                lost = max(0, d["prompt"] - d["cached"])
                self._emit(f"[CACHE] !!!! sid={d['sid'][:16]} 前缀部分失效 -> "
                           f"重算 {lost} token (命中 {d['cached']}, "
                           f"prompt={d['prompt']} 上轮={prev_c})")
            else:
                self._emit(f"[CACHE] !!!! sid={d['sid'][:16]} 前缀失效 -> 本轮全额计费 "
                           f"(prompt={d['prompt']} cached={d['cached']} "
                           f"上轮={prev_c})")
            if d.get("diverge_text"):
                self._emit(f"[CACHE] !!!! 分叉位置: 第 {d['diverge_at']} 条消息 "
                           f"{d['diverge_text']}")
                if d["diverge_at"] == 0:
                    self._emit("[CACHE] !!!! 首条即分叉: 整条前缀作废, "
                               "这是最坏情况")

    def _log_timing(self, rid: str, usage: dict, ttft, dur, t: dict):
        """debug 专用: 一个请求的耗时分解。

        为什么要分段而不是只报总时长:
            总时长 8 秒可能是上游慢, 也可能是我们序列化了 3MB 的图片,
            还可能是连接池没命中每次都在做 TLS 握手。三者修法完全不同,
            只报总数等于没报。

        各段含义 (依次累加, prep 之后是上游):
            prep   读请求体 + JSON 解析 + 会话识别 + 缓存诊断比对 + 序列化
            acq    从连接池取连接 (复用则接近 0, 新建含 TLS 握手)
            hdr    prep 结束 -> 上游响应头到达, 含排队与上游 prefill
            ttft   prep 结束 -> 第一个有内容的 token (流式; 非流式等于 hdr)
            gen    ttft -> 流结束 (纯解码时间)
            send   我们写回客户端的时间 (流式下与 gen 重叠, 取本次读循环)

        decode 前面的 `~` 表示非流式: 那种情况下拿不到真实首字时刻,
        只能用总耗时近似, 数值会偏低 (含上游排队)。
        """
        u = usage or {}
        pt = u.get("prompt_tokens") or 0
        # 注意字段名: 内部统一用 output_tokens (见 _usage_from_obj),
        # 不是上游原始 JSON 里的 completion_tokens。
        ct = u.get("output_tokens") or 0
        cached = u.get("cached_tokens") or 0
        gen = t.get("gen_ms")
        # 非流式没有逐字输出, 无法把首字与生成拆开 (gen_ms 就是 undefined)。
        # 用总耗时近似, 并在标签上写明, 避免把端到端吞吐当成纯解码速度。
        approx = ""
        if not gen or gen <= 0:
            gen = dur
            approx = "~"
        # 解码速度: 只算纯生成阶段, 否则首字延迟会拉低这个数字,
        # 让人误判上游吞吐。
        tps = (ct / (gen / 1000.0)) if (gen and gen > 0 and ct) else 0.0
        self._emit(
            f"[TIME] {rid} "
            f"prep={t.get('prep_ms', 0):.1f} "
            f"acq={t.get('acq_ms', 0):.1f} "
            f"hdr={t.get('hdr_ms', 0):.1f} "
            f"ttft={(ttft if ttft is not None else -1):.1f} "
            f"gen={(gen if gen is not None else -1):.1f} "
            f"total={dur:.1f}ms "
            f"| in={pt} cached={cached} out={ct} "
            f"decode={approx}{tps:.1f}tok/s", level="debug")

    def _emit(self, line: str, level: str = "info"):
        """按级别输出日志。

        两种模式:
          prod (默认) —— 只留精炼日志: 每轮一行 [CACHE] 结论, 加上
                        告警和错误。够复盘"哪轮缓存掉了", 不占空间。
          debug       —— 加上逐请求的耗时分解 (排队/连接/首字/生成/下发)
                        与上游状态, 用来定位"慢在哪一段"。

        级别含义:
          info  prod 也输出 —— 请求级结论、启动/退出
          debug 仅 debug 输出 —— 逐阶段耗时、连接复用细节
          warn  两种模式都输出 —— 值得看一眼但不一定是 bug
          error 两种模式都输出 —— 失败

        ERROR 无论什么模式都落盘: 排障时最需要的信息恰恰不能因为
        "生产模式要精简"而被丢掉。
        """
        if level == "debug" and not self.debug:
            return
        f = getattr(self, "log_file", None)
        # 同一把锁保证一行不被另一个线程的行切开 —— 并发流式请求下
        # 没有锁的话日志会出现半行拼接, 事后根本没法读。
        with _LOG_LOCK:
            if f is not None:
                try:
                    f.write(f"{time.strftime('%m-%d %H:%M:%S')} {line}")
                except Exception:
                    pass
            # 控制台: 生产模式下 debug 行已被上面的 return 挡掉
            try:
                sys.stdout.write(line + "\n")
                sys.stdout.flush()
            except Exception:
                pass

    def _send(self, code: int, body: bytes, ctype: str, extra: dict | None = None):
        self.send_response(code)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Cache-Control", "no-store")
        for k, v in (extra or {}).items():
            self.send_header(k, v)
        self.end_headers()
        self.wfile.write(body)

    def _json(self, code: int, payload, headers: dict = None):
        body = payload if isinstance(payload, bytes) else json.dumps(
            payload, ensure_ascii=False).encode()
        self._send(code, body, "application/json; charset=utf-8", headers)

    def _err(self, code: int, msg: str, typ: str = "proxy_error"):
        self._json(code, {"error": {"type": typ, "message": msg}})

    # -- 鉴权入口 -------------------------------------------------
    def _downstream_gate(self) -> tuple[str, str]:
        """过访问鉴权。返回 (错误, caller)。

        两个概念现在只剩一个: `Authorization` **只表示访问口令**
        (PROXY_ACCESS_KEYS 白名单), 上游 key 永远来自服务端 key 池。
        客户端不能自带上游 key —— 见文件上方那段说明。

        未启用鉴权时 Authorization 不参与任何判断, 也绝不转发: 本地单机
        工具默认就不需要口令, 但也不能把客户端随手填的值当成上游 key。
        """
        auth = self.headers.get("Authorization", "")
        if not self.access_keys:
            return "", "default"
        err = check_downstream_auth(auth, self.access_keys)
        if err:
            return err, "anonymous"
        # 口令本身做哈希当 caller: 多人共用时仍能分账, 但库里没有明文。
        # 先剥掉 "Bearer ": 同一个口令带不带前缀应该算同一个人。
        token = (auth or "").strip()
        if token.lower().startswith("bearer "):
            token = token[7:].strip()
        return "", _caller_of(token)

    def _note_auth_fail(self, aerr: str):
        """鉴权失败留一行日志。

        以前这里是完全静默的: 客户端拿错口令时, 服务端既没有访问日志也没有
        告警, 排查只能从"客户端报 401"反推 —— 换上游后第一次踩到的就是这种
        情况, 花了很久才确认不是上游限流。只记来源 IP 与路径, 口令永远不落日志。
        """
        ip = self.client_address[0] if self.client_address else "?"
        self._emit(f"[AUTH] 401 {self.command} {self.path.split('?', 1)[0]} "
                   f"from {ip}: {aerr}", level="warn")

    def _auth_fail(self, aerr: str):
        """拒绝一次鉴权失败: 留日志 + 回 401, 两件事必须成对出现。"""
        self._note_auth_fail(aerr)
        self._err(401, aerr, "authentication_error")

    def _acquire_upstream(self, sid: str) -> tuple[str, str, str, str, object, int]:
        """为这次请求从服务端池里选定上游 key。

        返回 (key, key_id, caller, 错误, KeyEntry|None, http_status)。
        池空时返回 503 而不是 401 —— 这是服务端没配置, 不是客户端的问题。
        """
        gerr, caller = self._downstream_gate()
        if gerr:
            # 走到这里说明是"口令不对", 不是"池子空" —— 值得留痕
            self._note_auth_fail(gerr)
            return "", "", "anonymous", gerr, None, 401

        pool = self.key_pool
        if pool is None or not len(pool):
            return "", "", caller, (
                "server has no upstream key configured: set UPSTREAM_API_KEYS "
                "(or UPSTREAM_API_KEY / OPENCODE_API_KEYS) in .env"), None, 503
        entry = pool.pick(sid)
        if entry is None:
            return "", "", caller, pool.exhausted_message(), None, 503
        return entry.key, entry.kid, caller, "", entry, 0

    def _count_tokens(self):
        """POST /v1/messages/count_tokens: 原样转发, 不记账。

        Claude Code 每轮都会先问一次上下文长度再决定要不要压缩。它走的是
        Anthropic 的 /messages/count_tokens, 与 messages 同一个上游、同一
        套 key。这里只做透明转发: 记进 requests 表会让面板多出一堆
        prompt=0 的行, 把速度和命中率的统计口径搅乱。
        """
        try:
            length = int(self.headers.get("Content-Length") or 0)
            raw = self.rfile.read(length) if length else b""
            body = json.loads(raw or b"{}")
        except Exception as e:
            self._err(400, f"invalid json: {e}", "invalid_request_error")
            return
        if not isinstance(body, dict):
            self._err(400, "body must be a JSON object", "invalid_request_error")
            return
        body.pop("session_id", None)
        body.pop("session", None)

        sid, _ = self.registry.resolve(
            self.registry.build_sig(_messages_view(body)),
            str(body.get("model") or ""),
            _affinity(self.headers))
        (up_key, _kid, _caller, key_err, _entry,
         key_status) = self._acquire_upstream(sid)
        if not up_key:
            self._err(key_status or 401, key_err,
                      "authentication_error" if key_status == 401
                      else "no_key_available")
            return

        pool, base = self.route.get(PROTO_MESSAGES) or (self.pool, None)
        target = (base or pool.path).rstrip("/") + "/count_tokens"
        # 熔断同样作用于数 token —— 它和 messages 打同一台上游, 上游挂了
        # 没必要还去敲一次。
        allowed, wait_s = pool.breaker.allow()
        if not allowed:
            self._err(503, "upstream circuit open: %s:%s, retry in %ds"
                      % (pool.host, pool.port, int(max(1, round(wait_s)))),
                      "upstream_unavailable")
            return
        headers = {
            "Authorization": f"Bearer {up_key}",
            "Content-Type": "application/json",
            "Accept": "application/json",
            "Accept-Encoding": "identity",
            "User-Agent": UA,
        }
        if SEND_SESSION_HEADER:
            headers["x-opencode-session"] = sid
        payload = json.dumps(body, ensure_ascii=False).encode("utf-8")
        resp, conn, _acq, _reused, err = self._send_upstream(
            payload, headers, pool, target)
        if resp is None:
            timed_out = isinstance(err, _TIMEOUT_ERRORS)
            stage = getattr(err, "kind", "") or "connect"
            pool.note_failure()
            self._err(504 if timed_out else 502,
                      (f"upstream {stage} timeout: {err}" if timed_out
                       else f"upstream unreachable: {err}"),
                      "upstream_timeout" if timed_out else "upstream_error")
            return
        # 读到一半失败时连接状态不确定, 只在这条路径完整走完后才复用。
        ok_reuse = False
        try:
            status = resp.status
            ctype = resp.headers.get("Content-Type", "application/json")
            data = resp.read()
            ok_reuse = _reusable(resp)
        finally:
            pool.release(conn, ok=ok_reuse)
        # 能拿到响应头就说明上游可达; 只有网关级错误才算失败。
        if status in (502, 503, 504):
            pool.note_failure()
        else:
            pool.note_success()
        self._send(status, data, ctype or "application/json")

    def _key_panel(self, hours: float) -> dict:
        """key 状态 + 用量, 面板 /api/keys 的数据源。

        只统计池里的 key。老库里可能残留 `caller_*` 行 (旧版允许客户端
        自带上游 key 时留下的), 它们不属于任何池 key, 不会出现在这里。
        """
        pool = self.key_pool
        if pool is None:
            return {"mode": "serial", "count": 0, "available": 0, "keys": []}
        stats = {r["key_id"]: r for r in self.store.key_stats(hours)}
        keys = pool.snapshot()
        for k in keys:
            s = stats.get(k["kid"]) or {}
            k["total"] = s.get("total", 0)
            k["ok"] = s.get("ok", 0)
            k["output_tokens"] = s.get("output_tokens", 0)
            k["cache_rate"] = s.get("cache_rate", 0.0)
            k["allowance_usd"] = s.get("allowance_usd", 0.0)
            k["last_ts"] = s.get("last_ts")
        return {"mode": pool.mode,
                "count": len(keys),
                "available": sum(1 for k in keys if k["available"]),
                "keys": keys}

    @staticmethod
    def _qs(path: str) -> dict:
        if "?" not in path:
            return {}
        from urllib.parse import parse_qs
        return {k: v[0] for k, v in parse_qs(path.split("?", 1)[1]).items()}

    def _f(self, qs, k, d, cast=float):
        try:
            return cast(qs.get(k, d))
        except (TypeError, ValueError):
            return d

    # -- GET ------------------------------------------------------
    def do_GET(self):
        """所有 GET 的兜底入口。

        为什么要包一层 try/except 而不是让异常自己冒出去:
            未捕获的异常会让 BaseHTTPRequestHandler 直接断开连接 ——
            浏览器只看到 net::ERR_EMPTY_RESPONSE, 面板显示"连接中断",
            而服务端连一行日志都没有。曾经 store.requests() 在一次重构
            里被删掉, 就是靠"面板空白 + 控制台无输出"暴露的, 排查成本
            极高。现在任何未预期的异常都会: 记一行 ERROR (prod 也记),
            并返回一个 JSON 500, 让客户端至少能读到原因。
        """
        try:
            self._do_GET()
        except (BrokenPipeError, ConnectionResetError):
            # 客户端提前关了页面/取消了请求, 不是服务端的问题。
            raise
        except Exception as e:                       # noqa: BLE001
            self._internal_error(e)

    def _internal_error(self, e):
        """把一个未预期的异常变成可读的 500, 并留下日志。

        只在响应还没开始写的时候能生效 (send_response 之后就没法改
        状态码了), 所以这里再兜一层: 写不出去就只记日志。
        """
        import traceback
        detail = "".join(traceback.format_exception_only(type(e), e)).strip()
        self._emit(f"[ERR ] {self.command} {self.path.split('?', 1)[0]} "
                   f"-> {detail}", level="error")
        try:
            sys.stderr.write(traceback.format_exc())
        except Exception:
            pass
        try:
            self._err(500, f"internal error: {detail}", "server_error")
        except Exception:
            pass

    def _do_GET(self):
        path = self.path.split("?", 1)[0]
        qs = self._qs(self.path)

        # /api/* 受访问鉴权保护。/ 和 /index.html 放行 —— 那只是静态页面,
        # 不含数据; 如果连页面都 401, 浏览器就没有机会弹出输入口令的框了。
        # /health 也不保护: 它是存活探针, 反代和监控要能直接打。
        if path.startswith("/api/") and self.access_keys:
            aerr = check_downstream_auth(
                self.headers.get("Authorization", ""), self.access_keys)
            if aerr:
                self._auth_fail(aerr)
                return

        if path in ("/", "/index.html"):
            self._send(200, DASHBOARD.encode(), "text/html; charset=utf-8")
            return

        if path == "/api/summary":
            s = self.store.summary(self._f(qs, "hours", 24), qs.get("model", ""))
            s.update(self.registry.stats() if self.registry else {})
            # 连接池指标: 复用率、失败率、超时分类、熔断状态。放在这里
            # 而不是新开接口, 面板本来就每几秒拉一次 summary。
            s["pool"] = self.pool.stats() if self.pool else {}
            self._json(200, s)
            return

        if path == "/api/breakdown":
            self._json(200, self.store.breakdown(self._f(qs, "hours", 24)))
            return

        if path == "/api/callers":
            self._json(200, self.store.callers(self._f(qs, "hours", 24)))
            return

        if path == "/api/cache-report":
            rep = self.cache_diag.report() if self.cache_diag else {"total": 0}
            rep["recent"] = (self.cache_diag.events[-40:]
                             if self.cache_diag else [])
            self._json(200, rep)
            return

        if path == "/api/periods":
            self._json(200, self.store.periods(qs.get("model", "")))
            return

        if path == "/api/requests":
            # 分页: limit + offset, 时间范围也在这里生效。总数走响应头
            # X-Total-Count —— 不改"返回一个数组"的老契约, 外部脚本和
            # 老版面板都不会被破坏。
            limit = self._f(qs, "limit", 200, int)
            offset = self._f(qs, "offset", 0, int)
            hours = self._f(qs, "hours", 0, float)
            model = qs.get("model", "")
            status = qs.get("status", "")
            key_id = qs.get("key", "")
            rows = self.store.requests(
                limit, model, status, key_id, hours, offset)
            total = self.store.count_requests(model, status, key_id, hours)
            self._json(200, rows, {"X-Total-Count": str(total)})
            return

        if path == "/api/keys":
            self._json(200, self._key_panel(self._f(qs, "hours", 24)))
            return

        if path == "/api/models":
            self._json(200, self.store.models())
            return

        if path == "/api/export.csv":
            data = self.store.export_csv(self._f(qs, "hours", 24), qs.get("key", ""))
            name = time.strftime("opencode-%Y%m%d-%H%M%S.csv")
            self._send(200, data, "text/csv; charset=utf-8",
                       {"Content-Disposition": f'attachment; filename="{name}"'})
            return

        if path == "/health":
            self._json(200, {"ok": True,
                             "sessions": self.registry.size() if self.registry else 0,
                             "pool": self.pool.stats() if self.pool else {},
                             "db": self.store.path if self.store else ""})
            return

        if path.startswith("/v1/models"):
            # 先过访问鉴权。口令错就直接 401 —— 否则未授权的人虽然拿不到
            # 上游数据, 却能读走本地缓存的模型目录, 等于泄露了一份账户信息。
            if self.access_keys:
                aerr = check_downstream_auth(
                    self.headers.get("Authorization", ""), self.access_keys)
                if aerr:
                    self._auth_fail(aerr)
                    return
            # 鉴权通过后再谈上游 key。池子空 (或瞬时全部冷却) 时退化为本地
            # 缓存目录: 列模型不花钱, 没必要因为上游不可用就连模型列表都拿不到。
            # 真正花钱的 /v1/chat/completions 才会明确返回 503。
            #
            # 熔断打开时同样直接回缓存, 不去撞上游: 上游挂了的话, 每个模型
            # 列表请求都等满一次 connect/ttft 超时才回退, 客户端列表页会卡住,
            # 而我们本来就有缓存可用。冷却到期后的第一个请求会放行做探测。
            mb = self.models_breaker
            allowed, _wait_s = mb.allow() if mb is not None else (True, 0.0)
            mk = ""
            if allowed:
                mk, _kid, _caller, _err, _entry, _code = self._acquire_upstream("")
            if mk:
                try:
                    data = _fetch_upstream_json(UPSTREAM_MODELS, mk)
                    self.store.upsert_models(json.loads(data).get("data") or [])
                    if mb is not None:
                        mb.record_success()
                    self._json(200, data)
                    return
                except _UpstreamHTTPError as e:
                    # 口径和 POST 路径一致: 5xx 说明这台上游现在不行, 计入
                    # 熔断; 4xx (含 key 无效/限流) 说明它活着、能回话, 反而
                    # 要重置连续失败, 否则一个 4xx 夹在几次抖动之间就会误开。
                    if mb is not None:
                        if e.status in (502, 503, 504):
                            mb.record_failure()
                        else:
                            mb.record_success()
                except Exception:
                    # 连不上 / 超时 / 返回的不是 JSON -> 上游确实不健康
                    if mb is not None:
                        mb.record_failure()
            cached = self.store.models()
            self._json(200, {"object": "list", "data": cached})
            return

        self._err(404, "not found")

    # -- POST -----------------------------------------------------
    def do_POST(self):
        """所有 POST 的兜底入口。理由同 do_GET。"""
        try:
            self._do_POST()
        except (BrokenPipeError, ConnectionResetError):
            raise
        except Exception as e:                       # noqa: BLE001
            self._internal_error(e)

    def _send_upstream(self, payload: bytes, headers: dict, pool=None,
                       path=None):
        """发一次 POST 到上游。返回 (resp, conn, acq_ms, was_reused, err)。

        超时按阶段切换, 不再是一个 600s 的粗暴上限:
          请求前     -> UPSTREAM_TIMEOUT_CONNECT  (建连 + 代理握手 + TLS)
          请求/等头  -> UPSTREAM_TIMEOUT_TTFT     (上游"想清楚"的时间)
          拿到头之后 -> 由调用方切: 非流式读 body / 流式逐块 idle
        弱网下卡住时能在可解释的时间点失败, 而不是拖十分钟。

        只重试"确定请求体没送达"的失败 —— 详见 _do_POST 里那段说明。
        resp 为 None 表示这一轮彻底失败, err 是原因 (可能是 _UpstreamTimeout)。

        pool 默认是 chat 端点那个。响应协议走同一个上游主机时复用同一个
        连接池 (连接只认 host:port, 不认 path), 只有主机真的不同才会传进来
        另一个池。
        """
        pool = pool or self.pool
        conn = resp = None
        last_err = None
        acq_ms = 0.0
        was_reused = False
        for attempt in (0, 1):
            if attempt:
                pool.note_retry()
            pool.note_request()
            t_acq = time.perf_counter()
            c = pool.acquire()
            acq_ms = (time.perf_counter() - t_acq) * 1000
            # 本次拿到的到底是复用的连接还是新建的 —— 累计计数器回答不了
            # 这个问题, 而"每次都新建"正是 TLS 握手 370ms 的来源。
            was_reused = getattr(c, "_from_pool", False)
            sent = False
            stage = "connect"
            try:
                # 自己先 connect: 这样建连超时和首字超时能分开。交给
                # request() 内部去连的话, 两段会共用同一个 timeout,
                # 建连一旦慢就发现不了是被 DNS 还是被上游首字拖住的。
                if c.sock is None:
                    c.connect()
                stage = "ttft"
                if c.sock is not None:
                    c.sock.settimeout(UPSTREAM_TIMEOUT_TTFT)
                c.request("POST", path or pool.path, body=payload,
                          headers=headers)
                sent = True          # 请求已写出, 此后失败一律不重试
                resp = c.getresponse()
                conn = c
                return resp, conn, acq_ms, was_reused, None
            except (http.client.RemoteDisconnected,
                    http.client.BadStatusLine) as e:
                # 请求可能已送达并计费, 重试会二次扣费 -> 不重试。
                # 顺序要紧: RemoteDisconnected 同时继承 ConnectionResetError,
                # 放在下面那一条分支之后会被它先捕获, 这个分支就成了死代码。
                pool.release(c, ok=False)
                last_err = e
                break
            except _TIMEOUT_ERRORS as e:
                pool.release(c, ok=False)
                pool.note_timeout(stage)
                last_err = _UpstreamTimeout(stage, str(e) or "timed out")
                break
            except (BrokenPipeError, ConnectionResetError,
                    ConnectionAbortedError) as e:
                pool.release(c, ok=False)
                last_err = e
                if sent or attempt == 1:
                    break
            except Exception as e:
                pool.release(c, ok=False)
                last_err = e
                break
        return None, None, acq_ms, was_reused, last_err

    def _do_POST(self):
        path = self.path.split("?", 1)[0]

        # /api/* 与 GET 侧同样受访问鉴权保护。这个分支必须放在
        # sync-models 之前 —— 否则未授权的人也能触发一次上游同步,
        # 既泄露账户信息, 又消耗额度。
        if path.startswith("/api/") and self.access_keys:
            aerr = check_downstream_auth(
                self.headers.get("Authorization", ""), self.access_keys)
            if aerr:
                self._auth_fail(aerr)
                return

        if path == "/api/keys":
            # 只接受 application/json: 这是一个改状态的口子 (启用/停用 key)。
            # 浏览器里对被访问的 127.0.0.1 发 application/json 会先发 CORS
            # 预检, 而本代理不返回 CORS 头, 预检必失败 —— 等于挡住第三方页面
            # 顺手把它关掉。text/plain 的"简单请求"过不了这道检查。
            ctype = (self.headers.get("Content-Type") or "").split(";")[0].strip().lower()
            if ctype != "application/json":
                self._err(415, "POST /api/keys requires Content-Type: application/json",
                          "invalid_request_error")
                return
            try:
                length = int(self.headers.get("Content-Length") or 0)
                body = json.loads(self.rfile.read(length) or b"{}")
            except Exception as e:
                self._err(400, f"invalid json: {e}", "invalid_request_error")
                return
            if not isinstance(body, dict):
                self._err(400, "body must be a JSON object", "invalid_request_error")
                return
            if self.key_pool is None:
                self._err(400, "no key pool configured", "invalid_request_error")
                return
            kid = str(body.get("kid") or "")
            action = str(body.get("action") or "")
            e = self.key_pool.set_state(kid, action)
            if e is None:
                self._err(404, f"unknown key or action: {kid!r} / {action!r}")
                return
            self._json(200, {"ok": True, "key": e.dump()})
            return

        if path == "/api/sync-models":
            n = self.catalog.sync()
            self._json(200, {"ok": n > 0, "count": n, "error": self.catalog.last_error})
            return

        # Anthropic 客户端 (Claude Code 每轮都调) 会先问一次上下文长度。
        # 它不是生成、不计费、也没有 usage 结算, 单独转发、不记账 —— 否则
        # 面板会被一堆 prompt=0 的行污染, 速度和命中率的统计口径全乱。
        if path in COUNT_TOKENS_ENDPOINTS:
            self._count_tokens()
            return

        proto = ENDPOINTS.get(path)
        if proto is None:
            self._err(404, "not found")
            return

        try:
            length = int(self.headers.get("Content-Length") or 0)
            raw = self.rfile.read(length) if length else b""
            body = json.loads(raw or b"{}")
        except Exception as e:
            self._err(400, f"invalid json: {e}", "invalid_request_error")
            return
        if not isinstance(body, dict):
            self._err(400, "body must be a JSON object", "invalid_request_error")
            return

        # 计时: t_prep 覆盖"收到请求 -> 准备发往上游"这一段 (读体 + 解析 +
        # 会话识别 + 诊断比对 + 序列化)。它和上游耗时是两回事 —— 排查慢
        # 请求时, 先要区分"慢在我们自己"还是"慢在上游"。debug 模式下
        # 会把它拆开打到日志里。
        t_start = time.perf_counter()
        t_after_parse = t_start

        override = body.pop("session_id", None) or body.pop("session", None)
        stream = bool(body.get("stream"))
        model = str(body.get("model") or "")
        # 三套协议共用下面所有逻辑 (会话识别 / 缓存诊断 / 模态统计 / 记账),
        # 差异只在这一行: responses 用 input[], messages 用 Anthropic 的
        # content block[], 都把它们的投影成 chat 形状。投影是确定性的,
        # 所以同一段历史两轮之间指纹稳定。
        if proto == PROTO_CHAT:
            view = body.get("messages")
        elif proto == PROTO_RESPONSES:
            view = _responses_view(body)
        else:
            view = _messages_view(body)
        mod = _scan_modalities(view)

        if isinstance(override, str) and override.strip():
            sid, mlen = override.strip(), -1
            sig = ()
        else:
            sig = self.registry.build_sig(view)
            # 客户端声明的会话归属: ConvRegistry 用它定键 (纯函数, 重启/
            # 改写都不换命名空间); 其余模式忽略它, 行为与改动前一致。
            sid, mlen = self.registry.resolve(sig, model, _affinity(self.headers))

        # 凭据: 先过访问鉴权, 再决定用哪个上游 key。
        # 必须放在会话 id 之后 —— 负载均衡模式按会话做粘性映射, 挑 key
        # 需要 sid。每个请求独立选, 不放全局状态, 否则并发时 A 的 key
        # 会被 B 用掉。
        up_key, key_id, caller, key_err, key_entry, key_status = \
            self._acquire_upstream(sid)
        if not up_key:
            self._err(key_status or 401, key_err,
                      "authentication_error" if key_status == 401 else "no_key_available")
            return

        # 缓存诊断: 与同会话上一轮比对, 找出前缀在哪一条分叉。
        # 只在能看到完整消息时有效 (override 模式没有 sig, 跳过)。
        # 关键: 这里传的是**原始字节指纹** (strip=False), 不是会话指纹。
        # 会话指纹会把时间戳归一化掉, 恰好掩盖"因为时间变了所以上游 miss"
        # 这个最常见的缓存破坏原因。
        diag = None
        if sig and self.cache_diag is not None:
            try:
                diag = self.cache_diag.compare(
                    sid, self.cache_diag.raw_sig(view), view, model)
            except Exception as e:
                if self.debug:
                    sys.stderr.write(f"[proxy] 诊断异常: {e!r}\n")

        # 流式必须显式要 usage, 否则拿不到 token / 缓存数据。
        # 只有 chat 协议有这个字段; responses 的用量默认就在终止事件里,
        # 塞进去会被上游以"未知参数"拒绝。
        if stream and proto == PROTO_CHAT:
            so = body.get("stream_options")
            if not isinstance(so, dict):
                so = {}
            so["include_usage"] = True
            body["stream_options"] = so

        rid = uuid.uuid4().hex[:10]
        # 面板上的三个分类标签。口径都是为了拆账"这笔钱花在哪":
        #   agent    —— 客户端声明的形态 (main / subagent / team / compacting)
        #   first    —— 该会话的第一条请求, cached=0 是必然, 不该算 miss
        #   trunc    —— 本轮历史比上轮短 (回退/截断), cached 变小同样正常
        # 三个都在这里算, 而不是等请求结束再 UPDATE 补: 一次 INSERT 写完,
        # 不用多一次写事务; 更要紧的是 compacting/team 这类请求要跑 20~30 秒,
        # 若等 finish 才打标签, 面板在这半分钟里恰好看不到"这条为什么贵"。
        # first 由 begin() 在它自己的锁内判定 (见 Store.begin 的注释)。
        agent_type = _agent_type(getattr(self, "headers", None))
        truncated = bool(diag and diag.get("truncated"))
        compressed = bool(diag and diag.get("compressed"))
        # 空闲分钟只在"丢基线后回查库内上一轮"时才有值, 平时是 0。
        idle_min = round(float((diag or {}).get("idle_min") or 0.0), 1)
        rowid = self.store.begin(rid=rid, model=model, stream=stream,
                                 protocol=proto, sid=sid,
                                 match_len=mlen, image_count=mod["count"],
                                 audio_count=mod["audio"], video_count=mod["video"],
                                 modalities=mod["modalities"], caller=caller,
                                 key_id=key_id, agent=agent_type,
                                 truncated=truncated, compressed=compressed,
                                 idle_min=idle_min)
        t0 = time.perf_counter()
        # 我们自己的准备耗时。正常应在个位数毫秒; 如果它涨到几十毫秒,
        # 瓶颈在序列化或 SQLite, 不在上游。
        prep_ms = (t0 - t_start) * 1000

        if self.debug:
            hint = _lineage_hint(getattr(self, "headers", None))
            self._emit(
                f"[REQ ] {rid} {model} proto={proto} stream={int(stream)} "
                f"msgs={len(view or [])} "
                f"chars={len(raw)} mod={mod['modalities']} "
                f"sid={sid[:18]} match={mlen} caller={caller} key={key_id} "
                f"prep={prep_ms:.1f}ms" + (f" {hint}" if hint else ""),
                level="debug")

        payload = json.dumps(body, ensure_ascii=False).encode("utf-8")

        # 连接池: 省掉每次 ~370ms 的 TLS 握手。
        # 复用连接可能已被对端 keep-alive 超时关闭。
        #
        # 重试的代价必须说清: 如果请求已经发出去、上游已经开始生成, 再重试
        # 就会让上游做第二次生成 -> **双倍 token 消耗**。
        # 所以只在"确定请求没被上游处理"时才重试:
        #   BrokenPipe / ConnectionReset / ConnectionAborted 发生在 send 阶段,
        #   对端是死连接, 请求体根本没送达 -> 安全;
        #   RemoteDisconnected / BadStatusLine 发生在 getresponse 阶段,
        #   请求可能已被接收处理 -> 不重试, 直接报错。
        #
        # 换 key 重试是另一回事, 也安全: 401/402/403/429 都发生在生成之前,
        # 上游没有产出 token, 换一个 key 重发不会二次扣费。这是多 key 淘汰
        # 机制能"无感切换"的前提。
        max_attempts = 1
        if key_entry is not None and self.key_pool is not None:
            max_attempts = self.key_pool.max_attempts()
        tried = set()
        conn = resp = None
        last_err = None
        acq_ms = 0.0
        was_reused = False
        detail = b"{}"
        attempt = 0
        # 三套协议可能落在不同上游主机上 (默认是同一台的兄弟路径)。
        # 同主机时两者共用同一个连接池: HTTP/1.1 的复用只认 host:port,
        # 一条连接可以先后发不同 path, 没必要为另一个路径重开 TLS。
        up_pool, up_path = self.route.get(proto) or (self.pool, None)
        # 熔断: 上游整体不可用时快速失败, 不让每个请求都排队撞满超时。
        # 放在 key 已选定、rowid 已建之后 —— 面板能看到这条 503, 也能正确
        # 归账到当时选中的 key。Retry-After 让守规矩的客户端自己退避。
        allowed, wait_s = up_pool.breaker.allow()
        if not allowed:
            retry = int(max(1, round(wait_s)))
            msg = ("upstream circuit open: %s:%s is failing, retry in %ds"
                   % (up_pool.host, up_pool.port, retry))
            self.store.finish(rowid, status=503,
                              duration_ms=(time.perf_counter() - t0) * 1000,
                              error=msg, key_id=key_id)
            body = json.dumps(
                {"error": {"type": "upstream_unavailable", "message": msg}},
                ensure_ascii=False).encode("utf-8")
            self._send(503, body, "application/json; charset=utf-8",
                       {"Retry-After": str(retry)})
            return
        while True:
            attempt += 1
            if key_entry is not None:
                tried.add(key_entry.kid)
            headers = {
                "Authorization": f"Bearer {up_key}",
                "Content-Type": "application/json",
                "Accept": ("text/event-stream, application/json"
                           if stream else "application/json"),
                "Accept-Encoding": "identity",
                "User-Agent": UA,
            }
            # OpenCode 靠这个头给上游缓存命名空间; 通用服务商通常忽略它,
            # 但严格校验未知头的上游会直接 400, 所以按 provider 决定发不发。
            if SEND_SESSION_HEADER:
                headers["x-opencode-session"] = sid
            resp, conn, acq_ms, was_reused, last_err = \
                self._send_upstream(payload, headers, up_pool, up_path)
            if resp is None:
                break
            status = resp.status
            if 200 <= status < 300:
                # 成功的这一下同时充当"待验证"的转正依据
                if key_entry is not None and self.key_pool is not None:
                    self.key_pool.report(key_entry, status)
                up_pool.note_success()
                break

            # 非 2xx: 上游错误体通常是 JSON, 读完整个 body 后连接可复用
            # (除非上游自己声明了 Connection: close)
            try:
                detail = resp.read() or b"{}"
            except Exception:
                detail = b"{}"
            up_pool.release(conn, ok=_reusable(resp))
            conn = None
            err_txt = _extract_error(detail)
            # 上游 4xx 的文案基本通用 ("check the request parameters"),
            # 只看错误信息定位不到是哪个字段。补一行请求体形状 —— 只记
            # 字段名与类型、不记内容, 用来区分"哪个字段的类型不对"。
            # 5xx 是上游自己的问题, 打这个没有意义, 所以只对 4xx 打。
            if 400 <= status < 500:
                self._emit(
                    f"[BODY] {rid} status={status} {_body_shape(body)}",
                    level="warn")
            # 502/503/504 是"上游这台现在不行"的信号, 计入熔断。
            # 其余状态码 (含 401/402/403/429 这类 key 问题) 说明上游进程
            # 是活的、能回话 —— 重置连续失败计数, 否则一个 4xx 夹在几次
            # 网络抖动之间, 会让熔断对一个其实还活着的上游误开。
            if status in (502, 503, 504):
                up_pool.note_failure()
            else:
                up_pool.note_success()

            if key_entry is not None and self.key_pool is not None:
                state = self.key_pool.report(key_entry, status, err_txt)
                nxt = None
                if state and status in (401, 402, 403, 429):
                    nxt = self.key_pool.pick(sid, exclude=tried)
                if nxt is not None and attempt < max_attempts:
                    self._emit(
                        f"[KEY ] {rid} {key_entry.label}({key_entry.masked()}) "
                        f"-> {nxt.label} | status={status} {err_txt[:80]}",
                        level="warn")
                    up_key, key_id, key_entry = nxt.key, nxt.kid, nxt
                    # 归属改成真正服务的那一个, 否则面板按 key 过滤时
                    # 会把这次请求算在被淘汰的 key 头上
                    self.store.set_key(rowid, key_id)
                    continue

            self.store.finish(rowid, status=status,
                              duration_ms=(time.perf_counter() - t0) * 1000,
                              error=err_txt, key_id=key_id)
            self._json(status, detail)
            return

        if resp is None:
            # 超时和"连不上"要分开: 504 让客户端知道是上游慢, 502 是打不通。
            # 统一报 502 会把"等太久"伪装成"连不上", 排查时会往网络配置上跑。
            timed_out = isinstance(last_err, _TIMEOUT_ERRORS)
            stage = getattr(last_err, "kind", "") or "connect"
            code = 504 if timed_out else 502
            up_pool.note_failure()
            msg = (f"upstream {stage} timeout: {last_err}" if timed_out
                   else f"upstream unreachable: {last_err}")
            self.store.finish(rowid, status=code,
                              duration_ms=(time.perf_counter() - t0) * 1000,
                              error=msg, key_id=key_id)
            self._err(code, msg,
                      "upstream_timeout" if timed_out else "upstream_error")
            return

        status = resp.status
        ctype = resp.headers.get("Content-Type", "application/json")

        # 上游响应头到达的时刻: 从 t0 到这里是"排队 + 连接 + 等上游想清楚"。
        # 这一段通常占首字延迟的绝大部分, 也是唯一能区分
        # "上游慢" 和 "我们慢" 的分界线。
        t_headers = time.perf_counter()
        hdr_ms = (t_headers - t0) * 1000
        # 逐阶段耗时, 只有 debug 模式会真的输出 (见 _emit 的 level 过滤)
        timing = {"prep_ms": prep_ms, "acq_ms": acq_ms, "hdr_ms": hdr_ms}
        if self.debug:
            self._emit(
                f"[UP  ] {rid} status={status} hdr={hdr_ms:.1f}ms "
                f"acq={acq_ms:.1f}ms conn={'reuse' if was_reused else 'new'}",
                level="debug")

        # -- 非流式 (或上游对 stream 请求回了 JSON) --
        if not stream or "event-stream" not in (ctype or ""):
            # 读 body 仍用首字预算: 非流式响应通常不大, 但弱网下可能卡在
            # 传输中途。超时后连接状态不确定, 绝不能放回池里重复使用。
            if conn is not None and conn.sock is not None:
                conn.sock.settimeout(UPSTREAM_TIMEOUT_TTFT)
            try:
                data = resp.read()
            except _TIMEOUT_ERRORS as e:
                up_pool.release(conn, ok=False)
                up_pool.note_timeout("body")
                up_pool.note_failure()
                self.store.finish(rowid, status=504,
                                  duration_ms=(time.perf_counter() - t0) * 1000,
                                  error="upstream body timeout", key_id=key_id)
                self._err(504, f"upstream body timeout: {e}",
                          "upstream_timeout")
                return
            except Exception:
                # 读 body 失败 (IncompleteRead 等): 连接状态不确定, 丢弃。
                # 释放后再抛, 保持原有的异常语义, 只是不让坏连接回池。
                up_pool.release(conn, ok=False)
                raise
            up_pool.release(conn, ok=_reusable(resp))
            el = (time.perf_counter() - t0) * 1000
            usage = _parse_usage_bytes(data, proto)
            # 非流式没有逐字输出, 无法分离首字与生成期。
            # 口径: TTFT 记为总耗时 (拿到完整结果才算"首字"),
            #       gen_ms 同样取总耗时 -> 速度 = output/总耗时,
            #       这是非流式唯一可解释的吞吐 (端到端), 会略低于流式纯解码速度。
            self.store.finish(rowid, status=status, duration_ms=el, ttft_ms=el,
                              gen_ms=el, **usage)
            self._log_diag(diag, usage, el, el, status,
                            timing=timing, rid=rid)
            self._send(200, data, ctype or "application/json")
            return

        # -- 流式: 连接要等流结束才能归还 --
        self.send_response(200)
        self.send_header("Content-Type", ctype)
        self.send_header("Cache-Control", "no-cache")
        self.send_header("X-Accel-Buffering", "no")
        self.send_header("Transfer-Encoding", "chunked")
        self.end_headers()

        # 流式进入"逐块读取"阶段后, 超时语义从"等首字"换成"等下一块"。
        # socket timeout 是每次 recv 独立计时, 设一次就自动是 idle 语义:
        # 上游只要还在吐字, 就不会触发; 卡住超过这个间隔才判死。
        if conn is not None and conn.sock is not None:
            conn.sock.settimeout(UPSTREAM_TIMEOUT_IDLE)

        ttft = None
        tail = b""        # 只留尾部, 用于事后提取 usage
        probe = b""       # 首字探测旁路, 不影响下发
        seen = False
        conn_ok = False
        try:
            while True:
                chunk = resp.read1(65536)
                if not chunk:
                    break
                if not seen:
                    probe += chunk
                    while b"\n" in probe:
                        line, probe = probe.split(b"\n", 1)
                        if _sse_has_content(line, proto):
                            seen = True
                            ttft = (time.perf_counter() - t0) * 1000
                            break
                    if not seen and len(probe) > (1 << 20):
                        seen = True
                        ttft = (time.perf_counter() - t0) * 1000
                    if seen:
                        probe = b""
                tail = (tail + chunk)[-16384:]
                self.wfile.write(b"%X\r\n%s\r\n" % (len(chunk), chunk))
                self.wfile.flush()

            self.wfile.write(b"0\r\n\r\n")
            self.wfile.flush()
            conn_ok = True
            end_ms = (time.perf_counter() - t0) * 1000
            # 流式: 纯生成耗时 = 总耗时 - 首字耗时, 这才是解码速度的真实分母
            gen = (end_ms - ttft) if ttft is not None else end_ms
            usage = _scan_usage(tail, proto)
            # 不钳位。以前这里写 max(gen, 1.0) 是为了防除以 0, 但那样会把
            # "首字与结尾同一瞬间"的 0.4ms 变成 1.0ms, 一个假数字反而看起来
            # 正常。除以 0 的风险已经在 finish() 里按 MIN_GEN_MS_FOR_TPS 处理,
            # 这里如实记录, 让 0.4ms 在数据里就长得像 0.4ms。
            self.store.finish(rowid, status=status, duration_ms=end_ms,
                              ttft_ms=ttft, gen_ms=max(gen, 0.0), **usage)
            timing["gen_ms"] = max(gen, 0.0)
            self._log_diag(diag, usage, ttft, end_ms, status,
                            timing=timing, rid=rid)
        except (BrokenPipeError, ConnectionResetError, ConnectionAbortedError):
            # Windows 上客户端中途关连接抛的是 ConnectionAbortedError
            # (WinError 10053), 它不在上面的元组里就会落到通用分支,
            # 被记成上游的 200 —— 把"用户取消"算成"成功",
            # 污染成功率、token 与费用统计。必须显式归到 499。
            self.store.finish(rowid, status=499,
                              duration_ms=(time.perf_counter() - t0) * 1000,
                              ttft_ms=ttft, error="client disconnected")
            return
        except _TIMEOUT_ERRORS:
            # 流内 idle 超时: 上游超过 UPSTREAM_TIMEOUT_IDLE 一个字节都没吐。
            # 没拿到完整响应, 不能算成功; 也不能算客户端取消。
            up_pool.note_timeout("idle")
            up_pool.note_failure()
            self.store.finish(rowid, status=504,
                              duration_ms=(time.perf_counter() - t0) * 1000,
                              ttft_ms=ttft, error="upstream stream idle timeout")
            return
        except Exception as e:
            self.store.finish(rowid, status=status,
                              duration_ms=(time.perf_counter() - t0) * 1000,
                              ttft_ms=ttft, error=f"stream aborted: {e}")
            try:
                msg = json.dumps({"error": {"message": f"proxy stream aborted: {e}"}})
                pl = f"data: {msg}\n\n".encode()
                self.wfile.write(b"%X\r\n%s\r\n" % (len(pl), pl))
                self.wfile.write(b"0\r\n\r\n")
                self.wfile.flush()
            except Exception:
                pass
        finally:
            # 流未正常读完 (客户端断开/异常) 时连接状态不确定, 直接丢弃;
            # 正常读完也要看上游是否声明了 Connection: close。
            up_pool.release(conn, ok=conn_ok and _reusable(resp))


# ================================================================ 解析

def _body_shape(body: dict, max_msgs: int = 5, max_keys: int = 12) -> str:
    """把请求体的"形状"压成一行: 顶层字段类型 + 每条消息的 role/content 类型。

    为什么需要: 上游回 4xx 时给的是 "The request is invalid. Please check
    the request parameters." 这种通用文案, 到底哪个字段不对完全看不出来。
    实测下来最常见的两类是"数值字段被客户端写成字符串" (max_tokens="32")
    和"content 不是字符串" (dict / list / 数字), 这一行足以定位。

    只记字段名与类型、不记内容 —— 所以可以默认开着, 不会把 prompt 写进日志。
    """
    parts = []
    for k, v in list(body.items())[:max_keys]:
        parts.append("%s:%s" % (k, "null" if v is None else type(v).__name__))
    if len(body) > max_keys:
        parts.append("+%d" % (len(body) - max_keys))

    shape = []
    msgs = body.get("messages")
    if isinstance(msgs, list):
        for m in msgs[:max_msgs]:
            if not isinstance(m, dict):
                shape.append(type(m).__name__)
                continue
            c = m.get("content")
            if isinstance(c, str):
                ct = "str(%d)" % len(c)
            elif isinstance(c, list):
                ct = "list(%d)" % len(c)
            elif c is None:
                ct = "null"
            else:
                ct = type(c).__name__
            shape.append("%s:%s%s" % (m.get("role"), ct,
                                      "+tools" if m.get("tool_calls") else ""))
        if len(msgs) > max_msgs:
            shape.append("+%d" % (len(msgs) - max_msgs))
    elif msgs is not None:
        shape.append("not-a-list:%s" % type(msgs).__name__)

    return "keys={%s} msgs=[%s]" % (", ".join(parts), ", ".join(shape))


def _extract_error(detail: bytes) -> str:
    try:
        d = json.loads(detail)
        e = d.get("error")
        if isinstance(e, dict):
            return str(e.get("message") or e.get("type") or "")[:200]
        return str(e)[:200]
    except Exception:
        return detail[:200].decode("utf-8", "replace")


def _usage_from_obj(d: dict, proto: str = PROTO_CHAT) -> dict:
    """解析用量 + 费用。

    费用字段口径 (见 docs/console/api/inference#cost):
      usage.cost              -> 实际向你计费的美元; Go 额度内为 0
      usage.opencode.list_cost-> 按模型牌价算的美元 (含峰时/长上下文溢价)
      usage.opencode.allowance-> 仅 Go: 本次消耗了多少额度美元
      usage.opencode.billing_source -> free/balance/go/go-plus/byok
    注意: 部分模型不带 opencode 块 (如 deepseek-v4-pro), 此时费用留空而非记 0,
          以便和"确实免费"区分开。

    两种协议的 usage 字段名不同, 但语义一一对应:
      chat      prompt_tokens / completion_tokens / *_tokens_details
      responses input_tokens  / output_tokens     / *_tokens_details
    费用块两边同名, 所以只换 token 那三处。
    """
    u = d.get("usage") or {}
    if proto == PROTO_RESPONSES:
        pdet = u.get("input_tokens_details") or {}
        cdet = u.get("output_tokens_details") or {}
        ptok, otok = u.get("input_tokens"), u.get("output_tokens")
    elif proto == PROTO_MESSAGES:
        # Anthropic 口径: input_tokens 只是"没命中缓存的剩余部分",
        # 总输入 = input + cache_read + cache_creation。直接拿 input_tokens
        # 当 prompt 会让命中率算成几万个百分点 (实测 cache_read=5411 /
        # input=13 -> 41623%)。cache_read 才是"命中", cache_creation 是
        # "写缓存", 不算命中。
        pdet = {"cached_tokens": u.get("cache_read_input_tokens") or 0}
        cdet = {"reasoning_tokens":
                (u.get("output_tokens_details") or {}).get("thinking_tokens") or 0}
        ptok = ((u.get("input_tokens") or 0)
                + (u.get("cache_read_input_tokens") or 0)
                + (u.get("cache_creation_input_tokens") or 0))
        otok = u.get("output_tokens")
    else:
        pdet = u.get("prompt_tokens_details") or {}
        cdet = u.get("completion_tokens_details") or {}
        ptok, otok = u.get("prompt_tokens"), u.get("completion_tokens")
    oc = u.get("opencode") or {}

    cost = u.get("cost")
    return {
        "prompt_tokens": ptok or 0,
        "cached_tokens": pdet.get("cached_tokens") or 0,
        "output_tokens": otok or 0,
        "reasoning_tokens": cdet.get("reasoning_tokens") or 0,
        "cost_usd": cost if isinstance(cost, (int, float)) else None,
        "list_cost_usd": oc.get("list_cost"),
        "allowance_usd": oc.get("allowance"),
        "billing_source": oc.get("billing_source") or "",
    }


def _parse_usage_bytes(data: bytes, proto: str = PROTO_CHAT) -> dict:
    try:
        return _usage_from_obj(json.loads(data), proto)
    except Exception:
        return {}


# Responses 流里, 哪些事件代表"模型开始吐内容"。
# response.created / response.in_progress 只是握手, 早于任何生成,
# 把它们算成首字会让 TTFT 少算几十毫秒甚至上百毫秒。
# reasoning 的 delta 事件算首字, 与 chat 侧把 delta.reasoning_content
# 计入首字的口径一致 —— 可见内容确实已经开始流了。
_RESP_FIRST_EVENTS = {
    "response.output_text.delta",
    "response.function_call_arguments.delta",
    "response.reasoning_summary_text.delta",
    "response.reasoning_text.delta",
}


def _sse_has_content(line: bytes, proto: str = PROTO_CHAT) -> bool:
    if not line.startswith(b"data:"):
        return False
    payload = line[5:].strip()
    if payload in (b"", b"[DONE]"):
        return False
    try:
        d = json.loads(payload)
    except Exception:
        return False
    if proto == PROTO_MESSAGES:
        t = d.get("type") or ""
        if t == "content_block_delta":
            # 与 chat 的 reasoning_content 口径一致: 思考流也算首字。
            return (d.get("delta") or {}).get("type") in (
                "text_delta", "input_json_delta", "thinking_delta")
        if t == "content_block_start":
            # thinking 块的 start 早于任何可见内容, 不算首字。
            return (d.get("content_block") or {}).get("type") in ("text",
                                                                  "tool_use")
        return False
    if proto == PROTO_RESPONSES:
        t = d.get("type") or ""
        if t in _RESP_FIRST_EVENTS:
            return True
        if t == "response.output_item.added":
            # reasoning item 的 added 早于任何可见内容, 只表示"开始思考"。
            # 真正的首字由上面的 delta 事件负责, 这里只兜住"没有 delta
            # 但直接给整块输出"的实现, 且只认 message / function_call。
            return (d.get("item") or {}).get("type") in ("message",
                                                         "function_call")
        return False
    for ch in d.get("choices") or []:
        dl = ch.get("delta") or {}
        if dl.get("content") or dl.get("reasoning_content") or dl.get("tool_calls"):
            return True
    return False


def _scan_usage(tail: bytes, proto: str = PROTO_CHAT) -> dict:
    if not tail:
        return {}
    for raw in reversed(tail.split(b"\n")):
        raw = raw.strip()
        if not raw.startswith(b"data:"):
            continue
        payload = raw[5:].strip()
        if payload in (b"", b"[DONE]"):
            continue
        try:
            d = json.loads(payload)
        except Exception:
            continue
        if proto == PROTO_MESSAGES:
            # 用量分两处: message_start 的 message.usage 只有 token,
            # message_delta 的 usage 才是完整那份 (含 cost / opencode 块)。
            # 从尾部倒着找, 先命中的就是 message_delta。
            u = d.get("usage")
            if isinstance(u, dict) and u:
                return _usage_from_obj({"usage": u}, proto)
            mu = (d.get("message") or {}).get("usage")
            if isinstance(mu, dict) and mu:
                return _usage_from_obj({"usage": mu}, proto)
            continue
        if proto == PROTO_RESPONSES:
            # responses 的用量挂在事件里: 终止帧形如
            # {"type":"response.completed","response":{"usage":{...}}},
            # 少数实现直接放在顶层。
            u = d.get("usage")
            if not isinstance(u, dict):
                u = (d.get("response") or {}).get("usage")
            if isinstance(u, dict) and u:
                return _usage_from_obj({"usage": u}, proto)
            continue
        if d.get("usage"):
            return _usage_from_obj(d, proto)
    return {}


# ================================================================ 主程序

def _make_stdout_safe():
    """让 stdout 永远不会因为编码问题崩溃。

    Windows 中文版 cmd 的默认代码页是 936 (GBK), 而模型返回的内容里
    完全可能出现 GBK 无法表示的字符 (emoji、其它语种、U+FFFD 替换符)。
    一旦 print 到这类字符就会抛 UnicodeEncodeError —— 而这条路径
    通常发生在上游已经开始计费之后, 直接让整个请求失败。
    实测: PYTHONIOENCODING=gbk 下输出 U+FFFD 必然崩溃。

    所以把 stdout/stderr 的编码错误处理改成 replace: 不崩溃,
    无法显示的字符变成 ?, 日志的其余部分照常保留。
    """
    for name in ("stdout", "stderr"):
        s = getattr(sys, name, None)
        if s is None:
            continue
        try:
            s.reconfigure(errors="replace")      # Python 3.7+
            continue
        except Exception:
            pass
        try:                                     # 兜底: 包一层
            buf = getattr(s, "buffer", None)
            if buf is not None:
                setattr(sys, name, io.TextIOWrapper(
                    buf, encoding=s.encoding or "utf-8",
                    errors="replace", line_buffering=True))
        except Exception:
            pass


def main():
    global UPSTREAM_PROVIDER, SEND_SESSION_HEADER, UPSTREAM_PROXY
    global UPSTREAM, UPSTREAM_RESPONSES, UPSTREAM_MESSAGES, UPSTREAM_MODELS
    global UPSTREAM_TIMEOUT_CONNECT, UPSTREAM_TIMEOUT_TTFT
    global UPSTREAM_TIMEOUT_IDLE, UPSTREAM_POOL_IDLE_SECONDS
    global UPSTREAM_TCP_KEEPALIVE, UPSTREAM_BREAKER_THRESHOLD
    global UPSTREAM_BREAKER_OPEN_SECONDS
    _make_stdout_safe()
    ap = argparse.ArgumentParser()
    ap.add_argument("--port", type=int,
                    default=int(_env_num("PORT", DEFAULT_PORT)),
                    help=f"监听端口 (默认 {DEFAULT_PORT}, 也可用 PORT 环境变量)")
    ap.add_argument("--host", default=os.environ.get("HOST", DEFAULT_HOST),
                    help="监听地址: 127.0.0.1 只允许本机访问 (默认); "
                         "0.0.0.0 或具体网卡 IP 允许局域网/外部访问 —— "
                         "此时必须配置 PROXY_ACCESS_KEYS, 否则任何人都能"
                         "用你的默认 key 花你的额度")
    ap.add_argument("--db", default=os.environ.get("METRICS_DB", DEFAULT_DB))
    ap.add_argument("--session-mode",
                    choices=["conv", "prefix", "first-user", "off"],
                    default=os.environ.get("PROXY_SESSION_MODE", "conv"),
                    help="缓存命名空间的定键方式: conv=按客户端的 "
                         "X-Conversation-ID (默认, 重启与内容改写都不换键; "
                         "没带这个头时退回 prefix, 并靠库里的前缀摘要让它在"
                         "重启后也能认回同一个会话); prefix=按消息指纹 "
                         "最长前缀 (老行为); first-user=按前三条消息; "
                         "off=每次新键。")
    ap.add_argument("--max-sessions", type=int, default=1024)
    ap.add_argument("--no-strip", action="store_true")
    ap.add_argument("--no-sync", action="store_true", help="启动时不拉模型目录")
    ap.add_argument("--api-keys", action="append", default=None,
                    metavar="[LABEL=]KEY",
                    help="服务端上游 key, 可重复; 也可写 label=key 便于在面板区分。"
                         "配置多个时按 --key-mode 轮换。覆盖 UPSTREAM_API_KEYS")
    ap.add_argument("--key-mode", choices=["serial", "balance"],
                    default=(_env_first("UPSTREAM_KEY_MODE", "OPENCODE_KEY_MODE")
                             or "serial"),
                    help="多 key 使用模式: serial=用完一个换下一个 (默认), "
                         "balance=按会话粘性分摊到各 key")
    ap.add_argument("--upstream-provider",
                    choices=["auto", "opencode", "generic"], default=None,
                    help="上游提供商类型: auto=按 UPSTREAM_BASE_URL 推断 (默认), "
                         "opencode=OpenCode 路径拼接+发会话头, "
                         "generic=通用路径拼接+不发会话头")
    ap.add_argument("--session-header", dest="session_header",
                    action="store_true", default=None,
                    help="强制向上游发送 x-opencode-session 头")
    ap.add_argument("--no-session-header", dest="session_header",
                    action="store_false",
                    help="强制不发送 x-opencode-session 头")
    ap.add_argument("--upstream-proxy", metavar="URL", default=None,
                    help="上游网络代理: http://host:port 或 socks5://host:port "
                         "(覆盖 UPSTREAM_PROXY)")
    ap.add_argument("--no-upstream-proxy", action="store_true",
                    help="禁用上游代理, 覆盖环境变量与 --upstream-proxy")
    ap.add_argument("--timeout-connect", type=float, metavar="SEC",
                    default=UPSTREAM_TIMEOUT_CONNECT,
                    help="上游建连超时 (秒, 默认 15): DNS + TCP + 代理握手 + TLS")
    ap.add_argument("--timeout-ttft", type=float, metavar="SEC",
                    default=UPSTREAM_TIMEOUT_TTFT,
                    help="发出请求到收到响应头的超时 (秒, 默认 65)")
    ap.add_argument("--timeout-idle", type=float, metavar="SEC",
                    default=UPSTREAM_TIMEOUT_IDLE,
                    help="流式响应两个 chunk 之间的最大间隔 (秒, 默认 35)")
    ap.add_argument("--pool-idle", type=float, metavar="SEC",
                    default=UPSTREAM_POOL_IDLE_SECONDS,
                    help="连接池空闲连接回收时间 (秒, 默认 90)")
    ap.add_argument("--no-keepalive", action="store_true",
                    help="关闭上游连接的 TCP keepalive")
    ap.add_argument("--breaker-threshold", type=int, metavar="N",
                    default=UPSTREAM_BREAKER_THRESHOLD,
                    help="连续失败多少次后熔断上游 (默认 5; 0 表示关闭熔断)")
    ap.add_argument("--breaker-open", type=float, metavar="SEC",
                    default=UPSTREAM_BREAKER_OPEN_SECONDS,
                    help="熔断后快速失败持续秒数 (默认 15)")
    ap.add_argument("--access-key", action="append", default=None,
                    metavar="KEY",
                    help="启用下游访问鉴权, 客户端需带 Authorization: Bearer KEY。"
                         "可重复指定多个。默认不启用")
    ap.add_argument("--public", action="store_true",
                    help="显式关闭下游访问鉴权 (覆盖 PROXY_ACCESS_KEYS)")
    ap.add_argument("--log-mode", choices=["prod", "debug"],
                    default=os.environ.get("PROXY_LOG_MODE", "prod"),
                    help="日志详细程度: prod 只留精炼结论 (默认), "
                         "debug 加逐阶段耗时")
    ap.add_argument("--debug", action="store_true",
                    help="等同 --log-mode debug")
    ap.add_argument("--log-file", default=os.environ.get("PROXY_LOG", ""),
                    help="日志落盘路径 (默认不落盘, 只输出到控制台)")
    ap.add_argument("--log-max-mb", type=float,
                    default=_env_num("PROXY_LOG_MAX_MB", 8.0),
                    metavar="N",
                    help="单个日志文件大小上限, 单位 MB (默认 8, 0 表示不限)")
    ap.add_argument("--log-backups", type=int,
                    default=int(_env_num("PROXY_LOG_BACKUPS", 3)),
                    metavar="N",
                    help="轮转保留份数 (默认 3, 0 表示不保留直接清空)")
    args = ap.parse_args()

    # --debug 是 --log-mode debug 的简写, 保留兼容性。
    if args.debug:
        args.log_mode = "debug"

    # 命令行 > 通用环境变量 > 老环境变量 > 默认。
    # 会话头环境变量显式设了值时, 命令行 --upstream-provider 不再改它。
    if args.upstream_provider:
        UPSTREAM_PROVIDER = _resolve_provider(
            UPSTREAM_BASE or UPSTREAM, args.upstream_provider)
        # base 模式下端点模板跟着 provider 走, CLI 改了类型就得重新拼。
        if UPSTREAM_BASE:
            _urls = _endpoint_urls(UPSTREAM_BASE, UPSTREAM_PROVIDER)
            UPSTREAM = _ENDPOINT_OVERRIDES["chat"] or _urls["chat"]
            UPSTREAM_RESPONSES = (_ENDPOINT_OVERRIDES["responses"]
                                  or _urls["responses"])
            UPSTREAM_MESSAGES = (_ENDPOINT_OVERRIDES["messages"]
                                 or _urls["messages"])
            UPSTREAM_MODELS = (_ENDPOINT_OVERRIDES["models"]
                               or _urls["models"])
        if _SESSION_HEADER_AUTO:
            SEND_SESSION_HEADER = (UPSTREAM_PROVIDER == "opencode")
    if args.session_header is not None:
        SEND_SESSION_HEADER = args.session_header
    if args.upstream_proxy:
        UPSTREAM_PROXY = UpstreamProxy(args.upstream_proxy, True)
    if args.no_upstream_proxy and UPSTREAM_PROXY is not None:
        UPSTREAM_PROXY.enabled = False

    # 稳定性参数: argparse 的 default 已经取过环境变量, 这里只需要把
    # 命令行值写回模块级变量 (UpstreamPool 在创建时读它们)。
    # 下限是为了挡住 0 / 负数 —— 一个 0 秒的超时会让每个请求立刻失败。
    UPSTREAM_TIMEOUT_CONNECT = max(0.5, args.timeout_connect)
    UPSTREAM_TIMEOUT_TTFT = max(0.5, args.timeout_ttft)
    UPSTREAM_TIMEOUT_IDLE = max(0.5, args.timeout_idle)
    UPSTREAM_POOL_IDLE_SECONDS = max(1.0, args.pool_idle)
    if args.no_keepalive:
        UPSTREAM_TCP_KEEPALIVE = False
    UPSTREAM_BREAKER_THRESHOLD = max(0, args.breaker_threshold)
    UPSTREAM_BREAKER_OPEN_SECONDS = max(0.1, args.breaker_open)

    # 上游 key 全部来自服务端: 客户端不自带, 所以不配就真的没有 key 可用。
    key = _env_first("UPSTREAM_API_KEY", "OPENCODE_API_KEY")
    raw_multi = _env_first("UPSTREAM_API_KEYS", "OPENCODE_API_KEYS")
    if args.api_keys:
        raw_multi = "\n".join(args.api_keys)

    key_pool = build_key_pool(raw_multi, key, args.key_mode)

    # 下游访问鉴权: 命令行 > 环境变量 > 默认关闭。
    # 默认关闭是为了让升级不改变既有行为; 但绑到非本地地址时应主动开启,
    # 否则任何能访问端口的人都能用你的 key 花你的额度。
    # 必须在下面的提示之前解析 —— 提示文案要依赖它。
    if args.public:
        access_keys = []
    elif args.access_key:
        access_keys = _parse_key_list(",".join(args.access_key))
    else:
        access_keys = _parse_key_list(os.environ.get("PROXY_ACCESS_KEYS", ""))

    if not len(key_pool):
        print("[proxy] !! 未配置上游 key: 所有 /v1 请求都会返回 503")
        print("[proxy] !! 在 .env 里设置 UPSTREAM_API_KEYS (或 OPENCODE_API_KEYS)")
        print("[proxy] !! 客户端不能自带上游 key, 这一步必须由服务端配置")
    elif len(key_pool) == 1:
        print("[proxy] 已配置 1 个上游 key")
    else:
        mode_desc = ("串行 (用完一个换下一个)"
                     if key_pool.mode == "serial"
                     else "负载均衡 (同一会话固定同一个 key)")
        print("[proxy] 已配置 %d 个上游 key · %s" % (len(key_pool), mode_desc))

    loopback = args.host in ("127.0.0.1", "localhost", "::1")
    # 只要不是回环, 就可能有别的机器连进来 —— 包括 0.0.0.0 这种通配绑定。
    exposed = not loopback
    if access_keys:
        print(f"[proxy] 下游访问鉴权: 已开启 ({len(access_keys)} 个口令)")
        print("[proxy]   客户端 Authorization = 访问口令; "
              "上游 key 由服务端池提供, 客户端看不到")
    else:
        if exposed and len(key_pool):
            print("[proxy] !! 警告: 监听地址是 " + args.host +
                  ", 且未启用下游访问鉴权")
            print("[proxy] !! 任何能访问此端口的人都会用你的 key 花你的额度")
            print("[proxy] !! 建议加 --access-key <口令> "
                  "或设置 PROXY_ACCESS_KEYS")
            print("[proxy] !! 只想本机用 -> 改回 --host 127.0.0.1")
        else:
            print("[proxy] 下游访问鉴权: 未开启 (仅本机可访问)")

    store = Store(args.db)
    store.mark_stale()
    # 上次运行判定的 key 状态要恢复, 否则重启会把已知无效的 key 再撞一遍。
    restored = key_pool.load_state(store.load_key_states())
    if restored:
        print(f"[proxy] 已恢复 {restored} 个 key 的状态")
    # 每个 key 的初始状态在这里打, 而不是在解析配置之后 —— 那时还没读库,
    # 一个上次被判无效的 key 会显示成"可用", 与真实行为不符。
    if len(key_pool) > 1 or restored:
        for k in key_pool.snapshot():
            print("[proxy]   %-10s %-18s %s"
                  % (k["label"], k["masked"], k["state_label"]))
    # 状态一变就落库。回调在 KeyPool 的锁内触发, 这里只做一次整表覆盖写,
    # key 数量是个位数, 代价可以忽略。
    key_pool.on_change = lambda: store.save_key_states(key_pool.dump_state())
    catalog = ModelCatalog(store, key_pool)
    if not args.no_sync:
        n = catalog.sync()
        if n:
            print(f"[proxy] 模型目录已同步 {n} 个")

    cls = {"conv": ConvRegistry,
           "prefix": SessionRegistry, "first-user": FirstUserRegistry,
           "off": OffRegistry}[args.session_mode]

    Handler.key_pool = key_pool
    Handler.access_keys = access_keys
    # --log-mode debug 也要打开逐阶段耗时输出, 不能只看 --debug。
    Handler.debug = (args.log_mode == "debug")
    Handler.store = store
    Handler.catalog = catalog
    Handler.pool = UpstreamPool(UPSTREAM)
    # 三个端点各自落到哪个上游地址。额外协议默认与 chat 同主机、只换
    # path —— 连接池可以共用 (HTTP/1.1 的复用只认 host:port)。
    Handler.route = {PROTO_CHAT: (Handler.pool, None)}
    for _proto, _url in ((PROTO_RESPONSES, UPSTREAM_RESPONSES),
                         (PROTO_MESSAGES, UPSTREAM_MESSAGES)):
        Handler.route[_proto] = _upstream_route(UPSTREAM, Handler.pool, _url)
    # 模型目录不进池 (一次 GET 用完即关), 但熔断要和上面同口径: 同主机就
    # 复用 chat 的 breaker, 这样上游挂了不会"聊天快速失败、列模型还在硬等"。
    Handler.models_breaker = _endpoint_breaker(
        UPSTREAM, Handler.pool, UPSTREAM_MODELS)
    Handler.cache_diag = CacheDiag()
    # 没有内存基线时回查库内上一轮 —— 否则重启后的第一条请求永远报"首轮",
    # 而它往往是"空闲太久, 上游缓存已经过期"。只读查询, 不参与决策。
    Handler.cache_diag.attach_prev_lookup(store.prev_of_sid)
    # 前缀摘要落盘只对"键由内容决定"的模式有用: conv/first-user 的键是
    # header 的纯函数, 重启本来就不变; off 每次新键, 记了也没有下一轮。
    Handler.registry = cls(
        max_entries=args.max_sessions, strip=not args.no_strip,
        spool=store if args.session_mode in ("conv", "prefix") else None)

    # 日志落文件: 长时间挂着运行时, 控制台内容会被刷掉, 事后无法复盘。
    # RotatingLog 带大小上限与轮转 —— 常驻进程不设上限会一直长到写满磁盘,
    # 而磁盘满了 SQLite 也写不进去, 整个代理就废了。
    Handler.log_file = None
    if args.log_file:
        try:
            Handler.log_file = RotatingLog(
                args.log_file,
                max_bytes=int(args.log_max_mb * (1 << 20)),
                backups=args.log_backups)
        except Exception as e:
            print(f"[proxy] 日志文件打开失败, 仅输出到控制台: {e}")

    ThreadingHTTPServer.daemon_threads = True
    # SO_REUSEADDR 在 Windows 和 POSIX 上是**两种相反的东西**, 不能一刀切:
    #
    #   Windows: 它允许两个进程绑定同一地址端口, 两个都成功, 连接被随机
    #     分给其中一个。这正是"面板时好时坏"那个 bug 的成因 —— 一个实例
    #     还在跑旧代码。所以 Windows 上必须关掉它。
    #   POSIX: 它只允许绑到处于 TIME_WAIT 的端口 (对端先关导致连接残留),
    #     不允许两个**活跃**的监听者共存。若关掉, 刚被杀掉的实例会让端口
    #     在 TIME_WAIT 期间(可达 60 秒)无法重绑 —— 表现是"重启服务失败",
    #     而 CI 里反复重启同一端口的测试会直接挂掉。实测过: 一律关掉之后
    #     ci_access_key 在 ubuntu 上 "proxy did not come up"。
    #
    # 冲突检测靠下面的 port_is_free(): Windows 用 SO_EXCLUSIVEADDRUSE,
    # POSIX 用不带 reuse 的 bind, 两边的语义都正确。
    ThreadingHTTPServer.allow_reuse_address = (os.name != "nt")

    # 先探端口, 占用了就明确报错、写日志、退出。
    # 为什么必须在 create_server 之前做:
    #   1. 直接 bind 失败抛出的是 OSError(10048), 信息只有
    #      "address already in use" —— 用户不知道该杀谁。
    #   2. 更糟的情况是 Windows 下没报错就绑上了 (见 allow_reuse_address
    #      的注释), 两个实例同时跑, 症状是"面板有时能开有时打不开",
    #      极难归因。显式探测把这种静默错误变成启动即失败。
    reason = port_is_free(args.host, args.port)
    if reason:
        report = _port_owner_report(args.host, args.port)
        lines = ["[proxy] 启动失败: 端口 %s:%d 无法绑定 (%s)"
                 % (args.host, args.port, reason)] + report
        for ln in lines:
            print(ln)
        if Handler.log_file is not None:
            # 日志是排查的第一现场, 这个失败必须落盘 —— 自启场景下没有
            # 控制台给人看, 唯一能事后确认原因的就是这里。
            # 注意 RotatingLog.write() 自带换行且是行缓冲, 不调 flush():
            # 它没有这个方法, 在失败路径上调不存在的接口会把真正的错误
            # 盖成 AttributeError。
            Handler.log_file.write(
                "===== %s 启动失败 port=%d ====="
                % (time.strftime("%Y-%m-%d %H:%M:%S"), args.port))
            for ln in lines:
                Handler.log_file.write(ln)
        sys.exit(1)

    srv = ThreadingHTTPServer((args.host, args.port), Handler)

    base = f"http://{args.host}:{args.port}"
    # 绑定 0.0.0.0 时, 打印 "http://0.0.0.0:45104" 对用户毫无用处 ——
    # 别人要用的是这台机器的实际 IP, 而用户通常不知道去哪儿看。
    # 这里直接探一个出站路由拿本机地址, 拿不到就退回 host 字面值。
    display = args.host
    if args.host in ("0.0.0.0", "::", ""):
        display = _lan_ip() or "127.0.0.1"
    shown = f"http://{display}:{args.port}"
    if Handler.log_file is not None:
        log_desc = (f"{args.log_file} "
                    f"({args.log_max_mb:g}MB x {args.log_backups + 1})")
    else:
        log_desc = "(仅控制台)"
    banner = [
        f"[proxy] 监听     {shown}   (v5 / sqlite)",
    ]
    if not loopback:
        # 让用户一眼看到"这台机器之外也能连", 以及自己到底绑到了谁身上。
        banner.append(f"[proxy] 绑定     {args.host}:{args.port} "
                      f"(对外可访问)")
    banner += [
        f"[proxy] 面板     {shown}/",
        f"[proxy] 数据库   {args.db}",
        f"[proxy] 会话     mode={args.session_mode} max={args.max_sessions}",
        (f"[proxy] 提供商   {UPSTREAM_PROVIDER}  会话头="
         f"{'发送' if SEND_SESSION_HEADER else '不发'}"),
        (f"[proxy] 上游base {UPSTREAM_BASE}"
         + (" (已自动去掉误填的 chat 路径)" if _BASE_NORMALIZED else "")
         if UPSTREAM_BASE else "[proxy] 上游base (未设, 用完整地址/老变量)"),
        f"[proxy] 上游     {UPSTREAM}",
        f"[proxy] 上游代理 {UPSTREAM_PROXY.label()}",
        (f"[proxy] 超时     建连 {UPSTREAM_TIMEOUT_CONNECT:g}s / "
         f"首字 {UPSTREAM_TIMEOUT_TTFT:g}s / "
         f"流内 {UPSTREAM_TIMEOUT_IDLE:g}s"),
        (f"[proxy] 连接     池空闲 {UPSTREAM_POOL_IDLE_SECONDS:g}s · "
         f"TCP keepalive "
         + ("开" if UPSTREAM_TCP_KEEPALIVE else "关")),
        (f"[proxy] 熔断     "
         + ("已关闭" if UPSTREAM_BREAKER_THRESHOLD <= 0 else
            f"{UPSTREAM_BREAKER_THRESHOLD} 次连续失败 -> "
            f"快速失败 {UPSTREAM_BREAKER_OPEN_SECONDS:g}s")),
        (f"[proxy] 上游key  n={len(key_pool)} mode={key_pool.mode} "
         f"available={sum(1 for k in key_pool.snapshot() if k['available'])}"
         if len(key_pool) else "[proxy] 上游key  n=0 (未配置, /v1 将返回 503)"),
        f"[proxy] 模型地址 {shown}/v1/chat/completions",
        f"[proxy] 响应端点 "
        f"{shown}/v1/responses  -> {UPSTREAM_RESPONSES}",
        f"[proxy] 消息端点 "
        f"{shown}/v1/messages   -> {UPSTREAM_MESSAGES}",
        f"[proxy] 日志     {args.log_mode} -> {log_desc}",
        f"[proxy] 缓存诊断 已开启"
        + ("  (debug: 含逐阶段耗时)" if args.log_mode == "debug" else ""),
    ]
    for b in banner:
        print(b)
    if Handler.log_file is not None:
        # 启动分隔线: 长时间运行时能看出"这里是哪次重启之后的数据"
        Handler.log_file.write(
            f"\n===== {time.strftime('%Y-%m-%d %H:%M:%S')} 启动 "
            f"port={args.port} db={args.db} mode={args.log_mode} =====\n")
    try:
        srv.serve_forever()
    except KeyboardInterrupt:
        print("\n[proxy] bye")
        store.close()


if __name__ == "__main__":
    main()
