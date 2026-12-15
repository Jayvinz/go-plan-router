# opencode-go-proxy

**简体中文** · [English](README.en.md)

把 OpenCode Go 的三套协议原样转发出去 —— OpenAI chat、OpenAI Responses、
Anthropic Messages，各走各的原生端点，不做协议互转 —— 补上客户端表单填不进去的
`x-opencode-session`，并附一个本地看板：token、费用、延迟、提示词缓存命中率。

零依赖 · 单文件 · Python 3.8+

```
你的客户端 ──▶ /v1/chat/completions ─┐
           ──▶ /v1/responses        ─┼──▶ opencode.ai
           ──▶ /v1/messages         ─┘
                        │
                        ├─ 看板     http://127.0.0.1:45104/
                        └─ 指标库   metrics.db (SQLite, 重启不丢)
```

---

## 为什么需要它

这个项目起于一个死胡同：在 WorkBuddy 里用「自定义服务商」接 OpenCode Go。

那个表单只有三个字段 —— 接口地址、API key、模型名 —— 没有任何地方能加一个请求头。
而 OpenCode Go 要求带 `x-opencode-session`，所以**根本接不上**。请求体从来不是问题：
两边都是 HTTP + JSON，body 可以逐字节送过去（三套协议各自都有原生端点，不需要谁翻译
成谁）；缺的东西严格只存在于请求头里。

这个头干两件不同的事，值得分开看：

| | 决定什么 | 缺失或不稳定时 |
|---|---|---|
| **入场** | 上游是否服务这个请求 | 全都不通 —— 压根接不上 |
| **计费** | 相邻轮次能否共用同一段缓存前缀 | 命中率 0%，约为必要花费的 **5–25 倍** |

