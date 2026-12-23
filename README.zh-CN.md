# go-plan-router

[English](README.md) · **简体中文**

> **项目目的**：为整合 OpenCode Go、CommandCode Gota、OpenDesign Go 等多家套餐而生 ——
> 用一个本地网关统一调度多个 key、网络出口与协议，把分散的套餐额度汇聚成**低成本、量大管饱的 DeepSeek token**。

本地 LLM 路由层：把 OpenAI chat、OpenAI Responses、Anthropic Messages、Google Gemini
原生 v1beta 四套协议 **原样**路由到上游各自的原生端点 —— 不翻译协议、不改请求体，
只补客户端表单填不进去的请求头。附一个本地看板：token、延迟、提示词缓存命中率与
miss 归因。

对任意 OpenAI / Anthropic 兼容上游成立；**OpenCode/Command 有专项支持自定义 session 头**，见下。

**Go 单二进制 · 零运行时依赖 · 一个进程一个目录一份数据**

```
你的客户端 ──▶ /v1/chat/completions ─┐
           ──▶ /v1/responses        ─┼──▶ 上游（OpenCode Go 或任意兼容网关）
           ──▶ /v1/messages         ─┤
           ──▶ /v1beta/...          ─┘
                        │
                        ├─ 看板     http://127.0.0.1:45104/
                        └─ 指标库   metrics.db (SQLite, 重启不丢)
```

---

## 特色

| | 做什么 | 为什么值得单独说 |
|---|---|---|
| **四协议原样转发** | chat / responses / messages / Google v1beta 按路径各走自己的原生端点，请求体逐字节透传 | 不做协议互译，就没有"翻译时丢字段"这类问题；上游支持什么，客户端就拿到什么。Gemini 系模型（如 `gemini-4-argon`）只认 Google 原生协议，也能直接接 |
| **OpenCode 专项支持（自定义 session 头）** | auto 推断到 opencode.ai 时自动补 `x-opencode-session`，并提供四种会话键派生模式 | 这个头客户端表单填不进去；缺了它接不上，缺了稳定的键则缓存命中率归零、成本 5–25 倍 |
| **Command Code 专项支持（自定义 session 头）** | auto 推断到 `commandcode.ai`（含子域）时自动补 `CommandCode-Session-Id`（与 `x-opencode-session` 同源同值） | 2026-12-23 23:59 UTC 起缺失直接 `400 session_id_required`，不扣费但请求不通 |
| **客户端身份可切换** | 14 个内置预设（Claude Code / Codex / Cursor / Trae / Qoder / 反重力 …），`--client-identity` 一条切换 | 上游按客户端指纹决定放不放行；换身份不用改代码，也能只改版本号 |
| **弱网优先** | 建连 / 首字 / 流内 idle 三段独立超时、按 host 熔断、流内看门狗、key 池自动换 key 重试 | 一个 600s 的"总超时"分不清"上游挂了"和"链路抖了一下"；分段之后能说清卡在哪一段 |
| **连接复用** | keep-alive 连接池 + TLS 会话票据缓存 | 弱网里最贵的常常是握手本身（同一网关实测握手 0.5–5.9s、TTFB 0.6s）；复用省掉整轮往返 |
| **上游代理** | HTTP CONNECT 与 SOCKS5（含认证），按需启用 | 直连抖动时挂到本机代理，把不稳定的跨境链路换成稳定的本地出口 |
| **本地看板** | token / 延迟 / 缓存命中率 / miss 归因，SQLite 落盘 | 命中率从 90% 掉到 40% 时，能指出是首轮、分叉、回退还是空闲过期 |

---

## 为什么需要它

这个项目起于一个死胡同：在 WorkBuddy 里用「自定义服务商」接 OpenCode Go。

那个表单只有三个字段 —— 接口地址、API key、模型名 —— 没有任何地方能加一个请求头。
而 OpenCode Go 要求带 `x-opencode-session`，所以**根本接不上**。请求体从来不是问题：
两边都是 HTTP + JSON，body 可以逐字节送过去（四套协议各自都有原生端点，不需要谁翻译
成谁）；缺的东西严格只存在于请求头里。

这个头干两件不同的事，值得分开看：

| | 决定什么 | 缺失或不稳定时 |
|---|---|---|
| **入场** | 上游是否服务这个请求 | 全都不通 —— 压根接不上 |
| **计费** | 相邻轮次能否共用同一段缓存前缀 | 命中率 0%，约为必要花费的 **5–25 倍** |

