# 四协议对照与实测

[English](protocols.en.md) · **简体中文**

一个页面说清 `chat/completions`、`responses`、`messages` 与 Google Gemini 原生
`v1beta` 四条路径的差异，以及哪些行为是**实测**出来的、哪些是上游的限制。所有数字
都来自真实上游（非 mock），测量时间 2026-12-12，上游 `opencode.ai/inference/go`。

---

## 1. 端点与落点

| 下游 | 上游 | 协议名（记在 `requests.protocol`） |
|---|---|---|
| `POST /v1/chat/completions` | `.../openai/v1/chat/completions` | `chat` |
| `POST /v1/responses` | `.../openai/v1/responses` | `responses` |
| `POST /v1/messages` | `.../anthropic/v1/messages` | `messages` |
| `POST /v1/messages/count_tokens` | `.../anthropic/v1/messages/count_tokens` | 不记账 |
| `POST /v1beta/models/{model}:generateContent` | `.../google/v1beta/models/{model}:generateContent` | `google` |
| `POST /v1beta/models/{model}:streamGenerateContent?alt=sse` | 同路径（SSE） | `google` |
| `POST /v1beta/interactions` | `.../google/v1beta/interactions` | `google` |
| `POST /v1beta/...` 其余方法（`countTokens` 等） | 同路径 | 不记账 |

只做**同协议**转发，不互转。`/google/v1beta/...` 是与上游同形的别名。落点由
`UPSTREAM_BASE_URL` 按 provider 模板拼接，可用 `UPSTREAM_CHAT_URL` /
`UPSTREAM_RESPONSES_URL` / `UPSTREAM_MESSAGES_URL` / `UPSTREAM_GOOGLE_URL`（Google
写 v1beta 根地址）/ `UPSTREAM_MODELS_URL` 分别覆盖（显式值优先；老的
`UPSTREAM_URL` / `OPENCODE_UPSTREAM*` 仍兼容）；同主机共用一个连接池，
代理由 `UPSTREAM_PROXY` 统一控制。Google 入口的查询串原样保留（`alt=sse` 不丢），
只有客户端用来鉴权的 `key` 参数会被剥掉。

## 2. 请求体改了什么

除下面两处，请求体逐字节透传（`internal/server/server_test.go` 里的协议用例断言整包相等；Google 请求体同样逐字节透传）：

- `session` / `session_id` 字段会被当作会话覆盖消费掉并剥离（本代理的扩展）
- `stream_options.include_usage` **只**往 chat 注入；另两条协议塞进去会被上游拒

没有这两处改写时，原始请求体字节**原样送出**；需要改写时也按 `json.Number`
保留数字字面量，`>2^53` 的大整数（如 `seed`）不会经 float64 失真。

响应侧一律原样回传，包括 SSE 的 `event:` 名与分帧。

所有 POST 入口（四套生成协议、`count_tokens`、`/api/*`）还要求
`Content-Type: application/json`，且若带 `Origin` 必须与请求 `Host` 同源
（否则 `415` / `403`）——防止任意网页用 `text/plain` 简单请求跨站消耗额度。

### 2.1 请求头：只透传四个

上游请求头由代理自己拼（`Authorization` 用池里的 key —— Google 协议直连
`*.googleapis.com` 时改用 `x-goog-api-key`，`Accept` 按是否流式，
`Accept-Encoding: identity` 为了不让压缩打乱 SSE 分帧）。除此之外**只**从下游
透传这四个：

| 头 | 为什么必须透传 |
|---|---|
| `anthropic-version` | Messages API 的协议必填项。丢了，严格的上游直接 400 —— 实测 `amr-link` 就是这个行为，整条 `/v1/messages` 会完全不可用 |
| `anthropic-beta` | 功能开关。丢了不报错，只是新特性静默失效，更难查 |
| `openai-beta` | 同上，Responses API 的 beta 特性 |
| `x-goog-api-client` | Google SDK 的客户端标识，仅作诊断用 |