> 上表的「5–25 倍」只对 chat / responses 成立 —— 它们的上游缓存按 session 命名。
> `messages` 按 `cache_control` 断点的内容走，换 session 不丢缓存，见
> [三协议对照](docs/protocols.md#4-缓存归属最反直觉的一条)。

所以必须有个进程夹在中间：接下一个请求、把头加上、发给上游、再把回答流式转回来。
整个项目就这一件事 —— 具体加了哪几个头、会话 id 怎么算出来的，见
[参考手册](docs/reference.md#请求头是怎么加上的)。看板、统计、缓存诊断都长在
它上面 —— 请求既然过了你自己的进程，顺手记一下就是。

> 这不是某一个客户端的毛病。自定义服务商表单基本都是「地址 + key + 模型」；任何
> 要求专用请求头的上游，从这类客户端都进不去。通用的解法只有一个：把请求终止在
> 你能控制的地方。

---

## 快速开始

### 1. 拿到 API Key

在 OpenCode 创建一个 API Key，形如 `oc_sk_...`。

上游 key 只留在**服务端**，客户端永远不自带。一个 key 就能跑起来，之后要多个号轮换
见[参考手册](docs/reference.md#上游-api-key)。

### 2. 配置

```bash
git clone https://github.com/Jayvinz/opencode-go-proxy.git
cd opencode-go-proxy

cp .env.example .env      # Windows 用 copy .env.example .env
# 然后编辑 .env，填入 OPENCODE_API_KEY
```

### 3. 启动

**macOS / Linux**

```bash
chmod +x scripts/start.sh
./scripts/start.sh
```

**Windows**

```bat
scripts\start.bat
```

或者直接跑脚本，三个系统通用：

```bash
python3 proxy.py --port 45104 --log-file cache.log
```

正常会看到：

```
[proxy] 监听     http://127.0.0.1:45104   (v5 / sqlite)
[proxy] 面板     http://127.0.0.1:45104/
[proxy] 数据库   ./metrics.db
[proxy] 会话     mode=conv max=1024
[proxy] 提供商   opencode  会话头=发送
[proxy] 上游     https://opencode.ai/inference/go/openai/v1/chat/completions
[proxy] 上游代理 未配置
[proxy] 上游key  n=1 mode=serial available=1
[proxy] 缓存诊断 已开启 -> cache.log
```

### 4. 把客户端指过来

```bash
curl http://127.0.0.1:45104/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer unused" \
  -d '{"model":"deepseek-v4.1-flash",
       "messages":[{"role":"user","content":"你好"}],
       "stream":true}'
```

`Authorization` 里放的是**访问口令**，而且只有开了鉴权时才需要 —— 那种情况下把
`unused` 换成口令。上游 key 从不经客户端传递。

### 5. 可选：开机自启

```bash
python scripts/autostart.py install     # 注册
python scripts/autostart.py status      # 查看是否已注册 / 在跑
python scripts/autostart.py uninstall   # 移除
```

不需要管理员权限，也不需要编译。端口和监听地址会写进服务定义，避免「手动跑在 A
端口、服务却起在 B 端口」。三个平台各自的机制（systemd 用户级 unit / launchd
agent / Windows `.vbs`）见[参考手册](docs/reference.md#部署与访问控制)。

---

## 客户端配置

<details>
<summary><b>WorkBuddy / CodeBuddy</b></summary>

设置 → 模型 → 添加自定义模型：

| 字段 | 值 |
|---|---|
| 提供商 | 自定义 / Custom |
| 接口地址 | `http://127.0.0.1:45104/v1/chat/completions` |
| API Key | 开了访问鉴权就填口令；没开随便填（如 `unused`） |
| 模型名称 | 代理支持的任意 id，如 `deepseek-v4.1-flash` |
| **自定义协议** | **必须开启** |
| 工具调用 | 开 |
| 推理模式 | 开，档位 `low/high/max` |
| 最大输入 / 输出 | `1000000` / `384000` |

**「自定义协议」不能漏。** 开启后客户端才会按你填的地址原样发请求；关闭状态下它会
把路径改写成标准的 `/chat/completions`，地址就错了。

也注意这个表单**没有**提供的东西：一个填请求头的地方。这正是直接指向 OpenCode Go
接不通、而需要这个代理的原因。
</details>

<details>
<summary><b>OpenAI Python SDK</b></summary>

```python
from openai import OpenAI

client = OpenAI(base_url="http://127.0.0.1:45104/v1", api_key="unused")

r = client.chat.completions.create(
    model="deepseek-v4.1-flash",
    messages=[{"role": "user", "content": "你好"}],
)
print(r.choices[0].message.content)
```
</details>

<details>
<summary><b>其它 OpenAI 兼容工具</b></summary>

base URL 设成 `http://127.0.0.1:45104/v1`；API Key 开了鉴权就填口令、没开随便填。
Cline、Continue、LiteLLM、各种编辑器的 OpenAI 接入都能用。
</details>

---

## 使用

代理运行时打开 <http://127.0.0.1:45104/>。

- 按模型统计 token 与费用，时间窗口可选，另有今日 / 本月卡片与环比
- 逐请求明细：首字延迟、总耗时、解码 t/s 与端到端 t/s、缓存命中率、状态码 —— 可按模型、状态或
  上游 key 筛选，可导出 CSV
- 上游 Key 表：状态、冷却倒计时、逐 key 用量、启用 / 停用
- 在飞流式请求的并发数；启动时自动从上游同步模型目录
- 数据全部落在 `metrics.db`，重启不丢，不上传到任何地方

速度两套口径**并列显示**，不混用：

| 列 | 式子 | 说明 |
|---|---|---|
| **解码 t/s** | 输出 ÷ 生成耗时 | 不含首字等待，反映模型吐字能力 |
| **端到端 t/s** | 输出 ÷ 总耗时 | 含首字等待，与「我等了多久」同量纲 |

实测首字占了一半墙钟时间，两者能差约 1.9 倍。卡片主数字给解码、副行给端到端，
逐模型汇总与请求明细各占一列 —— 慢在首字还是慢在吐字，一眼能分开。

### 接口

| 接口 | 用途 |
|---|---|
| `GET /` | 看板 |
| `GET /health` | 存活探针，不打上游 |
| `GET /api/summary?hours=24` | 汇总 |
| `GET /api/requests?limit=50&offset=0&hours=24&model=&status=&key=` | 请求明细（分页，总数走 `X-Total-Count` 响应头） |
| `GET /api/keys?hours=24` | 上游 key 状态与用量 |
| `GET /api/breakdown?hours=24` | 逐模型聚合 |
| `GET /api/callers?hours=24` | 按调用方分账 |
| `GET /api/export.csv?hours=24&key=` | CSV 导出 |
| `POST /v1/chat/completions` | 代理主入口（chat 协议） |
| `POST /v1/responses` | 同一套转发，走 OpenAI Responses 协议 |
| `POST /v1/messages` | 同一套转发，走 Anthropic Messages 协议 |
| `POST /v1/messages/count_tokens` | 上下文计数，透明转发、不记账 |
| `GET /v1/models` | 拉上游模型列表并回写缓存；上游不可用或熔断时回本地缓存 |

### 只做同协议转发，不做协议互转

代理在**同一协议内**转发，三套协议各走各的：

| 下游入口 | 上游落点 |
|---|---|
| `POST /v1/chat/completions` | `.../openai/v1/chat/completions` |
| `POST /v1/responses` | `.../openai/v1/responses` |
| `POST /v1/messages`（含 `count_tokens`） | `.../anthropic/v1/messages` |

请求体原样送出、响应原样送回：不把 chat 的 `messages` 改写成 `input[]`，也不把
Anthropic 的 content block 翻成 OpenAI 形状，三条路径之间也不会互相回退。

所以**换协议是客户端的事**：用 `/v1/chat/completions` 去打一个上游按 Responses 实现
的模型，仍然会撞上游那层转换的 bug（见下一节），要绕开必须让客户端自己说 Responses
协议。同理，`/v1/messages` 也不会替你把 Anthropic 请求翻译成 chat 请求去适配别的模型。

为什么不做互转：自写的一层转换会成为新的 bug 源，而且和上游已有的翻译叠在一起之后，
出错时无法判断是哪一层转坏的。少一层，就少一层要排查的东西。

### Responses 协议端点

有些模型在上游本身就是 Responses 协议实现的（例如 `subq-savant` 系列）。
它们的 `chat/completions` 由网关现翻译出来，而那层翻译会把**工具结果**翻坏：
首轮（声明 `tools`）正常，模型也确实返回 `tool_calls`，第二轮把结果回传就必挂

```
400 Upstream request failed: [validation_error] Validation failed:
    input/6/output: must be string; input/6/output: must be array;
    input/6/output: must match a schema in anyOf
```

`input/N/output` 就是 Responses 协议里 `function_call_output.output` 的位置 ——
不是第 N 条消息，是翻译后数组里的第 N 个 item。这类请求只能走原生协议：
`POST /v1/responses` 把请求体原样交给上游同一个网关的 `/v1/responses`，
工具结果不再经过那层翻译。

```bash
curl http://127.0.0.1:45104/v1/responses \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer public" \
  -d '{"model":"subq-savant-1.4-free","input":"say hi"}'
```

会话头、key 池、记账与 chat 端点完全一致（面板明细里那一行会多一个 `resp` 标记），
`requests.protocol` 记录走了哪套协议。落点默认由 `UPSTREAM_BASE_URL` 按 provider
模板拼出（通用服务是 `<base>/responses`），同主机时与 chat 端点共用连接池；要另指
就设 `UPSTREAM_RESPONSES_URL=<url>`。

### Anthropic Messages 端点

Claude 系客户端（Claude Code、Anthropic SDK）说的是 Messages 协议。同一个网关
也有原生实现，所以 `POST /v1/messages` 把请求原样转给
`.../anthropic/v1/messages`：`system`、`tools`（`input_schema`）、`thinking`、
`tool_use` / `tool_result` 都不经过任何翻译。

```bash
curl http://127.0.0.1:45104/v1/messages \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer public" \
  -d '{"model":"claude-haiku-5-5","max_tokens":32,
       "messages":[{"role":"user","content":"say ok"}]}'
```

记账要按 Anthropic 的口径来：`usage.input_tokens` **只是没命中缓存的剩余部分**，
总输入 = `input_tokens + cache_read_input_tokens + cache_creation_input_tokens`
（`cache_creation` 是写缓存，不算命中）。面板的"输入"与命中率用的就是这个总和 ——
实测一条命中缓存的请求 `input=13 / cache_read=5411`，命中率 99.8%；直接拿
`input_tokens` 当输入会算出 41623%。

落点默认由 `UPSTREAM_BASE_URL` 按 provider 模板拼出：OpenCode 的 base 是
`.../inference/go`，拼出 `.../anthropic/v1/messages`；通用服务的 base 带 `/v1`，
拼出 `<base>/messages`。可用 `UPSTREAM_MESSAGES_URL` 覆盖；同主机共用连接池。

`POST /v1/messages/count_tokens` 也一并转发（Claude Code 每轮都会先问一次上下文
长度）。它不生成、不计费，所以**不进指标库** —— 否则面板会多出一堆 `prompt=0`
的行，把速度和命中率的统计口径搅乱。

**缓存归属两套协议不同（实测）**：`chat/completions` 与 `responses` 的上游缓存按
session 命名 —— 同一个 sid 再发一次仍然命中（实测 96–99%），换了 sid 即使内容一字
不差也 miss；`messages` 按 `cache_control` 断点的内容走，换 sid 照样命中。所以"换会话"只对
前两者有代价。三条路径的落点、用量字段与全部实测数据见
[三协议对照](docs/protocols.md)。

既然 sid 就是命名空间，**sid 怎么算就决定了会不会白花钱**。默认的 `--session-mode conv`
直接拿客户端每个请求都带的 `X-Conversation-ID` 派生：纯函数，重启不失忆，历史中段
改写也不换键。之前用"消息指纹"算 sid，一次部署重启就能让三个活跃会话多花 $0.0446，
而 12-12 那天 27 次冷启动里 77% 是内容改写导致的键漂移。没带这个头的客户端（原生
opencode、curl）自动退回指纹模式，行为不变。细节见
[会话识别](docs/protocols.md#51-默认改成按客户端的-x-conversation-id-定键)。

---

## 常用配置

### 端口与监听地址

命令行 > 环境变量 > 默认值：

```bash
python3 proxy.py --port 45104 --host 127.0.0.1
PORT=45104 HOST=127.0.0.1 python3 proxy.py
```

| `--host` | 谁能访问 |
|---|---|
| `127.0.0.1`（默认） | 只有本机 |
| `0.0.0.0` | 所有网卡，局域网可访问 |
| `192.168.5.13` | 只那一块网卡 |

默认端口 **45104** 是刻意选的冷门值 —— `8000` / `8080` / `3000` 在多数机器上都被
别的软件占着。被占了就换一个 `--port`；启动会以退出码 1 结束并报出占用端口的进程
（[输出样例](docs/reference.md#端口被占用时)）。

### 访问鉴权

每个请求花的都是**你的**额度，所以任何能连上端口的人都在花你的钱。绑到 127.0.0.1
以外之前，先把这一层打开：

```bash
python3 proxy.py --access-key my-secret-token
```

之后客户端必须带 `Authorization: Bearer my-secret-token`。除 `/`（页面本身）和
`/health` 之外都受保护。默认关闭；`--public` 可强制关闭。它只是共享口令白名单，
不是认证系统 —— 真要公网暴露，前面放一个真正的反向代理
（[参考手册](docs/reference.md#部署与访问控制)）。

### 多个 key

```bash
# 一行写完，逗号分隔，几个都行
OPENCODE_API_KEYS=main=oc_sk_aaaa, backup=oc_sk_bbbb, spare=oc_sk_cccc
OPENCODE_KEY_MODE=serial          # 或 balance
```

`serial` 把一个 key 用尽再换下一个；`balance` 把会话固定在某个 key 上，中途换 key
不会毁掉前缀缓存。label 可以省，它只决定面板上怎么显示。

**必须写在一行里**：`.env` 是逐行解析的，折行会把第二行当成另一个变量，那几个 key
就静默丢了。淘汰由上游判决（`402` / `429` / `401`），冷却时间逐次翻倍，状态重启
不丢 —— [完整规则](docs/reference.md#上游-api-key)。

### 其它上游提供商

不只有 OpenCode 能接。代理转发三套端点：OpenAI Chat Completions
（`/v1/chat/completions`）、OpenAI Responses（`/v1/responses`）和 Anthropic
Messages（`/v1/messages`）；请求体原样转发，不做协议互转。指向提供这些端点的
上游即可。两种写法可以混用：给一个 base 让程序拼出四个端点；某个协议要另指
时给它写完整 URL，**显式 URL 优先于拼接结果**。新配置用通用名 `UPSTREAM_*`；
老的 `OPENCODE_*` 变量继续有效，**两者都填时通用名优先**。

```bash
UPSTREAM_BASE_URL=https://api.example.com/v1
UPSTREAM_API_KEY=sk-xxx
UPSTREAM_PROVIDER=auto          # auto / opencode / generic，默认 auto
```

端点拼接规则（`/v1` 这类版本段要写进 base）：

| 端点 | `provider=generic` | `provider=opencode` |
|---|---|---|
| chat | `<base>/chat/completions` | `<base>/openai/v1/chat/completions` |
| responses | `<base>/responses` | `<base>/openai/v1/responses` |
| messages | `<base>/messages` | `<base>/anthropic/v1/messages` |
| models | `<base>/models` | `<base>/v1/models` |

默认 base 是 `https://opencode.ai/inference/go`，拼出来与升级前逐字一致。
`auto` 按 host 和路径推断 provider：host 是 `opencode.ai` 或路径含
`/inference/go`（尾斜杠可有可无）就用 OpenCode 模板，否则用通用模板。
`UPSTREAM_CHAT_URL` / `UPSTREAM_RESPONSES_URL` / `UPSTREAM_MESSAGES_URL` /
`UPSTREAM_MODELS_URL` 可分别写完整 URL 覆盖拼出来的地址 —— 只覆盖写了的那一个，
其余仍从 base 推导。只写 `UPSTREAM_CHAT_URL` 而不给 base 也可以，其余端点按老规则
从它推导。优先级：**显式 `*_URL` > base 拼接**；同一协议通用名 > 老名。

> `UPSTREAM_URL` 是上一版的名字，仍作为**完整 chat 地址**的兼容别名保留；
> `OPENCODE_UPSTREAM` 也照旧按完整地址处理，路径不会被改写。
> `UPSTREAM_BASE_URL` 填成完整 chat 地址时会自动剥掉端点路径并在横幅提示。

**会话头按提供商决定。** `x-opencode-session` 是 OpenCode 用来命名缓存前缀的，
必须带；通用服务商大多忽略这个头，但也有严格校验未知请求头、直接回 400 的。
`auto` 按地址推断：host 是 `opencode.ai` 或路径含 `/inference/go` 就发，否则不发。
显式设置 `UPSTREAM_PROVIDER=opencode|generic` 或
`UPSTREAM_SEND_SESSION_HEADER=1|0` 可覆盖，命令行对应 `--session-header` /
`--no-session-header`。

> 只设了老变量（`OPENCODE_UPSTREAM` 等）指向自搭网关时，`auto` 仍按 OpenCode
> 处理 —— 升级不会突然丢掉这个头。

| 用途 | 通用名 | 老名（仍兼容） |
|---|---|---|
| 主地址 (base) | `UPSTREAM_BASE_URL` | — |
| chat 完整 URL | `UPSTREAM_CHAT_URL` | `UPSTREAM_URL`（旧别名）/ `OPENCODE_UPSTREAM` |
| 模型目录 | `UPSTREAM_MODELS_URL` | `OPENCODE_UPSTREAM_MODELS` |
| Responses / Messages | `UPSTREAM_RESPONSES_URL` / `UPSTREAM_MESSAGES_URL` | `OPENCODE_UPSTREAM_RESPONSES` / `OPENCODE_UPSTREAM_MESSAGES` |
| Key | `UPSTREAM_API_KEY` / `UPSTREAM_API_KEYS` | `OPENCODE_API_KEY` / `OPENCODE_API_KEYS` |
| Key 轮换模式 | `UPSTREAM_KEY_MODE` | `OPENCODE_KEY_MODE` |

### 上游网络代理

上游需要经 Clash 等代理才能访问时，设 `UPSTREAM_PROXY`。它是**上游专用**的 ——
不影响本机监听端口，本机健康检查也不会走代理。

```bash
UPSTREAM_PROXY=http://127.0.0.1:7890        # 或 socks5://127.0.0.1:7890
UPSTREAM_PROXY_ENABLED=1                    # 设 0 临时关掉，不必删地址
```

支持 `http://` 与 `socks5://`（域名交给代理解析），带认证写
`http://user:pass@host:port`。Clash Verge 的 mixed 端口两种协议都通，任选一种。
聊天、Responses、Messages、模型目录同步共用这一份配置，连接池照常复用。
命令行可用 `--upstream-proxy socks5://127.0.0.1:7890` 临时覆盖，
`--no-upstream-proxy` 临时关闭。

注意：系统的 `HTTP_PROXY` / `HTTPS_PROXY` **不会**被自动沿用 —— 免得把本机
环境里的代理误用到上游。要走代理就显式设 `UPSTREAM_PROXY`。

### 弱网与上游稳定性

上游抖动或网络不好时，有四层防护，都可以调。

**超时按阶段拆开。** 不再是一个 600 秒的总上限：

| 阶段 | 环境变量 | 默认 | 覆盖范围 |
|---|---|---|---|
| 建连 | `UPSTREAM_TIMEOUT_CONNECT` | 15s | DNS + TCP + 代理握手 + TLS |
| 首字 | `UPSTREAM_TIMEOUT_TTFT` | 65s | 请求发出到收到响应头（也覆盖大请求体上传） |
| 流内 | `UPSTREAM_TIMEOUT_IDLE` | 35s | 流式响应两个 chunk 之间的最大间隔 |

超时统一记 `504`，错误信息里点名是哪一段（`connect` / `ttft` / `idle` / `body`）。
命令行 `--timeout-connect` / `--timeout-ttft` / `--timeout-idle`。

模型目录请求（`GET /v1/models` 和启动同步）用的是同一套超时：建连连不上不会
干等 30 秒，超时后直接回本地缓存的目录。

**连接保活。** 建连后打开 `SO_KEEPALIVE`（Linux / macOS / Windows 各自的探测参数
都设了），让 NAT、防火墙别静默掐掉空闲连接。`UPSTREAM_TCP_KEEPALIVE=0` 或
`--no-keepalive` 关闭；池内空闲连接默认 90 秒回收（`UPSTREAM_POOL_IDLE_SECONDS`，
`--pool-idle`）。

**上游熔断。** 连续 5 次网络错误 / `502` / `503` / `504` 后进入熔断，默认 15 秒内
**直接**返回 `503` + `Retry-After`，不再打上游；冷却后放一个探测请求，成功即恢复。
`401/402/403/429` 是 key 的问题，交给 key 池淘汰，不触发熔断 —— 一个号被限流
不代表整台上游挂了。`UPSTREAM_BREAKER_THRESHOLD`（0 = 关闭）/
`UPSTREAM_BREAKER_OPEN_SECONDS`，命令行 `--breaker-threshold` / `--breaker-open`。

模型目录端点和 chat 落在同一台机器（同 `host:port`）时**共用同一个熔断器**：上游
整体挂了，聊天快速失败，模型列表也不会每个请求都去撞一次超时 —— 熔断期间直接
回本地缓存。模型目录单独指到别的机器时，它有自己的熔断器。

**池指标。** 面板顶部、`/api/summary` 的 `pool` 字段和 `/health` 里都有：复用率、
失败率（指上游层失败：网络 / 超时 / `502`-`504`）、四类超时计数、熔断状态。排查
弱网先看这里，能区分"慢在建连"还是"慢在上游吐字"。

---

## 故障排查

| 现象 | 多半是 | 怎么办 |
|---|---|---|
| 启动即退出（退出码 1），`端口 ... 无法绑定` | 端口被占 | [结束旧实例或换端口](docs/reference.md#端口被占用时) |
| 所有请求 `401` | 开了鉴权，口令没带或不对 | 带 `Authorization: Bearer <口令>` |
| 所有请求 `503`，提示没有 key | 池子是空的 | 在 `.env` 里配 `OPENCODE_API_KEY` |
| `503`，带每个 key 的原因 | 所有 key 都在冷却 / 耗尽 / 无效 | 按原因处理，等待或再加一个 key |
| 缓存命中率一直是 0% | prompt 开头有易变文本 | [缓存说明](docs/reference.md#提示词缓存) |
| 通用上游返回 400，提示未知请求头 | `x-opencode-session` 还在发 | 设 `UPSTREAM_PROVIDER=generic` |
| 上游超时 / 连不上，但本机网络正常 | 上游需要代理 | 设 `UPSTREAM_PROXY=http://127.0.0.1:7890` |
| 流式输出中途断掉，记 `504` | 上游超过 idle 超时没有新数据 | 调大 `UPSTREAM_TIMEOUT_IDLE` |
| 所有请求 `503`，提示 `circuit open` | 上游连续失败触发了熔断 | 等 `Retry-After` 秒；持续复现就查上游 |
| 局域网连不上 | 防火墙询问时点了拒绝 | 在防火墙里放行该端口 |

---

## 更多

- **[参考手册](docs/reference.md)** —— 前缀缓存的原理与日志怎么看、完整命令行
  与环境变量、key 池规则、安全说明、性能数据、已知限制、测试体系
- **[三协议对照](docs/protocols.md)** —— chat / responses / messages 的落点、
  用量字段映射、缓存归属与上游限制，一页看完（含实测数字）
- **`python3 scripts/ci_upstream_proxy.py`** —— 离线验证通用上游配置、HTTP/SOCKS5
  代理与会话头开关 (内置假上游和假代理，不花额度)
- **`python3 scripts/ci_upstream_resilience.py`** —— 离线验证超时分层、TCP 保活、
  熔断与池指标，含模型目录的超时与熔断回退 (假上游可切换"慢响应头/慢流/
  慢 GET/一直 503")
- **`python3 scripts/audit_cache_miss.py`** —— 缓存 miss 归因: 按原因排白读的
  token 与额度 (读 `cache.log` + 指标库)
- **`python3 bench.py`** / **`bench_live.py`** —— 组件级与端到端压测
- **`mock_upstream.py`** / **`mock_cache_upstream.py`** —— 不花额度做开发

## 许可证

MIT，见 [LICENSE](LICENSE)。