> 上表的「5–25 倍」只对 chat / responses 成立 —— 它们的上游缓存按 session 命名。
> `messages` 按 `cache_control` 断点的内容走，换 session 不丢缓存，见
> [四协议对照](docs/protocols.zh-CN.md#4-缓存归属最反直觉的一条)。

所以必须有个进程夹在中间：接下一个请求、把头加上、发给上游、再把回答流式转回来。
看板、统计、缓存诊断都长在它上面 —— 请求既然过了你自己的进程，顺手记一下就是。

> 这不是某一个客户端的毛病。自定义服务商表单基本都是「地址 + key + 模型」；任何
> 要求专用请求头的上游，从这类客户端都进不去。通用的解法只有一个：把请求终止在
> 你能控制的地方。

除了「表单加不了请求头」这个起点，还有两个动机直接塑造了这个项目：

- **让 OpenDesign Go 在国内网络下真正可用。** 它的 API 在国内网络环境里可用性较差，
  握手耗时长，首字和 token 速度被拖得很慢；上游请求改走本地代理（HTTP CONNECT /
  SOCKS5）后，握手与流式传输明显更稳、速度显著恢复。所以[上游网络代理](#上游网络代理)
  不是锦上添花，而是弱网环境下正常使用的前提。
- **把多份最低套餐叠加成高额度。** OpenDesign Go、OpenCode Go、CommandCode Gota 这类服务
  的最低档套餐单看额度有限，多买几份叠加起来才是拿到 DeepSeek 高额度最划算的方式。
  项目因此原生支持多 key 轮转（`serial`）和按权重均衡（`balance`），并让同一会话
  固定落在同一个 key 上以保住上游前缀缓存（见[多个 key](#多个-key)）。

---

## 快速开始

### 1. 构建

需要 **Go 1.26+**（`go.mod` 里写明的版本；更旧的 Go 会自动下载对应工具链，`GOTOOLCHAIN=auto` 是默认值）。项目不依赖 cgo，SQLite 用纯 Go 实现，所以交叉编译只要几行：

```bash
git clone https://github.com/Jayvinz/go-plan-router.git
cd go-plan-router

go build -o simple-llm-router ./cmd/simple-llm-router

# 或者装到 $GOBIN
go install ./cmd/simple-llm-router
```

也可以直接从 [Releases](https://github.com/Jayvinz/go-plan-router/releases)
下编译好的单文件（Windows / Linux / macOS，amd64 与 arm64）。

### 2. 拿到 API Key

在 OpenCode 创建一个 API Key，形如 `oc_sk_...`。

上游 key 只留在**服务端**，客户端永远不自带。一个 key 就能跑起来，之后要多个号轮换
见[参考手册](docs/reference.zh-CN.md#上游-api-key)。

### 3. 配置

在任何你打算放数据的地方建一个实例目录：

```bash
mkdir -p ~/svc/opencode-proxy && cd ~/svc/opencode-proxy
cp /path/to/repo/.env.example .env      # Windows 用 copy
# 然后编辑 .env，填入 OPENCODE_API_KEY
```

`.env` 由程序自己从**实例目录**读 —— 不经过启动脚本，所以自启、双击、容器里跑的
行为完全一致。

### 4. 启动

```bash
./simple-llm-router                # 当前目录就是实例目录
```

正常会看到：

```
[proxy] 已配置 1 个上游 key
[proxy] 下游访问鉴权: 未开启 (仅本机可访问)
[proxy] 模型目录已同步 12 个
[proxy] 监听     http://127.0.0.1:45104   (v1.4.0 / sqlite)
[proxy] 实例     opencode-proxy · /home/me/svc/opencode-proxy
[proxy] 面板     http://127.0.0.1:45104/
[proxy] 数据库   /home/me/svc/opencode-proxy/metrics.db
[proxy] 会话     mode=conv max=1024
[proxy] 提供商   opencode  会话头=x-opencode-session
[proxy] 上游     https://opencode.ai/inference/go/openai/v1/chat/completions
[proxy] 上游代理 未配置
[proxy] 超时     建连 15s / 首字 65s / 流内 35s
[proxy] 连接     池空闲 90s · TCP keepalive 开
[proxy] 熔断     5 次连续失败 -> 快速失败 15s
[proxy] 上游key  n=1 mode=serial available=1
[proxy] 模型地址 http://127.0.0.1:45104/v1/chat/completions
[proxy] 响应端点 http://127.0.0.1:45104/v1/responses  -> .../openai/v1/responses
[proxy] 消息端点 http://127.0.0.1:45104/v1/messages   -> .../anthropic/v1/messages
[proxy] Google端点 http://127.0.0.1:45104/v1beta     -> .../google/v1beta
[proxy] 日志     prod -> (仅控制台)
[proxy] 缓存诊断 已开启
```

### 5. 把客户端指过来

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

### 6. 可选：开机自启

```bash
./simple-llm-router autostart install     # 注册（写进当前目录与端口）
./simple-llm-router autostart status      # 查看是否已注册 / 在跑
./simple-llm-router autostart uninstall   # 移除
```

不需要管理员权限：Linux 写 systemd 用户单元，macOS 写 launchd agent，Windows 写
启动文件夹里的 `.vbs`（隐藏窗口）。端口、目录、日志路径都会写进服务定义，避免
「手动跑在 A 端口、服务却起在 B 端口」。三个平台各自的机制见
[参考手册](docs/reference.zh-CN.md#部署与访问控制)。

---

## 多实例

**一个目录 = 一个实例。** 同一个二进制可以在不同目录里同时跑很多份，各自一份
`.env`、一份 `metrics.db`、一个端口，互不干扰。

```bash
# 正式账号
cd ~/svc/opencode-proxy      && ./simple-llm-router --name prod
# 另一个账号 / 测试环境
cd ~/svc/opencode-proxy-test && ./simple-llm-router --name test --port 45204
```

| 关注点 | 怎么解决 |
|---|---|
| 数据混在一起 | 指标库默认 `<dir>/metrics.db`，`.env` 默认 `<dir>/.env` |
| 端口冲突 | `--port` / `PORT` / `.env` 三级覆盖；被占用时按占用者报告退出 |
| 端口被占又不想改配置 | `--auto-port`（向上顺延）或 `--port 0`（让系统分配），实际端口写进 `.instance.json` |
| 面板分不清在看谁 | 面板顶部 `实例 <name>:<port>` 标签，`/health` 与 `/api/summary` 带身份 |
| 同目录手滑起第二个 | 启动时读 `.instance.json`，发现同目录有活实例就拒绝（退出码 1） |

```bash
./simple-llm-router --dir ~/svc/opencode-proxy-test --port 45204
```

> 目录默认是**当前工作目录**，不是二进制所在目录 —— 否则把同一个二进制放进 PATH，
> 所有实例会抢同一份指标库。同一个目录不允许两个实例，也是因为那样两份账会混在
> 一张表里：SQLite 不会报错，但你再也分不清哪条请求是谁的。确实要共用一份库时加
> `--force`。

细节与取舍见[参考手册](docs/reference.zh-CN.md#多实例一个目录一个实例)。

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
- 深 / 浅色两套主题，默认跟随系统，右上角一键切换并记住选择（也可用 `?theme=light|dark` 固定，便于截图与分享）
- 数据全部落在 `metrics.db`，重启不丢，不上传到任何地方

速度两套口径**并列显示**，不混用：

| 列 | 式子 | 说明 |
|---|---|---|
| **解码 t/s** | 输出 ÷ 生成耗时 | 不含首字等待，反映模型吐字能力 |
| **端到端 t/s** | 输出 ÷ 总耗时 | 含首字等待，与「我等了多久」同量纲 |

实测首字占了一半墙钟时间，两者能差约 1.9 倍。卡片主数字给解码、副行给端到端，
逐模型汇总与请求明细各占一列 —— 慢在首字还是慢在吐字，一眼能分开。

生成耗时只算「首条内容行 → 末条内容行」，不含收尾帧与写回阻塞。上游把整段回复
攒到最后一次性下发时（短回复很常见），实测不到吐字窗口，解码列显示 `—`（悬停有
说明），端到端照常给出 —— 不拿下发时长冒充解码速度。

### 接口

| 接口 | 用途 |
|---|---|
| `GET /` | 看板 |
| `GET /health` | 存活探针，不打上游；带实例身份 |
| `GET /api/summary?hours=24` | 汇总 |
| `GET /api/requests?limit=50&offset=0&hours=24&model=&status=&key=` | 请求明细（分页，总数走 `X-Total-Count` 响应头）；`status` 只接受 `ok` / `err`，留空表示不过滤，其他值返回 400 |
| `GET /api/keys?hours=24` | 上游 key 状态与用量 |
| `GET /api/breakdown?hours=24` | 逐模型聚合 |
| `GET /api/callers?hours=24` | 按调用方分账 |
| `GET /api/export.csv?hours=24&key=` | CSV 导出 |
| `POST /v1/chat/completions` | 代理主入口（chat 协议） |
| `POST /v1/responses` | 同一套转发，走 OpenAI Responses 协议 |
| `POST /v1/messages` | 同一套转发，走 Anthropic Messages 协议 |
| `POST /v1/messages/count_tokens` | 上下文计数，透明转发、不记账 |
| `POST /v1beta/models/{model}:generateContent` | 同一套转发，走 Google Gemini 原生 v1beta 协议（另支持 `/google/v1beta/...` 别名） |
| `POST /v1beta/models/{model}:streamGenerateContent?alt=sse` | Gemini 原生 SSE 流式；按路径自动识别流式 |
| `POST /v1beta/interactions` | Gemini Interactions API，`stream: true` 时走 SSE |
| `POST /v1beta/...`（`countTokens` / `embedContent` / `models` 等） | 透明转发、不记账 |
| `GET /v1/models` | 拉上游模型列表并回写缓存；上游不可用或熔断时回本地缓存 |

### 只做同协议转发，不做协议互转

代理在**同一协议内**转发，四套协议各走各的：

| 下游入口 | 上游落点 |
|---|---|
| `POST /v1/chat/completions` | `.../openai/v1/chat/completions` |
| `POST /v1/responses` | `.../openai/v1/responses` |
| `POST /v1/messages`（含 `count_tokens`） | `.../anthropic/v1/messages` |
| `POST /v1beta/...`（含 `/google/v1beta/...` 别名） | `.../google/v1beta/...` |

请求体原样送出、响应原样送回：不把 chat 的 `messages` 改写成 `input[]`，也不把
Anthropic 的 content block 翻成 OpenAI 形状，四条路径之间也不会互相回退。

所以**换协议是客户端的事**：用 `/v1/chat/completions` 去打一个上游按 Responses 实现
的模型，仍然会撞上游那层转换的 bug（见下一节），要绕开必须让客户端自己说 Responses
协议。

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
`requests.protocol` 记录走了哪套协议。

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
（`cache_creation` 是写缓存，不算命中）。实测一条命中缓存的请求
`input=13 / cache_read=5411`，命中率 99.8%；直接拿 `input_tokens` 当输入会算出
41623%。

`POST /v1/messages/count_tokens` 也一并转发（Claude Code 每轮都会先问一次上下文
长度）。它不生成、不计费，所以**不进指标库** —— 否则面板会多出一堆 `prompt=0`
的行，把速度和命中率的统计口径搅乱。

### Google Gemini 原生 v1beta 端点

Gemini 系模型（例如 `gemini-4-argon`）在上游只支持 Google 原生协议，走
chat / responses / messages 都会被 `400 ModelProtocolUnsupported` 拒绝。
`POST /v1beta/...` 把请求原样转给上游的 `.../google/v1beta/...`：

| 下游 | 上游落点 |
|---|---|
| `POST /v1beta/models/{model}:generateContent` | `.../google/v1beta/models/{model}:generateContent` |
| `POST /v1beta/models/{model}:streamGenerateContent?alt=sse` | 同路径，SSE 原样转发 |
| `POST /v1beta/interactions`（`stream: true` 走 SSE） | `.../google/v1beta/interactions` |
| `POST /v1beta/...` 的其余方法（`countTokens` / `embedContent` 等） | 同路径，透明转发、不记账 |

`/google/v1beta/...` 是与上游同形的别名，两个前缀等价。查询串原样保留
（`alt=sse` 不会丢），只有客户端用来鉴权的 `key` 参数会被剥掉，不会发往上游。

**客户端配置**（`@ai-sdk/google` 等原生 Gemini SDK）：把 `baseURL` 指到本代理的
`/v1beta`，`apiKey` 填代理访问口令。SDK 默认用 `x-goog-api-key` 传 key，本代理
在 Google 入口同时认 `x-goog-api-key`、`Authorization: Bearer` 与 `?key=` 三种写法，
但都只在本机比对，上游永远使用服务端 key 池里的 key。

上游鉴权默认用 `Authorization: Bearer <池里的 key>`；若上游主机是 Google 官方 API
（`*.googleapis.com`，例如 `UPSTREAM_BASE_URL=https://generativelanguage.googleapis.com/v1beta`），
自动改发 `x-goog-api-key` —— 官方 API 把 Bearer 当 OAuth 令牌，API key 放进去会 401。

```ts
import { createGoogleGenerativeAI } from '@ai-sdk/google'
const google = createGoogleGenerativeAI({
  baseURL: 'http://127.0.0.1:45104/v1beta',
  apiKey: process.env.PROXY_ACCESS_KEY, // 本代理的访问口令，不是上游 key
})
```

```bash
curl http://127.0.0.1:45104/v1beta/models/gemini-4-argon:generateContent \
  -H "Content-Type: application/json" \
  -H "x-goog-api-key: public" \
  -d '{"contents":[{"role":"user","parts":[{"text":"Say hi"}]}]}'
```

记账按 Gemini 的 `usageMetadata` 口径：`promptTokenCount` 为输入（其中
`cachedContentTokenCount` 是缓存命中），输出 = `candidatesTokenCount +
thoughtsTokenCount`，`thoughtsTokenCount` 同时记入 `reasoning_tokens`；
费用来自 `usageMetadata.cost` 与 `usageMetadata.opencode.*`。Interactions API
用 `usage.total_input_tokens / total_output_tokens / total_thought_tokens /
total_cached_tokens` 映射到同一组字段。

---

## 常用配置

### 端口与监听地址

命令行 > 环境变量 > `.env` > 默认值：

```bash
./simple-llm-router --port 45104 --host 127.0.0.1
PORT=45104 HOST=127.0.0.1 ./simple-llm-router
```

| `--host` | 谁能访问 |
|---|---|
| `127.0.0.1`（默认） | 只有本机 |
| `0.0.0.0` | 所有网卡，局域网可访问 |
| `192.168.5.13` | 只那一块网卡 |

默认端口 **45104** 是刻意选的冷门值 —— `8000` / `8080` / `3000` 在多数机器上都被
别的软件占着。被占了就换一个 `--port`；启动会以退出码 1 结束并报出占用端口的进程
（[输出样例](docs/reference.zh-CN.md#端口被占用时)），或者加 `--auto-port` 让它自己找。

### 访问鉴权

每个请求花的都是**你的**额度，所以任何能连上端口的人都在花你的钱。绑到 127.0.0.1
以外之前，先把这一层打开：

```bash
./simple-llm-router --access-key my-secret-token
```

之后客户端必须带 `Authorization: Bearer my-secret-token`。除 `/`（页面本身）和
`/health` 之外都受保护。默认关闭；`--public` 可强制关闭。它只是共享口令白名单，
不是认证系统 —— 真要公网暴露，前面放一个真正的反向代理
（[参考手册](docs/reference.zh-CN.md#部署与访问控制)）。

### 多个 key

```bash
# 一行写完，逗号分隔，几个都行
OPENCODE_API_KEYS=main=oc_sk_aaaa, backup=oc_sk_bbbb, spare=oc_sk_cccc
OPENCODE_KEY_MODE=serial          # 或 balance
```

`serial` 把一个 key 用尽再换下一个；`balance` 把会话固定在某个 key 上，中途换 key
不会毁掉前缀缓存。label 可以省，它只决定面板上怎么显示。

余额不同的号可以给权重，让它们按比例分摊（竖线后是相对权重，余额百分比也行，
只看比例；省略等于 1）：

```bash
OPENCODE_API_KEYS=main=oc_sk_aaaa|40, backup=oc_sk_bbbb|100
OPENCODE_KEY_MODE=balance
```

40 与 100 意味着 `main` 只承接约 28.6% 的会话，`backup` 承接 71.4%。权重变化只
迁移"本该挪动"的会话，其余原地不动 —— 这正是 rendezvous 相比取模的价值。某个号
烧完被上游拒绝后，它的会话会自动迁移给剩下的 key。面板的 Key 表会并排显示
「权重 / 期望占比」，悬停可看实际占比，用来确认配置真的生效了。

写成 `key|0` 表示**停用**这个 key（状态直接是 `已停用`，不参与选 key，面板上点
「启用」后按权重 1 参与）。混合写法要注意：没写权重的项等于 1，在 40/100 旁边
写一个不带权重的 key 只会分到约 0.7% 的流量，要么给它写权重，要么用 `|0` 明确
停用。权重写错（非数字 / 负数 / 超过 1000）不会静默忽略：启动横幅会打出告警，
该项按等权处理。

**必须写在一行里**：`.env` 是逐行解析的，折行会把第二行当成另一个变量，那几个 key
就静默丢了。淘汰由上游判决（`402` / `429` / `401`），冷却时间逐次翻倍，状态重启
不丢 —— [完整规则](docs/reference.zh-CN.md#上游-api-key)。

### 其它上游提供商

不只有 OpenCode 能接。代理转发四套端点：OpenAI Chat Completions
（`/v1/chat/completions`）、OpenAI Responses（`/v1/responses`）、Anthropic
Messages（`/v1/messages`）和 Google Gemini 原生 v1beta（`/v1beta/...`）；
请求体原样转发，不做协议互转。指向提供这些端点的上游即可。两种写法可以混用：
给一个 base 让程序拼出五个端点；某个协议要另指时给它写完整 URL，**显式 URL
优先于拼接结果**。新配置用通用名 `UPSTREAM_*`；老的 `OPENCODE_*` 变量继续有效，
**两者都填时通用名优先**。

```bash
UPSTREAM_BASE_URL=https://api.example.com/v1
UPSTREAM_API_KEY=sk-xxx
UPSTREAM_PROVIDER=auto          # auto / opencode / commandcode / generic，默认 auto
```

接 Command Code Provider API 时直接把 base 指过去即可（base 写到 `/provider/v1`）：

```bash
UPSTREAM_BASE_URL=https://api.commandcode.ai/provider/v1
UPSTREAM_API_KEY=<CMD_API_KEY>
UPSTREAM_PROVIDER=auto          # 自动识别为 commandcode
```

端点拼接规则（`/v1` 这类版本段要写进 base）：

| 端点 | `provider=generic` | `provider=opencode` |
|---|---|---|
| chat | `<base>/chat/completions` | `<base>/openai/v1/chat/completions` |
| responses | `<base>/responses` | `<base>/openai/v1/responses` |
| messages | `<base>/messages` | `<base>/anthropic/v1/messages` |
| google | `<base>`（base 写到 `/v1beta`；`/v1` 会换成 `/v1beta`） | `<base>/google/v1beta` |
| models | `<base>/models` | `<base>/v1/models` |

默认 base 是 `https://opencode.ai/inference/go`，拼出来与升级前逐字一致。
`auto` 按 host 和路径推断 provider：host 是 `opencode.ai` 或路径含
`/inference/go`（尾斜杠可有可无）就用 OpenCode 模板；host 是 `commandcode.ai`
（含子域）就是 `commandcode`（拼接模板与 generic 相同）；否则用通用模板。
`UPSTREAM_CHAT_URL` / `UPSTREAM_RESPONSES_URL` / `UPSTREAM_MESSAGES_URL` /
`UPSTREAM_GOOGLE_URL` / `UPSTREAM_MODELS_URL` 可分别覆盖拼出来的地址（Google 写
v1beta 根地址，如 `.../google/v1beta`）—— 只覆盖写了的那一个，其余仍从 base 推导。

> `UPSTREAM_URL` 是上一版的名字，仍作为**完整 chat 地址**的兼容别名保留；
> `OPENCODE_UPSTREAM` 也照旧按完整地址处理，路径不会被改写。
> `UPSTREAM_BASE_URL` 填成完整 chat 地址时会自动剥掉端点路径并在横幅提示。

**会话头按提供商决定。** OpenCode 用 `x-opencode-session` 命名缓存前缀，必须带；
Command Code Provider API（`/v1/chat/completions`、`/v1/responses`、`/v1/messages`）
用 `CommandCode-Session-Id`，自 2026-12-23 23:59 UTC 起 GOAT / Pro / Max 缺它直接
`400 session_id_required`。两者的头值都是本地按对话推导出的同一个稳定 sid。
通用服务商大多忽略这些头，但也有严格校验未知请求头、直接回 400 的。
`auto` 按地址推断：host 是 `opencode.ai` 或路径含 `/inference/go` 就发
`x-opencode-session`；host 是 `commandcode.ai`（含子域）就发
`CommandCode-Session-Id`；否则不发。显式设置
`UPSTREAM_PROVIDER=opencode|commandcode|generic` 或
`UPSTREAM_SEND_SESSION_HEADER=1|0` 可覆盖，命令行对应 `--session-header` /
`--no-session-header`（对当前 provider 的会话头生效）。

| 用途 | 通用名 | 老名（仍兼容） |
|---|---|---|
| 主地址 (base) | `UPSTREAM_BASE_URL` | — |
| chat 完整 URL | `UPSTREAM_CHAT_URL` | `UPSTREAM_URL`（旧别名）/ `OPENCODE_UPSTREAM` |
| 模型目录 | `UPSTREAM_MODELS_URL` | `OPENCODE_UPSTREAM_MODELS` |
| Responses / Messages | `UPSTREAM_RESPONSES_URL` / `UPSTREAM_MESSAGES_URL` | `OPENCODE_UPSTREAM_RESPONSES` / `OPENCODE_UPSTREAM_MESSAGES` |
| Google v1beta 根地址 | `UPSTREAM_GOOGLE_URL` | `OPENCODE_UPSTREAM_GOOGLE` |
| Key | `UPSTREAM_API_KEY` / `UPSTREAM_API_KEYS` | `OPENCODE_API_KEY` / `OPENCODE_API_KEYS` |
| Key 轮换模式 | `UPSTREAM_KEY_MODE` | `OPENCODE_KEY_MODE` |

### 上游网络代理

上游需要经 Clash 等代理才能访问时，设 `UPSTREAM_PROXY`。它是**上游专用**的 ——
不影响本机监听端口，本机健康检查也不会走代理。

```bash
UPSTREAM_PROXY=http://127.0.0.1:7890        # 或 socks5://127.0.0.1:7890
UPSTREAM_PROXY_ENABLED=1                    # 设 0 临时关掉，不必删地址
```

支持 `http://`、`https://` 与 `socks5://` / `socks5h://`（域名交给代理解析），
带认证写 `http://user:pass@host:port`。不支持的协议或非法端口会告警并按未配置
处理。Clash Verge 的 mixed 端口两种协议都通，任选一种。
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

**连接保活。** 建连后打开 `SO_KEEPALIVE`，让 NAT、防火墙别静默掐掉空闲连接。
`UPSTREAM_TCP_KEEPALIVE=0` 或 `--no-keepalive` 关闭；池内空闲连接默认 90 秒回收
（`UPSTREAM_POOL_IDLE_SECONDS`，`--pool-idle`）。

**建连重试。** 建连阶段失败（连不上本地代理 / CONNECT 握手 / 到目标的 TLS 握手
被断开 —— 请求字节一个都没发出去）会自动换新连接重试，默认 2 次：重试绝对安全，
上游没收到任何字节，不会重复生成、不会重复计费。超时、下游取消、以及拿到连接
之后的失败都不重试。`UPSTREAM_CONN_RETRIES`（`0` 关闭）或 `--conn-retries`。

**上游熔断。** 连续 5 次网络错误 / `502` / `503` / `504` 后进入熔断，默认 15 秒内
**直接**返回 `503` + `Retry-After`，不再打上游；冷却后放一个探测请求，成功即恢复。
`401/402/403/429` 是 key 的问题，交给 key 池淘汰，不触发熔断 —— 一个号被限流
不代表整台上游挂了。客户端自己中断/断开记 `499`，同样不算上游失败、不触发
熔断。`UPSTREAM_BREAKER_THRESHOLD`（0 = 关闭）/
`UPSTREAM_BREAKER_OPEN_SECONDS`，命令行 `--breaker-threshold` / `--breaker-open`。

模型目录端点和 chat 落在同一台机器（同 `host:port`）时**共用同一个熔断器**：上游
整体挂了，聊天快速失败，模型列表也不会每个请求都去撞一次超时 —— 熔断期间直接
回本地缓存。

**池指标。** 面板顶部、`/api/summary` 的 `pool` 字段和 `/health` 里都有：复用率、
失败率（指上游层失败：网络 / 超时 / `502`-`504`）、四类超时计数、熔断状态。排查
弱网先看这里，能区分"慢在建连"还是"慢在上游吐字"。

**HTTP/2 多路复用（开关，默认关）。** 默认只走 HTTP/1.1 连接池。设
`UPSTREAM_HTTP2=1` 或加 `--http2` 后与上游用 ALPN 协商 `h2`，同一上游的并发
请求共享一条 TLS 连接（并发流超过上游 `MAX_CONCURRENT_STREAMS` 上限时会自动
再开新连接）。中间隔着 Clash 的 `HTTP CONNECT` 代理层照样生效 ——
代理只搬 TCP 字节，TLS 与 ALPN 端到端协商；HTTP/3 (QUIC) 走 UDP 用不了。
弱网下要注意：共享一条 TCP 的流会被同一次丢包一起拖住（队头阻塞），所以
默认关闭，建议先单机开启实测对比再决定。开启后可用
`UPSTREAM_HTTP2_PING_SECONDS`（如 40，协议层 PING 帧探活，不耗额度）配合
加长的 `UPSTREAM_POOL_IDLE_SECONDS`（如 300~600）跨思考间隔保住连接，
`UPSTREAM_HTTP2_WRITE_TIMEOUT_SECONDS`（如 30）给半死隧道的写入兜底；
三者默认关闭/15s。开启后**请求体达到 3.5MB 的请求自动走独立的 HTTP/1.1
连接池**，不与其他流共享 h2 连接 —— 含图片的请求也按整体体积判断，几十张
大图的上传不会拖慢并发的小请求（阈值用 `UPSTREAM_HTTP2_LARGE_MB` /
`--http2-large-mb` 调，默认 3.5，`0` = 关闭体积分流）。另有
`UPSTREAM_HTTP3=1` / `--http3` 可改用 HTTP/3（QUIC）：
仅无上游代理的直连部署可用且上游须为 `https://`（配了代理或端点含 `http://`
会被告警并忽略），生效时忽略 HTTP/2 设置，没有自动降级。详见
`docs/reference.zh-CN.md`「HTTP/2」「HTTP/3」。

---

## 故障排查

| 现象 | 多半是 | 怎么办 |
|---|---|---|
| 启动即退出（退出码 1），`端口 ... 无法绑定` | 端口被占 | [结束旧实例或换端口](docs/reference.zh-CN.md#端口被占用时) |
| 启动即退出，`该目录下已有实例在运行` | 同目录跑了两个 | 换目录，或先结束旧实例（`--force` 可强来） |
| 所有请求 `401` | 开了鉴权，口令没带或不对 | 带 `Authorization: Bearer <口令>` |
| 所有请求 `503`，提示没有 key | 池子是空的 | 在 `.env` 里配 `OPENCODE_API_KEY` |
| `503`，带每个 key 的原因 | 所有 key 都在冷却 / 耗尽 / 无效 | 按原因处理，等待或再加一个 key |
| 缓存命中率一直是 0% | prompt 开头有易变文本 | [缓存说明](docs/reference.zh-CN.md#提示词缓存) |
| 通用上游返回 400，提示未知请求头 | `x-opencode-session` 还在发 | 设 `UPSTREAM_PROVIDER=generic` |
| 上游超时 / 连不上，但本机网络正常 | 上游需要代理 | 设 `UPSTREAM_PROXY=http://127.0.0.1:7890` |
| 流式输出中途断掉，记 `504` | 上游超过 idle 超时没有新数据 | 调大 `UPSTREAM_TIMEOUT_IDLE` |
| 所有请求 `503`，提示 `circuit open` | 上游连续失败触发了熔断 | 等 `Retry-After` 秒；持续复现就查上游 |
| 局域网连不上 | 防火墙询问时点了拒绝 | 在防火墙里放行该端口 |

---

## 更多

- **[参考手册](docs/reference.zh-CN.md)** —— 前缀缓存的原理与日志怎么看、完整命令行
  与环境变量、多实例、key 池规则、安全说明、性能数据、已知限制、测试体系
- **[四协议对照](docs/protocols.zh-CN.md)** —— chat / responses / messages / Google v1beta
  的落点、用量字段映射、缓存归属与上游限制，一页看完（含实测数字）
- **`simple-llm-router analyze-cache --hours 24`** —— 从指标库出缓存 miss 归因：
  按原因分类，指出白读了多少 token
- **`simple-llm-router mock`** —— 假上游，不花额度做开发与压测
- **`go test ./...`** —— 全部测试（含端到端：真的构建二进制、两个目录两个端口
  并行跑）；`go test -short ./...` 跳过端到端

## 许可证

MIT，见 [LICENSE](LICENSE)。