Google 入口的访问口令还接受 `x-goog-api-key` 头与 `?key=` 查询参数（`@ai-sdk/google`
与 curl 的默认写法）；它们只在本机比对，不会透传到上游。上游鉴权用服务端 key 池里
的 key：OpenCode 网关与通用中转站走 `Authorization: Bearer`；上游主机是 Google 官方
API（`*.googleapis.com`）时改发 `x-goog-api-key` —— 官方 API 会把 Bearer 当成 OAuth
令牌，API key 放进去直接 401。

客户端没带 `anthropic-version` 时，`/v1/messages` 与 `/v1/messages/count_tokens`
会补上协议默认值 `2023-06-01`（这个头的取值本就是固定常量，补它不改变语义，
只是把"必定 400"变成"能通"）。

其余一律不透传：`Authorization` / `x-api-key` 由服务端持有，绝不能让客户端覆盖；
`Content-Type` / `Content-Length` / `User-Agent` / `Accept` 由代理决定。


## 3. 用量与费用字段

| 内部字段 | chat | responses | messages (Anthropic) | google (Gemini) |
|---|---|---|---|---|
| `prompt_tokens` | `prompt_tokens` | `input_tokens` | `input + cache_read + cache_creation` | `promptTokenCount` / `total_input_tokens` |
| `cached_tokens` | `prompt_tokens_details.cached_tokens` | `input_tokens_details.cached_tokens` | `cache_read_input_tokens` | `cachedContentTokenCount` / `total_cached_tokens` |
| `output_tokens` | `completion_tokens` | `output_tokens` | `output_tokens` | `candidatesTokenCount + thoughtsTokenCount` / `total_output_tokens + total_thought_tokens` |
| `reasoning_tokens` | `completion_tokens_details.reasoning_tokens` | `output_tokens_details.reasoning_tokens` | `output_tokens_details.thinking_tokens` | `thoughtsTokenCount` / `total_thought_tokens` |
| 费用 | `cost` / `opencode.{list_cost,allowance,billing_source}` | 同左 | 同左 | `usageMetadata.cost` / `usageMetadata.opencode.*`（interactions 在 `usage` 里） |

**Anthropic 的坑**：`input_tokens` 只是**没命中缓存的剩余部分**。实测一条命中缓存的
请求 `input=13 / cache_read=5411`，直接把 `input_tokens` 当输入会算出 **41623%**
命中率；求和后是 5424 / 5411 = 99.8%。

流式用量位置也不同：chat 在带 `usage` 的数据帧，responses 在 `response.completed`
的 `response.usage`，messages 在 `message_delta.usage`（`message_start.message.usage`
只有 token，没有费用块），Google generateContent 在最后一个数据块的 `usageMetadata`，
interactions 在 `interaction.completed` 事件的 `interaction.usage`。

## 4. 缓存归属（最反直觉的一条）

同一份 body、只换 `session` 覆盖：

| 协议 | 同 sid 第二次 | 换 sid，内容一字不差 |
|---|---|---|
| `chat/completions`（prompt=3235） | `cached=3200` | **`cached=0`** |
| `responses`（input=3705） | `cached=3584` | **`cached=0`** |
| `messages`（带 `cache_control`） | `cache_read=2503` | **`cache_read=2503`** |

- **chat / responses 的上游缓存按 session 命名**：sid 一变，同样的内容也 miss。
- **messages 按 `cache_control` 断点的内容走**：换 sid 不影响命中。

推论：

- `x-opencode-session` 是**准入与路由**必需（缺了直接 `400 MissingSessionID`
  「cannot be routed efficiently」），不是缓存键本身。
- 只有 chat / responses 会出现"换会话 → 那一轮 miss"；messages 不会。
- 工具调用 id 变化会换 sid（历史在第 2 条分叉），但**代价只是尾部新增内容**：
  实测换 id 后断点之前的 2503 token 依然命中（`cache_read=2503`）。

## 5. 会话识别（sid 怎么来的）

四套协议的 `input[]` / `content[]` / Gemini `contents[]` 都被投影成 chat 形状的消息列表，再走同一套前缀
指纹：

- `reasoning`（responses）与 `thinking` / `redacted_thinking`（messages）**跳过** ——
  它们带每轮都变的密文，参与指纹会让会话每轮漂移
- `tool_use` / `tool_result` 映射成 `tool_calls` / tool 消息，工具回环在指纹里可见
- 图片块归一成 `image_url`（`data:` URL），否则两张不同截图指纹相同
- 系统提示里的日期/时间被 `_normalize` 抹平：实测"只差几分钟""差一天"仍是同一会话

重试、手动停止后重发、重新生成都**保留前缀**，因此 sid 不变；只有历史中某条
`tool_call id` 变了才算新分叉。

### 5.1 默认改成按客户端的 `X-Conversation-ID` 定键

上面那套指纹有个结构性缺陷：**指纹就是键**。上游按 sid 分缓存命名空间，于是
"指纹变了"等于"换了一段对话"，整段全价重读。而最常见的两种变化跟对话内容无关：

- **重启**：前缀表只在内存（`_records`，默认 1024 条）。每次重启，活跃会话的第一条
  请求都会现造新键。实测一次部署重启，三个会话合计 **$0.0446**。
- **内容改写**：改一张图（重新编码）、改一句 system-reminder、工具结果重排，都会让
  早期某条消息的指纹变，前缀掉到分叉点，键也跟着换。12-12 的 27 次冷启动里，77%
  属于这一类。

WorkBuddy 每个模型请求都带 `X-Conversation-ID`（同一会话内恒定），所以默认
`--session-mode conv`：

```
sid = "ses_" + sha256("conv:" + X-Conversation-ID)[:32]
```

纯函数 —— 重启不失忆，历史中段改写也不换命名空间（没被改到的那段前缀照样命中）。
前缀匹配仍然在跑，只是不再决定 sid，`match_len` 照旧输出。

三个边界，都很关键：

- 没带这个头的客户端（原生 opencode、curl、任意普通 SDK）自动退回 `prefix`，
  并且**重启后也能把同一个会话说回来**：库里有一张 `session_prefix` 表，
  每条会话只存一份前缀链摘要（`H(k) = sha(H(k-1)|msg_k)`，约 60 字节），
  重启后拿请求自己算一遍摘要就能认出"这段前缀是那个会话的"。没有它，重启后
  第一条请求会整段重新哈希出一个新 sid，白读一整段上下文。
  只有 1 条消息（system prompt）不算证据 —— 同一个客户端的每个会话开头都一样。
- **不用** `X-Parent-Conversation-ID` 当键。子代理 / team / 压缩虽然带父 id，但它们的
  第一条消息是自己的 system prompt，父的缓存服务不了它们（实测子代理首轮 24,822
  token 只命中 512），指到父上只会把父的热缓存挤掉。
- 子代理 / team / 压缩本身仍然冷启动 —— 内容是新的，换键救不了；这是设计成本，
  不是键的问题。

## 6. 上游的限制（与本代理无关，但会撞到）

| 限制 | 表现 |
|---|---|
| 不存响应 | `store: true` 与 `previous_response_id` 一律 400，必须每轮重发完整历史 |
| 思考不能关 | messages / responses 传 `reasoning_effort: "none"` → 400 `Thinking cannot be disabled` |
| 输出下限 | `max_output_tokens` < 16 → 400 `must be >= 16` |
| 地区限制 | `beam-contributor`、`jev-1.14`、`muse-ember-1.1-free`、`muse-spark-1.2/1.3` → 403 `RegionError` |
| 协议限制 | `gemini-decision-1`、`gpt-6-luna-decision` → 400 `ModelProtocolUnsupported`；`gemini-4-argon` 只支持 Google 原生 v1beta（`generateContent` / `interactions`），打 chat / responses / messages 同样 400 |
| chat 翻译会坏工具结果 | Responses 实现的模型（`subq-savant` 系列）在 chat 二阶必 400 `input/N/output: must be string...`，必须走 `/v1/responses` |

## 7. 怎么自己复现

```bash
go test -run "Protocol" ./internal/server  # 路径/透传/用量/首字/投影
                                          # 以及 count_tokens 与缓存求和
```

缓存归属那几张表需要真实上游，用 `.env` 里的 key 直接打代理即可：把同一份 body 发
两次、第二次改 `body.session`，对比响应里的 `cached_tokens` / `cache_read_input_tokens`。
