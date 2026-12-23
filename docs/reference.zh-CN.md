# 参考手册

[English](reference.md) · **简体中文**

这些内容从 [README](../README.zh-CN.md) 里搬出来，以免首页太长：上游 key 池与
部署的完整规则、前缀缓存的原理和日志怎么看、故障排查的详细说明、性能数据、
安全说明、完整命令行参数，以及测试体系是怎么搭的。

只想跑起来、接上客户端、看懂看板的话，看 [README](../README.zh-CN.md) 就够了。

## Contents

- [四协议对照与实测](protocols.zh-CN.md) —— chat / responses / messages / Google v1beta 的差异
- [请求头是怎么加上的](#请求头是怎么加上的)
- [上游 API Key](#上游-api-key)
- [部署与访问控制](#部署与访问控制)
  - [多实例：一个目录一个实例](#多实例一个目录一个实例)
  - [自动选端口](#自动选端口)
- [提示词缓存](#提示词缓存)
- [日志与报告](#日志与报告)
- [故障排查](#故障排查)
- [性能](#性能)
- [安全说明](#安全说明)
- [已知限制](#已知限制)
- [特别之处](#特别之处)
- [命令行与环境变量](#命令行与环境变量)
- [开发与测试](#开发与测试)
- [参与贡献](#参与贡献)

---

## 特别之处

四协议透传和看板属于通用能力，不在这里重复。下面四件是这个项目真正花力气的
地方，也是它和"随便一个反向代理"的区别：

| 能力 | 一句话 | 细节 |
|---|---|---|
| **OpenCode/Command 专项支持自定义 session 头** | `x-opencode-session` / `CommandCode-Session-Id` 四种派生模式，重启后仍认得出同一个会话 | [请求头是怎么加上的](#请求头是怎么加上的) |
| **弱网优先** | 建连 / 首字 / 流内 idle 三段独立超时，按 host 熔断，流内看门狗 | [超时按阶段拆开](#超时按阶段拆开) |
| **连接复用** | keep-alive 池 + TLS 会话票据，重连不必完整握手 | [连接保活与连接池](#连接保活与连接池) |
| **上游代理** | HTTP CONNECT / SOCKS5（含认证），直连抖动时换稳定出口 | [代理怎么走](#代理怎么走) |

四件都不是"配置一下就有的"：会话键要能在重启后重新认出同一段前缀，超时要能
说清卡在哪一段，连接复用要保证"重试不会重复计费"，代理要能把 TLS 握手也带进
隧道。细节都在后面的小节里。

---

## 请求头是怎么加上的

每个出站请求头都从零拼，会话 id 也在本地算出来：

```go
h := map[string]string{
    "Authorization":   "Bearer " + key,
    "Content-Type":    "application/json",
    "Accept":          accept,          // 流式: "text/event-stream, application/json"
    "Accept-Encoding": "identity",
}
for k, v := range opts.ClientHeaders {  // 默认: OpenCode CLI 的指纹（UA + 两个 x-opencode-*）
    h[k] = v
}
if opts.SendSessionHeader {
    h[opts.SessionHeaderName] = sid  // opencode: x-opencode-session; commandcode: CommandCode-Session-Id
}
```

（Google 原生协议直连 Google 官方 API（`*.googleapis.com`）时，鉴权头是
`x-goog-api-key: <key>` 而不是 `Authorization: Bearer` —— 官方 API 把 Bearer 当
OAuth 令牌，API key 放进去会 401；OpenCode 网关与通用中转站仍是 Bearer。）

三件事让它成立：

1. **id 是推出来的，不是随手编的。** 对 messages 做前缀链指纹，一段对话得出一个
   id，并且跨轮次、跨模型切换保持不变。这里最容易做错：每个请求塞一个新
   随机 id，日志上看着毫无问题，命中率照样是 0 —— 那等于告诉上游「每一轮都是
   新对话」。
2. **重试换 key 时也照带。** 一个 key 失效、同一个请求交给下一个 key 时，头会连同
   同一个 `sid` 重新拼一遍 —— 换 key 不该看起来像换了段对话，否则正好把要保住的
   前缀扔掉。
3. **整套头是替换，不是合并。** 进来的请求头一个都不透传。把客户端的
   `Accept-Encoding: gzip` 合并进去，`identity` 就悄悄失效了（delta 变成一阵一阵
   地到）；把它的 `Authorization` 合并进去，等于把访问口令发到上游线上。进来的
   请求只被读四样：`Authorization`（鉴权）、`Content-Type` 与 `Origin`（跨站
   防护）、`Content-Length`（校验并读取 body）。

其余几个头也是写死而不是转发的 —— `Accept` 明确声明 SSE，免得上游回一个先得整体
读出来的缓冲 JSON；`User-Agent` 固定下来，这样不管用哪个 SDK，上游看到的都是同一个
客户端身份。


### 客户端身份：默认装成 OpenCode

上游是按"客户端指纹"决定要不要服务的，所以出站身份不是小事。默认发出去的是
OpenCode CLI 的形状 —— 这是唯一被 opencode.ai 无条件接受的客户端，也是这个代理
存在的理由。

`--client-identity` 换成别家（`PROXY_CLIENT_IDENTITY` 等效）：

| 预设 | User-Agent | 附带指纹头 | 依据 |
|---|---|---|---|
| `opencode`（默认） | `opencode/latest/2.1.4/cli` | `x-opencode-client: cli`、`x-opencode-project: global` | 抓包实测 |
| `claude-code` | `claude-cli/2.1.327 (external, cli)` | `x-app: cli`、`anthropic-dangerous-direct-browser-access: true` | 抓包 / 公开逆向 |
| `codex` | `codex_cli_rs/0.177.4` | `originator: codex_cli_rs`、`version: 0.177.4`、`openai-beta: responses=experimental` | 官方常量 + 抓包 |
| `cursor` | `Cursor/1.0.3` | — | 社区实测可用 |
| `cline` | `Cline/3.0.74` | — | 社区实测可用 |
| `roo-code` | `Roo-Code/3.0.0` | — | 社区实测可用 |
| `kilo-code` | `kilo-code/7.8.27` | — | 社区实测可用 |
| `pi` | `pi/1.5.2 (darwin; node; arm64)` | — | 社区实测可用 |
| `omp` | `omp/18.22.2` | — | 社区实测可用 |
| `trae` | `Trae/1.0.0` | — | 客户端 token 已确认，版本号为占位 |
| `qoder` | `Qoder/1.0.0` | — | 同上 |
| `codebuddy` | `CodeBuddy/1.0.0` | — | 同上 |
| `workbuddy` | `WorkBuddy/1.0.0` | — | 同上 |
| `antigravity` | `Antigravity/1.0.0` | — | 同上（别名 `agy`） |

另有三个非预设值：`generic`（只报本程序自己的 UA）、`custom`（完全由你写）、
`auto`（`provider=opencode` 时用 opencode，否则 generic）。别名 `cc` / `claude`
→ `claude-code`，`roo` → `roo-code`，`agy` → `antigravity`。

只换版本号是最常见的用法 —— 预设的指纹头保留，UA 换掉：

```bash
# 本机 claude 升级了, 只改版本
--client-identity claude-code --client-ua "claude-cli/2.2.0 (external, cli)"

# 在预设之上再加自己的标识（也可能被上游当未知头, 视网关而定）
--client-identity trae --client-header "x-org: acme"
```

**两条硬规则**，写代码时就挡住了：

- `Authorization` / `x-api-key` / `api-key` 不能出现在身份头里。上游 key 永远由
  服务端 key 池决定 —— 否则等于把口令交给客户端，并绕过 key 淘汰。
- `Host` / `Content-Length` / `Transfer-Encoding` / `Accept-Encoding` / `Content-Type`
  也不能改。它们由连接与请求体决定，写死只会 400 或让 SSE 被压缩。

**该不该装** 值得自己判断：伪装会把配额、风控、限流算在一个你并不拥有的客户端
名下。只对你确实有权访问的上游这么干；上游明确要求"用自己的 UA 标识"时（例如
OpenCode Go 的文档就这么写），用 `--client-identity generic` 更合适。

### 代价

它不是透明透传，也不该被说成透明透传。客户端本来可能想带的头 —— trace id、组织
id、某个自定义的 `OpenAI-Beta` 开关 —— 都过不了这一跳。真需要送到上游，就得加进
上面那个字典。

---

## 上游 API Key

### 单个 key

```bash
OPENCODE_API_KEY=oc_sk_xxxx
```

### 多个 key

一个 key 够用，直到它在中途被用完。代理可以同时持有多个 key，按两种策略轮换
（`--key-mode` / `OPENCODE_KEY_MODE`）：

| 模式 | 行为 | 适合 |
|---|---|---|
| `serial`（默认） | 永远先用配置里的第一个，用尽才换下一个 | 每个号有月度额度，想一个一个烧完 |
| `balance` | 按**会话 id** 哈希固定到某个 key（rendezvous 哈希） | 想用多个号叠吞吐，又不想伤缓存 |

`balance` 故意**不是**轮询。上游是**前缀缓存**，一个会话中途换 key 等于换掉
整段前缀，那一轮费用会涨 5–25 倍。rendezvous 哈希让会话固定在一个 key 上；
某个 key 掉线时，只有原本落在它上面的会话会迁移，其他会话原地不动。

#### 权重（余额不同的号）

余额不一样时，让它们按比例分摊，而不是 1:1 平分。写法是在 key 后面加 `|权重`
（相对值，余额百分比也能直接写，只看比例；省略等于 1）：

```bash
OPENCODE_API_KEYS=main=oc_sk_aaaa|40, backup=oc_sk_bbbb|100
OPENCODE_KEY_MODE=balance
```

算法是**加权 rendezvous**（weighted HRW）：`score = ln(h) / w`，其中
`h = hash(kid|sid) / 2^64 ∈ (0,1)`，取最高分的 key。h 均匀分布时，key i 胜出的
概率正好是 `w_i / Σw`，所以 40:100 对应 28.6% / 71.4% 的会话。两个性质值得记：
- **权重变化只迁移该迁移的会话**：把权重从 1:1 改成 4:1 时，留在原 key 的会话
  仍然是同一个 key，不会整片重排（取模会，那等于把缓存全部作废一轮）。
- **权重都为 1 时选出的 key 与老版本逐位一致**（ln 单调，排序不变），升级不改行为。

`|0` 是**停用**语法：该 key 初态即 `已停用`，不参与选 key（serial / balance 都
适用），期望占比为 0；面板上手动「启用」后按权重 1 重新参与分流。混合写法要
留意：没写权重的项等于 1，在 40/100 旁边加一个不带权重的 key 只分到约 0.7%
流量 —— 要给它显式权重，或写 `|0` 停用。

权重写错（非数字 / 负数 / 超过 1000）不会静默忽略：启动横幅会打出告警，该项按
等权处理，key 本身保留（不会把 `|abc` 拼进 key 导致每次 401）。`serial` 模式不
看权重数字，但 `|0` 停用仍然生效。

面板的 Key 表新增「权重」列，显示相对权重 + 期望占比，悬停给出**实际**占比
（按请求数估），配错或某个 key 一直在冷却都能马上看出来。

在 `.env` 里配置（逗号分隔，`label=key` 里的 label 可省，数量不限）：

```bash
OPENCODE_API_KEYS=main=oc_sk_aaaa, backup=oc_sk_bbbb, spare=oc_sk_cccc
OPENCODE_KEY_MODE=serial
```

`.env` 是一行一个变量的，所以整串必须写在同一行 —— 折行会把第二行当成另一个变量，
那几个 key 会被静默丢掉。真正的换行只在变量由 shell 或 CI 直接设置时才生效
（`_split_key_specs` 同时按逗号和换行切分，正是为了这种场景）。

label 就是面板上显示的名字，只能是 1–32 个字母、数字、`_`、`.` 或 `-`。key 本身
可能带 `=`（base64 补齐），所以 `label=key` 的切分很保守 —— 只有「前缀像标签、
后半段足够长、且后半段不以 `=` 开头」时才当分隔符；其余情况整串都是 key，
`oc_sk_abc==` 不会被切坏。

也可以在命令行上给，可重复：

```bash
simple-llm-router --api-keys main=oc_sk_aaaa --api-keys backup=oc_sk_bbbb \
                  --api-keys spare=oc_sk_cccc
```

原有的 `OPENCODE_API_KEY` 仍然有效，会被当成「只有一个 key 的池」，老配置不受
影响。

### 淘汰由上游判决，不靠猜

| 上游返回 | 状态 | 处理 |
|---|---|---|
| `402`，或错误体里提到 quota / balance / credit 的 `429` | `exhausted` 额度耗尽 | 长冷却：15 分钟起，逐次翻倍到 6 小时 |
| 不含上述字样的 `429` | `cooling` 限流冷却 | 短冷却：20 秒起，逐次翻倍到 10 分钟 |
| `401`，或不含额度字样的 `403` | `invalid` 无效 | 冷却 6 小时 |
| 其他（`5xx`、超时、断连） | 不变 | 是上游出问题了，不是 key 的问题 |

冷却到期的 key 不会立刻被当成健康：它会进入**待验证**，只放行一次试探请求，
成功才转回 `active`，再失败就换更长的冷却。状态会持久化进 `metrics.db`，
重启不会把一个已被上游拒绝的 key 重新复活。

请求撞到失效的 key 时，会在**同一次请求内**换下一个 key 重试。这里安全的原因
是 `401/402/403/429` 都发生在生成之前，上游没有产出 token，不会二次计费。
换 key 的次数上限是 `min(3, 池子大小)`，全挂的池子快速失败，而不是把上游打满。
配了三个以上 key 时，单次请求最多只走其中三个，其余的由后续请求用到。

### 上游 key 不从客户端来

这条规则没有例外：`X-Upstream-Key` 这类头一律忽略，`Authorization` 在任何
模式下都不是上游 key。出站的每一个头都是从零拼的（见
[请求头是怎么加上的](#请求头是怎么加上的)），所以不存在任何路径能让客户端的值变成
上游 key。

为什么这么死板 —— 一旦允许客户端带 key，`Authorization` 在不同配置下就有了
两种含义，失败方式都很难看：访问口令被转发到上游（泄露），或者多 key 池悄悄
没被用上。一个含义比那点灵活性值钱。

顺序固定：

1. 每个请求都由服务端池里的 key 服务。
2. 池子空着就返回 `503` 并说明原因。这是服务端没配置，不是客户端的问题，
   状态码也如实体现这一点。
3. 如果开了访问鉴权，先要过口令这一关；错误或缺失返回 `401`。

**这里从不校验 key 的格式。** 上游可能是别的服务商，key 长什么样由
**那个服务**决定，在这里判断只会产生假阴性。key 不对就是上游返回 `401`，
代理如实透传，你看到的是上游的原话。

> **升级提示**：以前在客户端里填过上游 `oc_sk_...`（或发过 `X-Upstream-Key`）
> 的，那些值现在会被忽略而不是被使用。请把 key 挪到 `.env`。池子空着时返回
> `503`，不会再有「看起来正常但请求全挂」的中间状态。

### 面板上

新的 **上游 Key** 表列出每个 key 的掩码、状态、冷却倒计时、请求/token/额度
用量、最近使用时间与最近错误，并带启用/停用按钮。请求明细多了一列 `Key`，
工具栏的筛选（以及 CSV 导出）可以只看某个 key。

**速度有两个口径，并列成列**：`解码 t/s` = 输出 ÷ 生成耗时，
`端到端 t/s` = 输出 ÷ 总耗时。前者是模型吐字能力，跨上游可比；后者含首字等待，
是用户真正感到的那个数。实测首字能占一半墙钟时间，两者差近一倍，所以谁都不能省
—— 只留解码会被当成虚高，只留端到端则分不清“慢在首字”还是“慢在吐字”。

生成耗时的口径是**首条有内容的 SSE 行 → 末条有内容的 SSE 行**，既不含首字等待，
也不含结尾 `finish_reason` / `[DONE]` 的收尾、尾帧合并的 200ms 宽限、以及写回
下游时被慢客户端拖住的时间 —— 这三样都不是“模型在吐字”。

**整段一次性下发时不报解码速度**：短回复常被上游攒到最后一次性下发（实测
`deepseek-v4.1-flash-eco` 54 token / 23ms 会算出 2354 t/s，而同模型长回复稳定在
180~200 t/s）。只有一个内容帧、或者算出的速度超过 **500 t/s**（每 token 2ms，
任何真实模型单流都做不到），就判定分母只是“下发时长”，`speed_tps` 不落库、
面板显示 `—`（悬停提示“上游未逐步下发”），`端到端 t/s` 照常给出。
摘要、逐模型、逐 key 三处聚合与逐请求明细共用同一个 500 阈值。

非流式请求没有可观测的首字时刻（拿到就是完整结果），写入时 `ttft = gen = 总耗时`，
于是这两列数值相同 —— 那不是算错，是这种请求只有端到端一个可解释的量。

请求明细每行末尾还有一个**复制按钮**：点一下把这条请求的关键信息（时间、
会话 sid、prompt/cached、命中率、成本、耗时、错误，以及一条能直接在
`cache.log` 里定位到那一行的 `grep` 命令）复制成一段文本，直接粘给 agent
就能开始查「这一轮为什么没命中缓存」。复制优先用浏览器的异步剪贴板接口；
从局域网 `http://192.168.x.x` 打开面板时浏览器不给 `navigator.clipboard`，
面板会自动回退到旧接口 —— 不需要 HTTPS，也不需要额外授权。

**深色 / 浅色主题**：所有颜色都是 CSS 变量，右上角按钮只改 `<html data-theme>`，
选择记在 `localStorage`；默认跟随系统 `prefers-color-scheme`，也可以用
`?theme=light|dark` 固定（分享链接、截图时有用）。页头 `h1` 只写一次产品名，
实例名放进浏览器标签标题 —— 同一台机器开多个面板时，标签页比页内的小字更容易分辨。

**请求明细分页**：默认每页 50 条，标题右侧有上一页/下一页，并显示
「第 x / y 页 · 共 N 条」。工具栏的时间范围、模型、状态、Key 四个筛选
都会同时作用于明细和总数（`/api/requests` 的 `hours` / `offset` 参数，
总数走 `X-Total-Count` 响应头 —— 返回体仍然是数组，老脚本不受影响）。

这一条不是可选的锦上添花：早期版本固定 `limit=200` 且忽略时间范围，
记录一多，早期请求就被挤出窗口。曾经有一个模型的 19 条记录全部落在最近
200 条之外，面板上看起来像「这个模型从来没被请求过」。

### Agent 列：把一张混在一起的账单拆开

请求明细的 `Agent` 列来自客户端的 `X-Agent-Type`，用来区分**这一轮是谁发的**。
四种形态的缓存行为差一个数量级，混在一起看只会得出「命中率不稳定」这种结论：

| 标签 | 含义 | 典型代价 |
|---|---|---|
| `main` | 主会话，正常追加 | 稳态 98–99% 命中 |
| `subagent` | 子代理，自带 2 条消息 | 首轮 ~25k 冷启动，约 $0.002 |
| `team` | 团队成员，首轮灌整份共享 transcript | 340k+ 冷启动，约 $0.03 |
| `compacting` | 压缩调用，读全文再摘要 | 388k，约 $0.04 |

同一列还会并排显示三个**看起来像 miss、其实不是**的标记：

- **`首`** —— 该会话的第一条请求。上游缓存按 session 命名，新会话没有可复用的
  前缀，`cached=0` 是物理必然，不是缓存被破坏。
- **`回退`** —— 本轮历史比同会话上一轮**短**（会话回退 / 历史被截断）。`cached`
  的绝对值必然下降，但前缀是完整的，所以这一轮仍然命中，不该记成 miss。
- **`压缩`** —— 客户端在这个会话里**原地压缩**了上下文：把几十万 token 的历史
  换成一条 `<system-reminder data-role="compact-summary">` 摘要，插在 system
  prompt 之后，但会话 id 没变。于是同一个缓存命名空间里的前缀被改写，上游只剩
  压缩点之前的部分（通常是那一大块系统提示）还能命中。实测两次都是命中 33,536
  token、总 prompt 约 223k——命中率 15%，但这不是缓存坏了，也没有任何键能救。

三个标记的判据都来自服务端而非浏览器：`首` 由指标库里该 sid 是否已有记录决定
（重启不会把老会话重新标成首轮），`回退` 与 `压缩` 由缓存诊断的前缀比对决定
（压缩看的是分叉点那条消息里有没有 `compact-summary` 标记）。CSV 导出同样带
`Agent` / `首轮` / `回退` / `压缩` / `空闲min` 五列，复制出来的文本里则是一行
`来源`。

还有第四个标记 **`闲 45m`（空闲过期）**：这一轮是隔了几十分钟才回来的，内容和键
都没变，是上游把缓存块丢了。判定要求三条同时成立：与上一轮相隔 **≥ 30 分钟**、
前缀一条都没被改写、命中相比上一轮掉了九成以上。只有判定真的成立时才会把
`idle_min` 写进请求行；重启后正常命中的续轮即使隔了 30 分钟以上，也不会被
面板、CSV 或 `analyze-cache` 标成"缓存已过期"。间隔的出处有两种：

- **内存基线还在**（进程没重启）：`_last_meta` 里记着上一轮的比对时刻，直接相减；
- **内存基线丢了**（重启 / LRU 淘汰）：回查指标库里该会话的上一轮。没有这次回查，
  它只会被写成 `首`——一个已经跑了 485 轮的活会话被报成"全新"——而真正的原因
  （上游 TTL 到期，见[提示词缓存](#提示词缓存)）就彻底看不见了。

两条路径都不能省。少了后一条，重启后的第一条永远报"首轮"；少了前一条，进程一直
不重启的话，长会话每搁一小时回来一次就被记成 `cached 下降 → 前缀部分失效`，
把正常的 TTL 到期当 bug 查。

---

---

## 部署与访问控制

### 端口与监听地址

两者都可以配置，命令行 > 环境变量 > 默认值：

```bash
simple-llm-router --port 45104 --host 127.0.0.1     # 命令行
PORT=45104 HOST=127.0.0.1 simple-llm-router         # 环境变量（.env 里也行）
```

| `--host` | 谁能访问 | 说明 |
|---|---|---|
| `127.0.0.1`（默认） | 只有本机 | 最安全。单机自用就用它 |
| `0.0.0.0` | 所有网卡，局域网可访问 | 想让手机、另一台机器用就绑这个 |
| `192.168.5.13` | 只那一块网卡 | 多网卡时精确指定 |

默认端口是 **45104**，刻意选的冷门值。`8000`、`8080`、`8787`、`3000` 是各种
开发工具的常驻默认端口，撞上之后报的只是 "address already in use"，很难联想
到是别的软件占着。45104 也避开了 49152+ 的临时端口段（那里由系统随机分配，
更容易被抢）。端口被占用时换一个即可，不用改代码，见
[端口被占用时](#端口被占用时)。

绑到非回环地址时，启动横幅会直接打出**本机的局域网地址**，抄给客户端就能用：

```
[proxy] 监听     http://192.168.5.13:45104   (v1.4.0 / sqlite)
[proxy] 绑定     0.0.0.0:45104 (对外可访问)
[proxy] 实例     work · /home/me/simple-llm-router
```

### 多实例：一个目录一个实例

同一个二进制可以在不同的目录里同时跑很多份，各自一份 `.env`、一份
`metrics.db`、一个端口，互不干扰。这是"多套上游 / 多套账号并存"和"测试环境
别污染生产数据"的最低成本做法。

身份的边界是**目录**，不是进程，也不是端口：

| 东西 | 位置 | 为什么 |
|---|---|---|
| `.env` | `<dir>/.env` | 每个实例可以接不同的上游、用不同的 key |
| 指标库 | `<dir>/metrics.db` | 请求明细与会话摘要都在这里，混在一起就分不清是谁的账 |
| 实例登记 | `<dir>/.instance.json` | 记录 pid / 端口 / 启动时间，用来发现"同目录已有实例" |
| 日志 | `--log-file` 指定的路径 | 建议也放在实例目录下 |

**同一个目录不允许两个实例。** 两个进程共用一个 `metrics.db` 时 SQLite 不会
报错（它只是让写者排队），但结果是两边的请求混在一张表里、会话 id 互相串号、
面板上分不清是谁的数据 —— 这种"能跑但账目全乱"的状态比启动失败糟得多。所以
启动时会先读 `.instance.json`：同目录已有活实例就拒绝启动（退出码 1），并
说明是哪个 pid、哪个端口。确实要共用一份库时加 `--force`。

```bash
# 实例 A：接正式账号，端口 45104
cd ~/svc/opencode-proxy && simple-llm-router --name prod

# 实例 B：另一个目录、另一套 key、另一个端口
cd ~/svc/opencode-proxy-test && simple-llm-router --name test --port 45204

# 也可以显式指定目录，不必 cd
simple-llm-router --dir ~/svc/opencode-proxy-test --port 45204
```

两个实例在面板上不会认错：`/health` 的 `instance` 字段、`/api/summary` 的
`instance` 块、以及面板顶部那枚 `实例 <name>:<port>` 标签都带着身份。端口冲突
报告里也会直接写出占用者的实例名与目录。

> 目录默认是**当前工作目录**，不是二进制所在目录。这一点是刻意的：把同一个
> 二进制放进 PATH 或复制到几个目录里，各自跑起来天然互不干扰。用
> "二进制所在目录"当前缀会让所有实例抢同一份 `metrics.db`。

### 自动选端口

端口被占用时默认是失败退出（并报出占用者）。想让它自己找：

```bash
simple-llm-router --auto-port                    # 从 --port 起向上找
simple-llm-router --auto-port --auto-port-span 50
```

实际使用的端口会写进 `.instance.json`，横幅上也会打印
（`端口 45104 被占用 (in use), 自动改用 45105`）。客户端配置需要跟着改 ——
所以这个开关适合"先跑起来再说"的场景，长期部署还是建议固定端口。

`--port 0` 是另一回事：它让系统直接分配一个空闲端口，不往上顺延。适合临时
试跑或者跑一次性的集成测试 —— 端口从 `.instance.json` 和横幅里读。

### 访问鉴权

现在每个请求花的都是**你的**额度，所以任何能连上端口的人都在花你的钱。绑到
127.0.0.1 以外（`--host 0.0.0.0`）时必须打开这一层：

```bash
simple-llm-router --access-key my-secret-token
# 等价地：
PROXY_ACCESS_KEYS=my-secret-token simple-llm-router
```

之后每个客户端都必须带 `Authorization: Bearer my-secret-token`。支持多个
口令 —— 用逗号或换行分隔，`--access-key` 也可以重复写。口令错误或缺失返回
`401`，并在消息里说明原因。

**公网部署务必把「下游口令」和「面板管理口令」分开。** 下游口令只该用来调
`/v1/*`；面板接口能看用量明细、会话、上游 key 状态，`POST /api/keys` 还能
停用上游 key。用另一组随机串设管理口令：

```bash
PROXY_ADMIN_KEYS=$(openssl rand -hex 32) simple-llm-router --access-key <给客户端的口令>
```

- `/v1/*` 只认 `PROXY_ACCESS_KEYS`（`--access-key`），管理口令不能调 `/v1`。
- `/api/*` 只认 `PROXY_ADMIN_KEYS`（`--admin-key`），下游口令访问返回 `401`。
- **不设 `PROXY_ADMIN_KEYS` 时面板沿用下游口令**（兼容老部署），启动横幅会
  打两行警告提示公网分开。

口令只在本机用常量时间比较（`subtle.ConstantTimeCompare`）比对，**绝不会被转发给上游**。这也正是
它不能兼作上游 key 的原因：一个头有两个含义，迟早会被发错地方。

哪些入口受保护：

| 路径 | 是否鉴权 |
|---|---|
| `/v1/chat/completions` | 是 |
| `/v1/responses` | 是（同一道闸，四套协议不分开授权） |
| `/v1/messages` | 是 |
| `/v1/messages/count_tokens` | 是 |
| `/v1beta/...`（含 `/google/v1beta/...` 别名） | 是（Google 入口额外接受 `x-goog-api-key` 与 `?key=`） |
| `/v1/models` | 是 —— 否则缓存的模型目录会泄露 |
| `/api/*`（面板数据） | 是 —— 只认管理口令 `PROXY_ADMIN_KEYS`（未设时沿用下游口令） |
| `/`（面板页面） | 否 —— 只是静态 HTML，且浏览器得先加载页面才有机会弹口令框 |
| `/health` | 否 —— 存活探针匿名只回 `{"ok":true,"app":"simple-llm-router"}`；带管理口令才回路径/PID/连接池等详情（`app` 是端口冲突时识别本程序实例的公共标识） |

四条生成端点（`chat/completions`、`responses`、`messages`、`/v1beta/...`）各自只转发到
**同协议**的上游端点，代理不做协议互转；`count_tokens` 跟随 messages 的落点。客户端要
换协议，是客户端自己换 —— 理由见 README 的「只做同协议转发」一节。

首次打开面板时把口令放在 hash 里：`http://127.0.0.1:45104/#key=<管理口令>` ——
hash 不会随请求发给服务器，也不进反代/CF 访问日志；它会存进 `localStorage`
并立刻从地址栏清掉。老的 `?key=` 写法仍兼容（读到后同样马上抹掉地址栏），
但 query 可能留在访问日志里，公网不推荐。

其他公网加固默认值：

- **请求体上限** `PROXY_MAX_REQUEST_MB`（默认 64，`--max-request-mb`），超限
  直接回 `413 request body too large`；反代层也应配同样的 body 上限。请求体
  读取另有 120 秒截止时间，慢速发送 body 不会长期占住连接。
- **跨站简单请求防护**：所有 POST 入口（`/v1/*`、`/v1beta/*`、`count_tokens`、`/api/*`）
  要求 `Content-Type: application/json`（否则 `415`），并拒绝 `Origin` 与本次
  请求 Host 不同源的请求（`403`）。任意网页无法再用 `text/plain` 的 no-cors
  简单请求借道消耗额度或触发上游同步；不带 `Origin` 的 curl / SDK 不受影响。
- **先鉴权后解析**：配置访问口令时，`/v1/*`、`/v1beta/*` 与 `count_tokens` 在读取请求体、
  解析 JSON、计算会话指纹之前就先回 401，未认证请求不会产生内存/哈希/写库开销。
- **错误收敛**：502/503/504 给客户端只回简短结论（如 `upstream request
  failed`、`upstream ttft timeout`），上游域名/内网地址/底层错误只写日志与库。
- **响应头**：所有响应带 `X-Content-Type-Options: nosniff`、
  `X-Frame-Options: DENY`、`Referrer-Policy: no-referrer`；面板 HTML 额外带
  CSP（只允许自身与内联脚本/样式，`frame-ancestors 'none'`）。

`--public` 强制关闭鉴权，覆盖 `PROXY_ACCESS_KEYS`。这样同一份 `.env` 可以给
需要鉴权的部署带口令，同时你本地不开。

默认是关闭的 —— 对本地工具来说是对的，也保证升级不改变既有行为。绑到非回环
地址又没开它时，启动横幅会用四行把这个风险说明白：

```
[proxy] !! 警告: 监听地址是 0.0.0.0, 且未启用下游访问鉴权
[proxy] !! 任何能访问此端口的人都会用你的默认 key 花你的额度
[proxy] !! 建议加 --access-key <口令> 或设置 PROXY_ACCESS_KEYS
[proxy] !! 只想本机用 -> 改回 --host 127.0.0.1
```

`simple-llm-router autostart install --host 0.0.0.0` 比这更严格：`.env` 里没有
`PROXY_ACCESS_KEYS` 时它**直接拒绝安装**，不会留一个「下次登录才暴露」的隐患。
未显式传 `--host` / `--name` / `--port` 时，自启注册会沿用 `.env` 里的
`HOST` / `PROXY_NAME` / `PORT`（与手动启动一致）；Windows 的 `.vbs` 以带 BOM 的
UTF-16LE 写入，中文目录或实例名不会乱码。

> 防火墙另说。Windows 首次监听新端口会弹「是否允许访问网络」，不点允许则只有
> 本机能连 —— 这是系统层，和代理配置无关。

#### 按调用方分账

开启访问鉴权后，客户端发来的口令会被哈希成短的 caller 标识（**不存明文**），
几个人共用一个代理时仍能看清谁用了多少；没开鉴权时所有人都记成 `default`。

```bash
curl http://127.0.0.1:45104/api/callers?hours=24
```

```json
[{"caller": "caller_ffaceef9", "total": 42, "prompt_tokens": 318204,
  "cached_tokens": 297152, "cache_rate": 0.9337, "allowance_usd": 0.0041,
  "sessions": 7, "models": 2, "last_ts": 1765365000.2}]
```

`caller` 就是 `sha256(口令)[:8]`。

---

---

## 提示词缓存

上游缓存是**前缀缓存**：从你请求的最开头开始，一块一块地匹配以前见过的文本。
由此推出一条决定一切的结论：

> **易变文本放在 prompt 开头，整个缓存全废。
> 同样的文本放到末尾，几乎不花钱。**

在本代理上实测（真实上游）：

| 布局 | 缓存命中 | 每轮花费 |
|---|---|---|
| `[19:16]` 时间戳在 system prompt **开头** | **0%** | `$2.1771e-04` |
| 同样的时间戳放在最后一条 user 消息**末尾** | **96%** | `$1.459e-05` |

挪一个字符串，**差 15 倍**。

其它实测结论：

- 缓存粒度约 **1k token**，更短的 prompt 永远不会命中。
- `cached_tokens` 多数落在 1152 的整数倍，但块大小并不稳定（384 / 896 / 1280
  都出现过），所以不要硬编码。
- 健康的长对话命中率在 **94–99%**，每轮只为新增的那点内容付费（通常 500–3000
  token）。
- 任何对话的第一轮必然是全额 miss，这个躲不掉。
- **上游缓存有 TTL，而且是按分钟算的。** 同一个会话搁置一段时间再回来，缓存
  就没了 —— 内容和键都没变，但上游已经把那些块丢掉。2026-12-12 拉全天 5078
  条明细统计，接缝很清楚：

  | 空闲时长 | 下一轮命中 |
  |---|---|
  | ≤ 32 分钟 | 95%–99.8%（31.8 分、32.3 分都还 95.9% / 95.7%） |
  | ≥ 45 分钟 | 0.7%–7.7%（45 分 0.7%、82 分 0%、86 分 7.7%） |

  那次 45 分钟的例子：`prompt 255,662 / cached 1,664`，牌价 `$0.0383`，而同一
  会话正常轮是 `$0.00092` —— **贵 41 倍**。22 秒后的下一轮就回到 99.8%，
  因为那一发全量 prefill 把缓存重新预热了。

  keepalive 保活不值得：要维持 255k 前缀不过期，得每 10 分钟发一次缓存读，
  按 cached 价持续计费，比偶尔一次全价更贵，而且 TTL 在上游，改不了。

### 本代理做了什么

它**不改写你的 prompt**。内容归一化会破坏语义 —— 把日期替换成占位符会得到
`"今天是 \x00，请帮我"`，把这种东西转发给模型，比缓存 miss 更糟。

它做的是另外两件事：

1. **稳定的会话 id。** 用前缀链指纹，让会话 id 跨轮次、跨模型切换都保持不变，
   上游才能把它看成同一段连续对话。
2. **诊断。** 每次请求都和历史上最相似的那一轮比对，指出第一条分叉的消息。

### 看懂日志

```
[CACHE] ok    rid=a1b2c3d4e5 sid=ses_872fed9467bc hit= 98.7% prompt=41373 cached=40832 msgs=4(2)  | cached 增长 -> 前缀正常复用
[CACHE] idle  rid=0f1e2d3c4b sid=ses_d26edaaa4700 hit=  0.7% prompt=255662 cached=1664 msgs=485(-) | 空闲 45.0 分钟后上游缓存过期 (上轮命中 249216, 本轮 1664)
[CACHE] back  rid=9a8b7c6d5e sid=ses_d26edaaa4700 hit= 57.8% prompt=66183 cached=38272 msgs=3(359) | 会话回退 (历史 359->3 条)
[CACHE] MISS! rid=1234567890 sid=ses_91c60860bc02 hit=  0.0% prompt=1476  cached=0     msgs=2(2)
              分叉@0 role=system '当前时间 20:15:33 …' [sid已变] | 缓存从有到无 -> 前缀被破坏
[CACHE] !!!! rid=1234567890 首条即分叉: 整条前缀作废, 这是最坏情况
```

| 标记 | 含义 |
|---|---|
| `init` | 首轮或 prompt ≤ 1k token —— miss 是物理规律，不是 bug |
| `ok` | 缓存正常复用 |
| `back` | 会话回退 / 历史被截断：本轮是上一轮的**完整前缀**，只是变短了。缓存的绝对量必然下降，但前缀没被破坏，不算 miss；`analyze-cache` 单独计数 |
| `compact` | 客户端原地压缩：分叉点那条消息是 `compact-summary` 摘要，历史被替换、会话 id 未变。压缩点之前的字节仍然命中（常见 33.5k），其余重算。内容真的变了，任何键都救不了，不算 bug；`analyze-cache` 单独计数 |
| `idle` | 空闲过期：与上一轮隔了几十分钟（阈值 30 分钟），内容与键都没变、前缀一条没改，是上游把缓存丢了。内存基线还在就用它的上轮时刻，丢了则回查库内上一轮 —— 没有这个分类，它只会被记成"首轮"或"前缀被破坏"，把真问题淹掉。面板上标 `闲 45m`，CSV 有 `空闲min` 列；`analyze-cache` 单独计数 |
| `MISS!` | 缓存掉了或被破坏 —— 这是真问题，并附上肇事的那条消息 |

---

---

## 日志与报告

### 两种模式：prod 与 debug

默认是 **prod** —— 只留精炼结论：每轮一行 `[CACHE]`，加上告警和错误。挂一周
也只有一个文件、几千行，`grep MISS!` 就能复盘。

排查「慢在哪一段」时切到 **debug**：

```bash
simple-llm-router --log-mode debug --log-file app.log
```

```
[REQ ] e1b3247918 gpt-x stream=1 msgs=2 chars=9734 mod=text sid=ses_650b327985cc63 match=0 caller=default prep=0.7ms
[UP  ] e1b3247918 status=200 hdr=1.7ms acq=0.0ms conn=reuse
[TIME] e1b3247918 prep=0.7 acq=0.0 hdr=1.7 ttft=1.8 gen=812.4 total=815.0ms | in=6410 cached=5760 out=142 decode=174.8tok/s
```

`[TIME]` 把一次请求拆成五段，因为「总耗时 8 秒」无法定位：

| 段 | 含义 | 大了说明什么 |
|---|---|---|
| `prep` | 读请求体、JSON 解析、会话识别、缓存比对、序列化 | 图片/长文本序列化开销，或指纹比对退化 |
| `acq` | 从连接池取连接 | `conn=new` 且数值大 = 每次都在重新 TLS 握手 |
| `hdr` | 交给上游 → 上游响应头到达 | 上游排队或 prefill 慢，不是你的问题 |
| `ttft` | → 第一个有内容的 token | 与 `hdr` 差距大说明上游在慢慢吐字 |
| `gen` | `ttft` → 流结束 | 纯解码时间，用来算 `decode` 吞吐 |

触发过建连重试时，`[UP ]` 与 `[TIME]` 里的 `hdr` / `acq` 是**最后一次成功
尝试**的耗时（从该次尝试发起算），而 `ttft` / `total` 从收到下游请求算起、
**包含重试耗时**；所以重试一次时 `ttft` 会比 `hdr + acq` 大出一轮失败+
重试的时间，看 `tries=N` 就能对上。

`decode` 前面的 `~` 表示**非流式**请求：那种情况下拿不到真实首字时刻，只能用
总耗时近似，数值会偏低（含上游排队）。别把它当成解码卡死。

上游在拿到响应头之前失败（建连失败、等响应头超时、连接被重置）时，prod 也会
留一行 `[ERR ]`；下游自己取消时 debug 下多一行 `[CANCEL]`（记 `499`，不计熔断）：

```
[ERR ] e1b3247918 upstream request failed conn=reuse acq=0.2ms total=252.0ms err=EOF
```

`conn=reuse` 表示复用了池里的空闲连接 —— 等响应头时 EOF 多半是网关/对端把空闲
连接悄悄回收了，和「上游进程挂了」处置完全不同；`conn=new` 是新建连接后失败；
`conn=none` 是连连接都没拿到（DNS / 建连 / TLS / 代理握手），后面跟
`stage=...` 细分：`dial` 直连建连失败、`proxy_dial` 连不上本地代理、
`proxy_connect` 代理 CONNECT 握手失败、`proxy_socks` SOCKS5 握手失败、`tls`
到目标的 TLS 握手被断开、`quic` HTTP/3（QUIC）握手失败；建连阶段失败重试过仍失败时行尾还有 `tries=N`
（此时 `total=` 是含重试的累计耗时）。

`[REQ ]` 行尾可能多出一段**会话血缘**，仅当客户端主动发了相关头时出现：

```
[REQ ] c4d553d66c gpt-x ... prep=0.1ms conv=8be26b2a par=aaaaaaaa agent=subagent cmp=1
```

| 字段 | 来源 | 说明 |
|---|---|---|
| `conv` | `X-Conversation-ID` 前 8 位 | 客户端自己的会话 id |
| `par` | `X-Parent-Conversation-ID` 前 8 位 | 只有子代理请求才带，指向父会话 |
| `agent` | `X-Agent-Type` | 客户端标记的代理类型 |
| `cmp` | `X-Compaction` / `X-Context-Compacted` 存在即 `1` | 这一轮是压缩后的重写，前缀大概率作废 |

原生 opencode 客户端不发这些头，此时行尾不多一个字节，与旧日志逐字一致。
这几个字段**只读**：不参与会话识别，也不转发给上游 —— 它们只是给「这轮为什么
没命中缓存」多一个确定性证据。

### 轮转

```bash
simple-llm-router --log-file app.log --log-max-mb 8 --log-backups 3
```

达到 `8MB` 时 `app.log` → `app.log.1`，旧的 `.1` → `.2`，超出的最旧一份删除，
总占用上限约 `8MB × 4`。这是常驻进程，不设上限会一直长到写满磁盘 —— 而写满
磁盘的后果是 SQLite 也写不进去，等于整个代理失效。

- `--log-max-mb 0` 表示不限（不建议长期这样跑）
- `--log-backups 0` 表示不留备份，直接清空当前文件

轮转与写入在同一把锁里完成，并发流式请求不会产生半行拼接。启动时以追加方式
打开，**不会**截断已有日志 —— 重启前的现场是最值钱的部分。

### 离线报告

```bash
simple-llm-router analyze-cache --hours 24
```

```
缓存归因 · ./metrics.db · 最近 24 小时 · 60 条成功请求

  分类                         轮次      输入token      命中token    命中率
  首轮 (正常)                    21         38,412              0     0.0%
  命中                          33        902,110        900,320    99.8%
  prompt 过短 (正常)              4          1,205              0     0.0%
  缓存破坏 (需排查)                2         70,570              0     0.0%
  合计                          60      1,012,297        920,320    90.9%

  需要排查的部分:
    缓存破坏 2 轮，重算了 70,570 token —— 前缀被改写了
      去看 cache.log 里的 [CACHE] MISS! 行，它会指出分叉在第几条消息
```

`--csv out.csv` 可导出逐行明细（时间 / 模型 / Agent / Key / 会话 / 命中率）。

`analyze-cache` 只读库，回答"有多糟、坏在哪一类"；要回答"为什么"，得看日志里
的结论行 —— `[CACHE] MISS! ... 分叉@3 role=assistant '...'` 会指出是哪一条消息
开始不一致：

```bash
grep 'MISS!' cache.log | tail -20
```

实测口径 (2026-12-10 ~ 12, 6600 轮): miss 占 **1.7%** 的轮次, 却吃掉 **21%** 的额度。
按 token 只占 1.2%, 按钱是另一个量级 —— 缓存读价约为原价的 1/25, 而 miss 偏偏集中在
大上下文上 (平均 152k/次)。所以"命中率 98%"不等于"成本已经压到底"。

原因也很集中: 客户端在对话中途改写历史里的图片/提醒占一半以上, 上游自己淘汰缓存占
三分之一, 真正的"重试重建历史"不到 10%。

---

## 故障排查

先过这张表，每行都能跳到下面的细节。

| 现象 | 多半是 | 怎么办 |
|---|---|---|
| 启动即退出（退出码 1），`端口 ... 无法绑定` | 端口被别的实例或别的程序占着 | [见下](#端口被占用时) |
| 所有请求 `401` | 开了鉴权，口令没带或不对 | 带 `Authorization: Bearer <口令>` |
| 所有请求 `503`，提示没有 key | 池子是空的 | 在 `.env` 里配 `UPSTREAM_API_KEY`（或 `OPENCODE_API_KEY`） |
| `503`，带每个 key 的原因 | 所有 key 都在冷却 / 耗尽 / 无效 | 按原因处理，等待或再加一个 key |
| 缓存命中率一直是 0% | prompt 开头有易变文本 | [提示词缓存](#提示词缓存) |
| 面板时好时坏 | 两个实例共用一个端口（本版本已修复为启动即报错） | 结束其中一个 |
| 局域网连不上 | Windows 防火墙询问时点了拒绝 | 在防火墙里放行该端口 |
| 模型列表为空 | 跳过了启动同步，或上游不通 | 检查 `--no-sync`、`UPSTREAM_BASE_URL` / `UPSTREAM_PROXY` |
| 通用上游 `400`，提示未知请求头 | `x-opencode-session` 还在发 | 设 `UPSTREAM_PROVIDER=generic` |
| 上游超时，本机网络正常 | 上游需要代理但没配 | 设 `UPSTREAM_PROXY`，或用 `--no-upstream-proxy` 验证是否代理反而拖慢 |

### 端口被占用时

启动时会先用独占 socket 探一次端口。被占就**立刻退出（退出码 1）**，并把
占用者的身份打进控制台和日志文件 —— 不是丢一句 `address already in use`
让人自己猜：

```
[proxy] 启动失败: 端口 127.0.0.1:45104 无法绑定 (...)
[proxy] 端口 45104 上已经有一个本程序的实例在运行
[proxy]   实例名   prod
[proxy]   实例目录 /home/me/svc/opencode-proxy
[proxy]   数据库   /home/me/svc/opencode-proxy/metrics.db
[proxy]   PID      28820
[proxy]   进程     simple-llm-router
[proxy]   路径     /home/me/bin/simple-llm-router
[proxy]   启动于   2026-12-10 21:25:11
[proxy]   命令行   simple-llm-router --dir /home/me/svc/opencode-proxy --port 45104
[proxy]   结束它   kill -9 28820
[proxy] 处理: 先结束上面那个实例再启动; 或在另一个目录用另一个端口起一个新实例
```

几个刻意的设计：

- **会区分「自己人」和「别人」。** 探测到端口上跑的是本程序时，它会先请求一次
  `/health`，认出那是上一次启动后没退出的实例，并报出它用的数据库和会话数。
  这种情况该做的是结束旧实例 —— 换端口会让两个实例各写一个库，面板里的数据
  看起来像丢了一半。
- **报的是可执行的命令，不是 PID 编号。** 拿到 `28820` 之后还要自己
  `tasklist | findstr` 才知道是什么，那等于没说。所以进程名、exe 路径、启动
  时间、命令行一次给全，最后附一条能直接粘的结束命令。
- **失败也写日志。** 自启场景没有控制台，事后唯一能确认原因的地方就是日志
  文件。所以这条失败信息以 `===== 启动失败 port=45104 =====` 开头落盘。
- **不允许两个实例共享端口。** Windows 上 `SO_REUSEADDR` 的语义与 POSIX
  相反 —— 它允许**两个进程绑定同一端口**，连接被随机分发。这曾经造成「面板
  有时能打开、有时连接中断」，极难归因。所以 Windows 上探测用
  `SO_EXCLUSIVEADDRUSE` 真正独占一次；POSIX 上开 `SO_REUSEADDR`（只忽略
  TIME_WAIT 残留，不允许活跃监听者共存）。冲突会在启动那一刻暴露。

---

---

## 性能

先说结论：**这个代理不是瓶颈，也不需要是。** 真实负载实测（48 次请求，
114 万 prompt token）：上游首字延迟 p50 是 **1812 毫秒**，而代理自己的单请求
开销是 **0.03 毫秒** —— 99.97% 的生命都在等网络。

代理自己的开销在微秒级。真正的成本在形态上，而形态是刻意选的：

| 维度 | 这版的做法 | 解决什么 |
|---|---|---|
| 分发 | 一个可执行文件 | 不用装运行时、不用管虚拟环境和依赖冲突 |
| 启动 | ~15ms | 开机自启、反复重启不心疼 |
| 并发模型 | goroutine | 指纹计算与转发互不抢锁，并发请求不排队 |
| 崩溃面 | 静态链接，无运行时依赖 | 不会因为环境里的包被升级而突然起不来 |
| 跨平台产物 | 三平台二进制（见 release） | 拿到就能跑 |

代理里真正值得优化的地方，都做了：

| 问题 | 做法 |
|---|---|
| TLS 握手 370 毫秒/次 | 连接池复用（Go 用 `http.Transport`，按 `host:port` 分池） |
| 看板轮询把写入吞吐打到 −81% | 读写分离：SQLite WAL + 独立只读连接 |
| 重建指纹（100 条 / 458KB）19 毫秒 | 增量缓存 + 分桶，降到 0.2 毫秒级 |
| 每请求两次提交 | WAL + `synchronous=NORMAL`（不逐次 fsync），实测约 2.6k 次"插入+收尾"/秒 |

压测入口是 Go 的原生基准：

```bash
go test -bench . -benchmem ./internal/store ./internal/session
go test -bench . ./...            # 全部
```

端到端压测用 `mock` 子命令起假上游，再用任何 HTTP 压测工具打代理 —— 不花
额度：

```bash
simple-llm-router mock --addr 127.0.0.1:45999 &
simple-llm-router --dir ./bench --port 45104 --no-sync &
hey -n 200 -c 20 -m POST -T application/json \
  -d '{"model":"m","messages":[{"role":"user","content":"hi"}]}' \
  http://127.0.0.1:45104/v1/chat/completions
```

---

---

## 安全说明

- **上游 key 只留在服务端。** 从环境变量（`.env`）读取，除了发给上游，不会发往
  任何其它地方。客户端不能自带 key，客户端发来的任何东西都不会被当作上游 key
  转发出去。
- **key 从不落库。** 只有 `sha256(key)[:8]` 进数据库，用来按调用方分组、以及
  标记 key 池里的状态。即使 `metrics.db` 泄露也不含凭据 —— 面板上看到的只是
  掩码（`oc_sk_…a1b2`）。
- **`.env` 已被 git 忽略**，`*.db`、`*.log` 同理，请不要提交。
- **默认只绑 `127.0.0.1`**，同网段的机器访问不到。如果把 `--host` 改成
  `0.0.0.0`，等于公开了一个花你钱的接口 —— 请先把 `--access-key`（或
  `PROXY_ACCESS_KEYS`）设上。当「配了上游 key + 监听地址不是回环 + 未开启
  鉴权」三者同时成立时，代理会在启动时明确告警。
- **访问鉴权默认关闭。** 对本地工具来说这是刻意的，也保证了升级不改行为。
  开启后口令只在本机用常量时间比较（`subtle.ConstantTimeCompare`）比对，绝不会转发给上游。
- **它不是一套完整的认证系统。** 只是一个共享口令白名单：没有账号体系、没有
  过期、没有限流、没有锁定，比对的是你手工维护的一串明文。真要公网部署，请
  在前面放一个真正做认证的反向代理，代理本身留在回环上。
- 如果 key 泄露了，立刻去 OpenCode 吊销。**一旦进过 git 历史，即使后来删掉
  也要当作已泄露处理。**

---

---

## 已知限制

- **协议格式只做同协议转发。** 代理支持四套端点：OpenAI Chat Completions、
  OpenAI Responses、Anthropic Messages、Google Gemini 原生 v1beta。`UPSTREAM_BASE_URL` 和各个 `*_URL`
  可以指向任何提供相应端点的上游，但请求体不改写、协议不互转；`x-opencode-session`
  默认按 `auto` 决定发不发，
  见[上游提供商与网络代理](#上游提供商与网络代理)。模型目录与费用口径仍按
  OpenCode 的形态设计 —— 别的商家不一定在响应里带同样的 `usage` 明细。
- **默认按流式设计。** 非流式也能用，但部分上游的非流式响应不带 `usage`；
  对流式请求代理会自动注入 `stream_options.include_usage`，保证拿得到 token 数。
- **不改写工具调用。** 消息逐字节转发。模型不支持的能力，代理不会伪造。
- **一个实例就是一个进程。** 没有集群模式，也没有"多进程共享一份指标库"的设计
  —— 想同时跑多份，用多个目录（见[多实例](#多实例一个目录一个实例)），每份各有
  自己的库与端口。几十个并发流没问题，不是为几百个客户端设计的。
- **指标库是单写者。** SQLite 只允许一个写者，所以写入被串行化；实测约 2.6k 次
  "插入+收尾"/秒，而真实负载是每天几千行，余量充足。
- **费用是估算。** 来自上游 `usage` 字段。以 OpenCode 账单页为准。

---

---

## 上游提供商与网络代理

### 通用名与老名的对应

`UPSTREAM_*` 是推荐写法，`OPENCODE_*` 是为老配置保留的等价名。两组都填时
**通用名优先**，只填老名时行为与升级前完全一致。

| 用途 | 通用名 | 老名 |
|---|---|---|
| 主地址 (base) | `UPSTREAM_BASE_URL` | — |
| chat 完整 URL | `UPSTREAM_CHAT_URL` | `UPSTREAM_URL`（旧别名）、`OPENCODE_UPSTREAM` |
| 模型目录 | `UPSTREAM_MODELS_URL` | `OPENCODE_UPSTREAM_MODELS` |
| Responses 端点 | `UPSTREAM_RESPONSES_URL` | `OPENCODE_UPSTREAM_RESPONSES` |
| Messages 端点 | `UPSTREAM_MESSAGES_URL` | `OPENCODE_UPSTREAM_MESSAGES` |
| Google v1beta 根地址 | `UPSTREAM_GOOGLE_URL` | `OPENCODE_UPSTREAM_GOOGLE` |
| 单个 key | `UPSTREAM_API_KEY` | `OPENCODE_API_KEY` |
| 多 key | `UPSTREAM_API_KEYS` | `OPENCODE_API_KEYS` |
| 轮换模式 | `UPSTREAM_KEY_MODE` | `OPENCODE_KEY_MODE` |

只需给一个 `UPSTREAM_BASE_URL`，五个端点在程序里按 provider 模板拼出来。
也可以给某个协议写完整 URL，显式值优先；两种写法可混用，只覆盖写了的那个。
版本段（如 `/v1`）要写进 base：

| 端点 | `provider=generic` | `provider=opencode` |
|---|---|---|
| chat | `<base>/chat/completions` | `<base>/openai/v1/chat/completions` |
| responses | `<base>/responses` | `<base>/openai/v1/responses` |
| messages | `<base>/messages` | `<base>/anthropic/v1/messages` |
| google | `<base>`（base 写到 `/v1beta`；`/v1` 会换成 `/v1beta`） | `<base>/google/v1beta` |
| models | `<base>/models` | `<base>/v1/models` |

默认 base 是 `https://opencode.ai/inference/go`，拼出的四个地址与升级前逐字
一致。`auto` 按 host（`opencode.ai`）或路径（`/inference/go`，尾斜杠可有可无）
选 OpenCode 模板；host 是 `commandcode.ai`（含子域）选 `commandcode`（拼接模板
与 generic 相同，base 写到 `/provider/v1`，如
`https://api.commandcode.ai/provider/v1`；不按路径推断 —— `/provider/v1` 并非
Command Code 独有，自定义中转请显式设 `UPSTREAM_PROVIDER=commandcode`）。
命令行 `--upstream-provider` 会同时改会话头策略和拼接模板。
某个端点在别的主机上时，用 `UPSTREAM_CHAT_URL` / `UPSTREAM_RESPONSES_URL` /
`UPSTREAM_MESSAGES_URL` / `UPSTREAM_GOOGLE_URL` / `UPSTREAM_MODELS_URL` 覆盖
（Google 写 v1beta 根地址，如 `.../google/v1beta`；没有对应端点就别配那个协议的客户端）。只写 `UPSTREAM_CHAT_URL` 而不给 base
也可以，其余端点按老规则从它推导。优先级：**显式 `*_URL` > base 拼接**；
同一协议的通用名 > 老名。

兼容别名 `UPSTREAM_URL` 与 `OPENCODE_UPSTREAM` 的语义是**完整 chat 地址**，
仍按老规则逐字推导，路径不会被重新拼接。若把完整 chat 地址填进
`UPSTREAM_BASE_URL`，程序会剥掉端点路径并在启动横幅提示。

### 会话头什么时候发

会话头名与开关都由 provider 决定，取值都是本地推导的稳定会话 id（同一对话跨轮
不变，重试换 key 也不变）：

| provider | 会话头 | 说明 |
|---|---|---|
| `opencode` | `x-opencode-session` | 同时决定上游是否服务请求、以及缓存前缀的命名空间；必须带 |
| `commandcode` | `CommandCode-Session-Id` | Command Code Provider API（`/v1/chat/completions`、`/v1/responses`、`/v1/messages`）；自 2026-12-23 23:59 UTC 起 GOAT / Pro / Max 缺它直接 `400 session_id_required`（不扣费） |
| `generic` | 不发 | 多数服务商忽略，少数严格校验请求头会直接 400 |

`UPSTREAM_PROVIDER`（默认 `auto`）与 `UPSTREAM_SEND_SESSION_HEADER`（默认
`auto`）共同决定：

| 配置 | 结果 |
|---|---|
| `auto` + host 是 `opencode.ai` 或路径含 `/inference/go` | `provider=opencode`，发 `x-opencode-session` |
| `auto` + host 是 `commandcode.ai`（含子域） | `provider=commandcode`，发 `CommandCode-Session-Id` |
| `auto` + 只设了老变量 `OPENCODE_UPSTREAM` | `provider=opencode`，发（升级兼容） |
| `auto` + 其它地址 | `provider=generic`，不发 |
| `UPSTREAM_PROVIDER=opencode/commandcode/generic` | 按指定值，覆盖自动推断 |
| `UPSTREAM_SEND_SESSION_HEADER=1/0` | 最终决定发不发，优先级最高（环境变量层面） |

命令行 `--session-header` / `--no-session-header` 又高于环境变量，作用于当前
provider 的会话头（generic 显式强制时仍发 `x-opencode-session`，保持老行为）。
注意开了 `generic` 以后 chat / responses 的上游缓存不再按会话命名 —— 命中率会掉，
除非那个上游本身按内容缓存（messages 协议本来就按 `cache_control` 断点走）。

### 代理怎么走

`UPSTREAM_PROXY` 只作用于发给上游的 HTTP 请求：chat、responses、messages、
count_tokens 和模型目录同步。本机监听、`/health`、端口占用探测都不走代理。

```
UPSTREAM_PROXY=http://127.0.0.1:7890          # HTTP CONNECT
UPSTREAM_PROXY=https://proxy.example:443      # HTTPS 代理（先与代理做 TLS 握手）
UPSTREAM_PROXY=socks5://127.0.0.1:7890        # SOCKS5，域名交给代理解析
UPSTREAM_PROXY=http://user:pass@host:port     # 带认证
UPSTREAM_PROXY_ENABLED=0                      # 临时关掉，地址保留
```

裸写的 `127.0.0.1:7890` / `localhost:7890` 会按 `http://` 自动补全；仍然解析
不出主机、协议不在 `http/https/socks5/socks5h` 里、或端口不是 1~65535 时
启动时会给出明确告警并按未配置处理（不再静默当成"未配置"或回落默认端口）。

- HTTP 代理先 `CONNECT`，之后的 `Host` 与 TLS SNI 仍是真正的目标主机，虚拟
  主机的路由不会因此错乱；HTTPS 代理会先与代理本身做 TLS 握手。
- SOCKS5 是内置的最小 RFC 1928 实现（no-auth / user-pass，ATYP 1/3/4），
  没有引入 PySocks —— 项目仍然是零依赖。`socks5://` 与 `socks5h://` 都按
  remote DNS 处理。
- 连接池照常复用；代理隧道在连接归还后继续有效。
- 系统里的 `HTTP_PROXY` / `HTTPS_PROXY` **不会**被沿用。这是刻意的：CI 与沙箱
  常自带一个内置代理，自动继承会把上游流量悄悄打到那里去。
- 命令行 `--upstream-proxy` 覆盖环境变量，`--no-upstream-proxy` 强制直连。

启动横幅会打印最终生效的提供商、代理与稳定性参数：

```
[proxy] 提供商   generic  会话头=不发
[proxy] 上游     https://api.example.com/v1/chat/completions
[proxy] 上游代理 http://127.0.0.1:7890
[proxy] 超时     建连 15s / 首字 65s / 流内 35s
[proxy] 连接     池空闲 90s · TCP keepalive 开 · 建连重试 2 次 · 上游协议 HTTP/2 关 (HTTP/1.1 连接池)
[proxy] 熔断     5 次连续失败 -> 快速失败 15s
```

### 超时按阶段拆开

早期是一个 600 秒的总超时，弱网下意味着"卡住就等十分钟"。现在分三段，
每一段都能单独配：

| 阶段 | 变量 | 默认 | 从哪到哪 |
|---|---|---|---|
| connect | `UPSTREAM_TIMEOUT_CONNECT` | 15s | 建连：DNS + TCP + 代理握手 + TLS |
| ttft | `UPSTREAM_TIMEOUT_TTFT` | 65s | 请求体发出 → 收到响应头（也包含上传耗时） |
| idle | `UPSTREAM_TIMEOUT_IDLE` | 35s | 流式读取时两个 chunk 之间的间隔 |

- `idle` 依赖 socket 的"每次 recv 独立计时"语义，所以是"多久没有新字节"
  而不是"整个流的总时长" —— 上游一直吐字就不会触发。
- 超时统一回 `504`，错误体里带 `upstream <阶段> timeout`，指标里也按
  `connect / ttft / idle / body` 分开计数。
- 非流式读 body 的超时单独记为 `body`，且**连接不会归还池** —— 读到一半
  断掉的连接状态不确定，复用它会污染下一个请求。
- 模型目录请求（`GET /v1/models` 与启动同步）也吃这两段超时：建连用
  `connect`，连上后用 `ttft`。原来是一个写死的 30 秒，DNS 卡住时要干等
  满才回退到缓存。

### 连接保活与连接池

- 建连后打开 `SO_KEEPALIVE`：Linux 用 `TCP_KEEPIDLE` / `TCP_KEEPINTVL` /
  `TCP_KEEPCNT`，macOS 用 `TCP_KEEPALIVE`，Windows 用
  `SIO_KEEPALIVE_VALS`（默认 60s 空闲、10s 间隔、3 次探测）。
  `UPSTREAM_TCP_KEEPALIVE=0` 关闭。
- 池内空闲连接超过 `UPSTREAM_POOL_IDLE_SECONDS`（默认 90）就丢弃重建；
  同时保留的空闲连接上限是 `UPSTREAM_POOL_MAX_IDLE`（默认 64）。
- 保活只解决"连接被中间设备静默丢掉"这一种失败；对端正常关闭的连接仍
  靠"发送失败后重试一次新连接"兜底。
- 连接是复用的，但**握手不是免费的**。`net/http.Transport` 默认不带客户端
  会话缓存 —— 不配的话，每条新建连接都要走完整握手（TLS 1.3 两个往返）。
  这里配了 `tls.NewLRUClientSessionCache`：1.3 走 PSK、1.2 走 session
  ticket，池空之后的第一条连接也只要 1 个往返。同一网关实测完整握手
  0.5–5.9s、TTFB 只有 0.6s —— 弱网里最该省的就是握手这一段。

### 建连阶段重试

还没拿到可用连接就失败的请求（`conn=none`：连不上本地代理、代理 CONNECT
握手失败、到目标的 TLS 握手被断开），请求字节一个都没发出去 —— 这时自动换
一条新连接重试，上游根本没收到过任何东西，不会重复生成、不会重复计费。

- 默认重试 2 次（最多 3 次建连）：`UPSTREAM_CONN_RETRIES`（`0` 关闭）或
  `--conn-retries`。
- **只有** `conn=none` 且不是超时、不是下游取消的失败才重试；拿到连接之后
  的失败（`conn=new` / `conn=reuse` 等响应头时 EOF、`ttft` 超时等）一律不
  重试 —— 那时请求可能已被上游处理，重试有重复生成/重复计费的风险。
- 超时不重试：已经等完一整个超时预算，再等只会把下游拖得更久。
- 重试成功后对调用方就是一次普通成功，不记熔断失败；`[UP ]` 行尾会多一个
  `tries=N`，池指标 `retries` 加一。重试用尽仍失败时 `[ERR ]` 行带
  `tries=N` 与累计耗时。
- 下游给这个请求设的 deadline 到期（`ctx` 到期，不是上游超时）与下游取消同
  类：不重试、不计超时、不计失败，`stage=canceled`。
- **指标口径**（容易看混的地方）：
  - `requests` 按**尝试**计（含每次重试），`retries` 是重试次数，所以逻辑请求
    数 = `requests - retries`。
  - `failures` 按**请求**计：只有重试全部用尽、最终失败的请求才记 1 次；
    重试成功的不算失败（只体现在 `retries`）。下游取消 / deadline 到期不算。
  - `failure_rate = failures / (requests - retries)`，即「最终失败请求 / 逻辑
    请求数」，与面板上的失败率一致。
  - 熔断器按**请求**记失败：一次请求重试用尽只记 1 次熔断失败，而池指标
    `failures` 也是 1 次；但 `requests` 会多出重试次数。排查时不要拿
    `breaker.fails` 和 `requests` 直接对比。

### HTTP/2（默认关闭）

默认只走 HTTP/1.1：每条连接同一时刻只跑一个请求，靠连接池承接并发。
`UPSTREAM_HTTP2=1` 或 `--http2` 打开后，网关与上游（或其 CDN 边缘）用
ALPN 协商出 `h2`，同一上游的并发请求**共享一条 TLS 连接**（多路复用；
并发流超过上游 `MAX_CONCURRENT_STREAMS` 上限时，Transport 会自动再开新连接）。

- **中间隔着代理层照样生效。** Clash 7890 的 `HTTP CONNECT`（以及
  SOCKS5 隧道）只搬 TCP 字节，不终止 TLS；TLS 握手、ALPN 与 h2 帧都是
  网关 ↔ 上游端到端协商的，代理不解开也不参与。已由单元测试
  （`TestHTTP2ThroughHTTPConnectProxy`）与真实链路探针共同验证。
- **HTTP/3（QUIC）用不上。** 它走 UDP，穿不过 `CONNECT` 隧道；Go 标准库
  也不支持 h3。上游响应里的 `alt-svc: h3` 不跟随。
- **弱网代价：队头阻塞集中。** h2 默认把同一 host 的并发流放在一条 TCP
  连接上，这条链路（含代理节点到上游）一旦丢包/抖动，共享它的所有流会
  一起被拖住；HTTP/1.1 每条请求独立连接，慢请求互不影响。机场节点质量差
  时，多路复用未必比连接池快 —— 这正是做成开关、默认关闭的原因。
- **大请求自动走独立 HTTP/1.1。** 开启 h2 后，**请求体达到阈值**的请求改走
  一条独立的 HTTP/1.1 连接池，不与其他流共享 h2 连接：既避开共享 TCP 的
  队头阻塞，也避免几十 MB 的请求体吃紧连接级流控窗口、拖慢同连接上的并发
  小请求；其余小请求继续走 h2 多路复用。含图片的请求也一样按请求体整体
  字节数判断，不再按“是否含图”无条件分流（小图请求留在 h2）。阈值
  `UPSTREAM_HTTP2_LARGE_MB`（默认 3.5MB，`--http2-large-mb`；`0` = 关闭体积
  分流，所有请求都留在 h2）。h1 传输使用
  独立的 TLS 会话缓存，避免恢复出按 h2 ALPN 协商过的会话导致协议错乱。
  （测试：`internal/upstream/http2_test.go` 的
  `TestHTTP2HeavyRequestsUseDedicatedH1` /
  `TestHTTP2LargeThresholdZeroDisablesSizeBypass`）
- **连接被掐断后自动重建。** 代理切换节点、隧道空闲回收会打断当前 h2
  连接；下一个请求由 Transport 重新建连（`TestHTTP2ReconnectsAfterConnectionLost`
  覆盖）。注意已发出请求字节、又在等响应的那一个流不会重试（与 HTTP/1.1
  一致，避免重复生成/计费）；h2 内部只对可重放请求做流级重试。
- **超时与看门狗语义不变。** `ResponseHeaderTimeout`（TTFT）由 Transport
  透传给内置 h2 实现，超时仍归 `ttft`、阶段 `response`；流内 idle 看门狗
  作用在每个 h2 流上；下游取消仍记 `stage=canceled`、不计失败与超时
  （`TestHTTP2ResponseHeaderTimeoutEnforced` / `TestHTTP2StreamIdleTimeoutEnforced` /
  `TestHTTP2DownstreamCancelNotCounted`）。
- **池指标口径。** `created` / `reused` 按"请求是否首个使用某条 h2 连接"
  计：一个连接建立的瞬间只有 1 个请求记 `created`，之后跑在它上面的所有
  流都记 `reused`，所以 `reuse_rate` 会明显升高，这是预期的。
- **建连阶段重试仍生效。** 还没协商出可用 h2 连接就失败（代理 CONNECT
  握手 / TLS 失败）依旧按 `UPSTREAM_CONN_RETRIES` 换新连接重试
  （`TestHTTP2RetriesConnStageFailure`）。
- **空闲探活与写超时（可选，默认关）。** 交互式会话两轮之间常隔几分钟，
  池空闲回收（默认 90s）到点就会关掉连接，间隔后的第一条请求又要重走
  代理 CONNECT + TLS 握手（弱网下 0.5~5.9s，比 TTFB 还长）。
  - `UPSTREAM_HTTP2_PING_SECONDS=40`（`--http2-ping`）：h2 连接空闲 40s
    没收到任何帧就发 PING 帧探活 —— 这是协议层帧，不是 HTTP 请求，不耗
    上游额度；`UPSTREAM_HTTP2_PING_TIMEOUT_SECONDS`（默认 15，`--http2-ping-timeout`）
    内收不到 ACK 就关掉该连接，下一请求自动重建。配合把
    `UPSTREAM_POOL_IDLE_SECONDS` 调到 300~600 使用，跨思考间隔可保住同一条
    隧道连接，也能在隧道被中间层静默掐断时较快发现（而不是等下一个请求
    拿旧连接卡到 TTFT 超时）。0 = 关闭（默认）。
  - `UPSTREAM_HTTP2_WRITE_TIMEOUT_SECONDS=30`（`--http2-write-timeout`）：
    写数据毫无进展超过 30s 就关闭连接，给隧道半死时的请求体上传兜底。
    0 = 关闭（默认）。
  - 两者都只对 HTTP/2 生效，且需要同时打开 `UPSTREAM_HTTP2=1`；启动横幅
    会显示 `HTTP/2 开 (多路复用 · ≥3.5MB 走独立 h1 · ping 40s/15s · 写超时 30s)`。
  - 注意上游/CDN 边缘（Cloudflare）可能先发 GOAWAY 回收空闲连接，实际能
    保活多久需按部署环境实测；无论哪种情况，失效连接都会被探测或下一请求
    自动重建，不影响正确性。

> 建议的上线顺序：先在一台机器上打开开关对比（并发数、TTFB 分位、失败率、
> 代理节点抖动时的表现），确认收益再考虑默认开启。

### HTTP/3（QUIC，默认关闭，仅直连）

`UPSTREAM_HTTP3=1` 或 `--http3` 打开后，网关改用 HTTP/3（QUIC，UDP 443）
访问上游，基于 [quic-go](https://github.com/quic-go/quic-go) 的
`http3.Transport`。HTTP3 生效时忽略 HTTP2 的开关与参数；连接复用、TTFT
超时、流式 idle 看门狗、下游取消口径全部沿用（`http3_test.go` 覆盖）。

- **只能直连，配了上游代理会被忽略。** QUIC 走 UDP，Clash / HTTP CONNECT /
  SOCKS5 的隧道只搬 TCP。`UPSTREAM_HTTP3=1` 且启用了上游代理时，启动会打出
  告警并忽略 HTTP/3，仍按 HTTP/2 或 HTTP/1.1 运行（不阻止启动）。需要
  `--no-upstream-proxy` 或不配 `UPSTREAM_PROXY`，就像云主机直连部署那样。
- **上游端点必须是 `https://`。** QUIC 只承载 HTTPS；端点（chat / responses /
  messages / models）里只要有 `http://`，启动同样会告警并忽略 HTTP/3，
  回落到 HTTP/2 或 HTTP/1.1，避免启动成功但每个请求才报 unsupported scheme。
- **启用前先确认 UDP 443 通。** 若防火墙挡掉 QUIC，全部请求都会在建连阶段
  `stage=quic` 失败；先探测或用临时实例验证再切换生产配置。
- **收益。** 同一上游的并发流复用一条 QUIC 连接；QUIC 的丢包恢复是流级的，
  没有 HTTP/2 over TCP 的单连接队头阻塞。QUIC 层每 10s 发一次 PING 保活
  （协议层，不耗上游额度），跨思考间隔不用重握手。
- **没有自动降级。** `UPSTREAM_HTTP3=1` 且无代理时所有上游请求都走 h3；
  QUIC 不可用时不会自动回落到 h2/h1，把 `UPSTREAM_HTTP3` 设回 `0`（或删掉）
  并重启即可回退。
- **连接指标口径与 HTTP/2 相同。** 首条请求记 `created`，之后同一条 QUIC
  连接上的流记 `reused`；`acq` 是从发起请求到拿到可用 QUIC 连接的时间。
  冷启动时的并发突发也只记 1 个 `created`，其余等在同一次握手后拿到连接的
  请求按 `reused` 记（以是否真正发起 QUIC 握手区分）。
- **超时与重试。**
  - 建连（QUIC 握手）超时取 `UPSTREAM_TIMEOUT_CONNECT`
    （`quic.Config.HandshakeIdleTimeout`），失败归 `connect`、阶段 `quic`；
    超时不重试（与 h1/h2 一致）。
  - 等响应头超时取 `UPSTREAM_TIMEOUT_TTFT`，由包装层单独计时，且**从拿到
    QUIC 连接（握手完成）后才开始**（与 h1/h2 的 `ResponseHeaderTimeout`
    对齐，慢握手不挤占 TTFT 预算）：超时取消该流并归 `ttft`、阶段
    `response`；拿到响应头后立即停表，不影响后续流式读取。
  - 流式 idle 看门狗、下游取消不计失败等语义与 h1/h2 一致。
- **h2 专属参数不生效。** `UPSTREAM_HTTP2_PING_*`、`UPSTREAM_HTTP2_WRITE_TIMEOUT_SECONDS`
  只配置在 h2 传输上；h3 使用 QUIC 自带的 keepalive 与流控。
- **不做 0-RTT。** 为避免非幂等的对话请求被重放，不开启 QUIC 0-RTT；每次
  重新握手都是完整的 1-RTT。

### 上游熔断

按上游 `host:port` 各维护一个熔断器：各协议落在同一台网关时共用一个（Google 按 v1beta 根地址共用一个，不按模型拆）；模型
目录端点也算在内 —— 与 chat 同 `host:port` 就复用它那个，指到别的机器才有
自己的熔断器。

```
closed --连续 N 次失败--> open --冷却 M 秒--> half_open --探测成功--> closed
                                              +--探测失败--> open
```

- 计入失败：建连/读取失败、超时、上游返回 `502 / 503 / 504`。
- 不计入：`401 / 402 / 403 / 429` —— 那是 key 或请求的问题，交给 key 池
  淘汰。一个号被限流不代表整台上游挂了，在这里记会误伤。
- 也不计入**下游自己取消/断开**（客户端中断，记 `499`）：上游还没回话，没有
  证据说明它挂了。若被取消的恰好是半开探测，只释放探测名额，不记成败。
- open 期间请求**根本不发出去**，直接回 `503` + `Retry-After`，写入一条
  状态 503 的记录，面板能看到。
- 模型目录在 open 期间**直接回本地缓存**（`200` + 缓存目录，不写 503），
  因为列表不花钱、缓存本来就在；缓存为空时返回空列表而不是错误。
- `UPSTREAM_BREAKER_THRESHOLD=0` 关闭熔断。

### 池指标

`/api/summary` 的 `pool` 字段（面板顶部也有一个 chip）与 `/health` 暴露：

| 字段 | 含义 |
|---|---|
| `requests` | 发出的上游请求次数（重试也算一次） |
| `reused` / `created` | 复用连接数 / 新建连接数 |
| `reuse_rate` | `reused / requests`，远低于 1 说明池没起到作用 |
| `failures` / `failure_rate` | 最终失败的上游请求数（按请求计，重试成功不算）与比例 `failures/(requests-retries)` |
| `retries` | 发生的重试次数（`requests` 含重试，逻辑请求数 = `requests - retries`） |
| `timeouts` | `{connect, ttft, idle, body}` 四类计数 |
| `breaker` | `{state, fails, open_left, opened}` |

弱网排查的顺序：先看 `reuse_rate`（是不是每次都在做 TLS 握手），再看
`timeouts` 哪一类在涨（建连慢，还是上游不吐字），最后看 `breaker`。

---

## 命令行与环境变量

```
simple-llm-router [选项]
simple-llm-router autostart install|status|uninstall [选项]
simple-llm-router analyze-cache [--hours N] [--csv out.csv]
simple-llm-router mock [--addr 127.0.0.1:45999]
simple-llm-router version

  --dir PATH            实例目录 (.env / metrics.db / .instance.json)
                                                  (默认当前目录, 环境变量 PROXY_DIR)
  --name NAME           实例名, 面板与横幅上显示   (默认目录名, 环境变量 PROXY_NAME)
  --port N              监听端口                  (默认 45104, 环境变量 PORT)
  --auto-port           端口被占用时自动向上找
  --auto-port-span N    最多向上试几个端口          (默认 20)
  --force               忽略"同目录已有实例"的检查
  --host ADDR           绑定地址                  (默认 127.0.0.1, 环境变量
                                                  HOST; 0.0.0.0 = 局域网可访问)
  --db PATH             SQLite 路径               (默认 <dir>/metrics.db)
  --log-file PATH       缓存诊断日志              (默认只输出到控制台)
  --session-mode MODE   conv | prefix | first-user | off
                                                  (默认 conv, 环境变量
                                                   PROXY_SESSION_MODE)
                        缓存命名空间怎么定: conv=按客户端的
                        X-Conversation-ID (纯函数, 重启和内容改写都不换键,
                        没带这个头时自动退回 prefix); prefix=按消息指纹
                        最长前缀 (老行为); first-user=按前三条消息;
                        off=每次新键
  --max-sessions N      指纹环大小                (默认 1024)
  --no-strip            指纹中不归一化易变文本
  --no-sync             启动时不拉模型目录
  --api-keys KEY        服务端上游 key, 可重复; 支持 "[LABEL=]KEY[|WEIGHT]"
                        (WEIGHT 为 balance 权重, |0=停用; 覆盖 UPSTREAM_API_KEYS)
  --key-mode MODE       serial | balance        (默认 serial,
                        balance=按会话粘性 + 权重分摊; 环境变量 UPSTREAM_KEY_MODE)
  --upstream-provider   auto | opencode | commandcode | generic (默认 auto)
                        auto 按上游地址推断; 同时决定 base 的拼接模板与会话头名
                        (opencode: x-opencode-session; commandcode: CommandCode-Session-Id)
  --session-header      强制发当前 provider 的会话头
  --no-session-header   强制不发会话头
  --upstream-proxy URL  http://host:port 或 socks5://host:port
                        (覆盖 UPSTREAM_PROXY, 只影响上游流量)
  --no-upstream-proxy   禁用上游代理
  --timeout-connect SEC 建连超时 (默认 15, 含 DNS/TCP/代理握手/TLS)
  --timeout-ttft SEC    请求发出到收到响应头的超时 (默认 65)
  --timeout-idle SEC    流式两个 chunk 之间的最大间隔 (默认 35)
  --pool-idle SEC       空闲连接回收时间 (默认 90)
  --no-keepalive        关闭上游连接的 TCP keepalive
  --breaker-threshold N 连续失败多少次后熔断上游 (默认 5; 0 = 关闭)
  --breaker-open SEC    熔断后快速失败持续秒数 (默认 15)
  --conn-retries N      建连阶段失败（请求未发出）时的重试次数 (默认 2; 0 = 不重试)
  --http2               上游连接启用 HTTP/2 多路复用 (默认关; 并发共享一条 TLS 连接)
  --http2-ping SEC      HTTP/2 连接空闲多少秒后发 PING 探活 (默认 0 = 关闭)
  --http2-ping-timeout SEC  HTTP/2 PING 等待 ACK 的超时 (默认 15; 超时关闭该连接)
  --http2-write-timeout SEC HTTP/2 写数据无进展超时 (默认 0 = 关闭)
  --http2-large-mb MB   请求体达到该值的请求走独立 HTTP/1.1 连接 (默认 3.5; 0 = 关闭体积分流)
  --http3               上游改用 HTTP/3 (QUIC; 仅直连可用, 有上游代理时忽略; 生效时忽略 --http2)
  --access-key KEY      启用下游访问鉴权, 客户端需带该口令 (可重复)
  --admin-key KEY       面板 /api/* 管理口令, 建议与下游口令分开 (可重复)
  --max-request-mb N    单个请求体上限 MB (默认 64)
  --retention-days N    请求明细保留天数 (默认 90, 0 = 永不清理)
  --public              强制关闭访问鉴权, 覆盖 PROXY_ACCESS_KEYS
  --log-mode MODE       prod | debug            (默认 prod)
  --log-max-mb N        单个日志文件上限, 单位 MB (默认 8, 0 为不限)
  --log-backups N       轮转保留份数              (默认 3, 0 为直接清空)
  --debug               等同 --log-mode debug
  --version             打印版本
```

Go 的 `flag` 包同时接受 `-port` 和 `--port`，两种写法都对。

| 环境变量 | 含义 |
|---|---|
| `OPENCODE_API_KEY` | 单个上游 key |
| `OPENCODE_API_KEYS` | 多 key 列表，`label=key` 可省 |
| `OPENCODE_KEY_MODE` | `serial` / `balance` |
| `PROXY_ACCESS_KEYS` | 下游 `/v1/*` 访问口令，逗号或换行分隔 |
| `PROXY_ADMIN_KEYS` | 面板 `/api/*` 管理口令（不设则沿用下游口令） |
| `PROXY_MAX_REQUEST_MB` | 单个请求体上限 MB，默认 64，范围 1..1024 |
| `PROXY_RETENTION_DAYS` | 请求明细保留天数，默认 90，`0` = 永不清理 |
| `PORT`、`HOST` | 监听端口与绑定地址 |
| `PROXY_DIR`、`PROXY_NAME` | 实例目录与实例名（等于 `--dir` / `--name`） |
| `PROXY_AUTO_PORT`、`PROXY_AUTO_PORT_SPAN` | 等价于 `--auto-port` / `--auto-port-span` |
| `PROXY_NO_DOTENV` | 设为非空则不读 `.env`（测试隔离用） |
| `METRICS_DB` | SQLite 路径 |
| `PROXY_LOG`、`PROXY_LOG_MODE` | 日志文件与 `prod` / `debug` |
| `PROXY_SESSION_MODE` | 同 `--session-mode`，默认 `conv` |
| `UPSTREAM_BASE_URL` | 通用上游 base 地址（推荐），端点由程序拼接 |
| `UPSTREAM_CHAT_URL` | 显式 chat 完整地址，优先于 base 拼接 |
| `UPSTREAM_MODELS_URL` | 单独覆盖模型目录地址 |
| `UPSTREAM_RESPONSES_URL`、`UPSTREAM_MESSAGES_URL` | 通用 Responses / Messages 落点 |
| `UPSTREAM_GOOGLE_URL` | Google v1beta 根地址（模型与方法拼在其后） |
| `UPSTREAM_PROVIDER` | `auto` / `opencode` / `generic`，默认 `auto` |
| `UPSTREAM_SEND_SESSION_HEADER` | `auto` / `1` / `0`，默认 `auto` |
| `UPSTREAM_PROXY` | 上游代理 URL，`http://` 或 `socks5://` |
| `UPSTREAM_PROXY_ENABLED` | `0` 可临时关掉代理，地址保留 |
| `UPSTREAM_API_KEY`、`UPSTREAM_API_KEYS`、`UPSTREAM_KEY_MODE` | 通用 key 配置 |
| `UPSTREAM_TIMEOUT_CONNECT` / `UPSTREAM_TIMEOUT_TTFT` / `UPSTREAM_TIMEOUT_IDLE` | 三段超时（秒），默认 15 / 65 / 35 |
| `UPSTREAM_POOL_IDLE_SECONDS`、`UPSTREAM_POOL_MAX_IDLE` | 连接池空闲回收时间与空闲连接上限 |
| `UPSTREAM_TCP_KEEPALIVE` | `0` 关闭 TCP keepalive，默认开 |
| `UPSTREAM_BREAKER_THRESHOLD`、`UPSTREAM_BREAKER_OPEN_SECONDS` | 熔断阈值与冷却秒数，阈值 `0` = 关闭 |
| `UPSTREAM_CONN_RETRIES` | 建连阶段失败（请求未发出）的重试次数，默认 2，`0` = 不重试 |
| `UPSTREAM_HTTP2` | 上游连接启用 HTTP/2 多路复用，默认关（只走 HTTP/1.1）；`1` 开启，等价 `--http2` |
| `UPSTREAM_HTTP2_PING_SECONDS` | HTTP/2 连接空闲多少秒后发 PING 探活，默认 0（关闭）；需 `UPSTREAM_HTTP2=1` |
| `UPSTREAM_HTTP2_PING_TIMEOUT_SECONDS` | PING 等待 ACK 的超时秒数，默认 15；超时关闭该连接 |
| `UPSTREAM_HTTP2_WRITE_TIMEOUT_SECONDS` | HTTP/2 写数据无进展超时秒数，默认 0（关闭）；需 `UPSTREAM_HTTP2=1` |
| `UPSTREAM_HTTP2_LARGE_MB` | 请求体（含图片请求按整体体积）达到该 MB 时改走独立 HTTP/1.1 连接，不与其他流共享 h2 连接；默认 3.5，`0` = 关闭体积分流；需 `UPSTREAM_HTTP2=1` |
| `UPSTREAM_HTTP3` | 上游改用 HTTP/3（QUIC），默认关；仅直连可用且上游须为 `https://`，配了上游代理或端点含 `http://` 会被告警并忽略；生效时忽略 HTTP2 设置，等价 `--http3` |
| `UPSTREAM_URL` | 上一版的完整 chat 地址别名，仍兼容；有 `UPSTREAM_BASE_URL` 时忽略 |
| `OPENCODE_UPSTREAM`、`OPENCODE_UPSTREAM_MODELS` 等 `OPENCODE_*` | 老名，仍兼容；与通用名冲突时通用名优先 |

至少配一个上游 key，否则 `/v1` 不可用 —— 客户端不能自带。

---

---

## 开发与测试

### 不花额度做测试

自带一个假上游：四套协议的原生端点、流式与非流式、可注入延迟与故障。

```bash
# 起假上游（缓存命中 900、输出 7 个 token）
simple-llm-router mock --addr 127.0.0.1:45999

# 模拟慢首字 / 慢吐字 / 上游整体 503
simple-llm-router mock --ttft-delay 2s
simple-llm-router mock --chunk-delay 300ms
simple-llm-router mock --status 503

# 把代理指向它（不花额度）
UPSTREAM_BASE_URL=http://127.0.0.1:45999/v1 \
UPSTREAM_PROVIDER=generic UPSTREAM_API_KEY=dummy \
simple-llm-router --dir ./dev --port 8792 --no-sync --log-file dev.log
```

假上游还会记录收到的每一个请求（路径 / 模型 / 是否流式 / Authorization /
`x-opencode-session`），所以"代理到底发了什么头"这种问题可以在集成测试里直接
断言，而不是靠抓包。

### 测试是 Go 测试，不是脚本

```bash
go test ./...                 # 全部（含端到端：真的把二进制跑起来）
go test -short ./...          # 跳过端到端
go test -race ./internal/...  # 竞态检测（需要 cgo 与 gcc）
go vet ./...
gofmt -l .                    # 应为空
```

| 包 | 断言什么 |
|---|---|
| `internal/config` | 端点推导（base 拼接 / 显式覆盖 / 老变量兼容）、provider 推断、会话头开关、`.env` 解析（`export`、引号、值里的 `#`）、口令切分、代理 URL 解析、超时下限 |
| `internal/keypool` | 串行顺序、rendezvous 粘性与"少一个 key 时最小迁移"、淘汰状态机（402/429/401/5xx）、指数退避不溢出、状态持久化、明文不泄露 |
| `internal/session` | 指纹稳定性与区分度、易变文本归一化、前缀模式追加复用 / 改写换键、conv 模式纯函数定键、**重启后靠摘要认回会话**、四套协议投影成 chat 形状（含工具回环）、压缩摘要识别 |
| `internal/cachediag` | 首轮 / 追加 / 分叉定位 / 会话回退 / 客户端压缩 / 空闲过期五种结论，以及"短空隙命中归零必须报警而不是归因于 TTL" |
| `internal/usage` | 四套协议 usage 字段映射（Anthropic 的 `input+read+creation`、Gemini 的 `usageMetadata` / interactions）、流内首字判定（`response.created` 不算首字）、尾部 usage 扫描、错误体提取、请求体形状 |
| `internal/store` | begin/finish 记账、`in_flight` 收尾、首轮只标一次、两个速度口径、分页与筛选、CSV 带 BOM、key 状态整表覆盖、前缀摘要读写、`mark_stale` |
| `internal/upstream` | **SOCKS5 与 HTTP CONNECT 握手**（含认证、失败码）、直连回退、流内 idle 超时、熔断生命周期（closed→open→half_open→closed）、连接复用指标 |
| `internal/server` | 四协议转发、流式逐块透传、`stream_options.include_usage` 注入、count_tokens 不记账、Google v1beta（`x-goog-api-key` / `?key=` 鉴权、`alt=sse`、interactions、路径穿越拦截、透明端点鉴权、上游鉴权头按主机切换）、鉴权矩阵（口令绝不发往上游）、换 key 重试与归属改写、熔断快速失败、idle 超时记 504、**客户端断开记 499**、模型目录回退缓存、`X-Total-Count` |
| `e2e` | 构建真实二进制：**两个目录两个端口并行跑、各自独立的库、同目录第二个实例被拒、`--auto-port` 顺延** |

端到端测试会自己 `go build` 一份二进制、用随机端口起进程、轮询 `/health`
（不是固定 sleep），结束时杀掉进程 —— 所以 CI 上不会有残留。

> 为什么这些测试值钱：它们大多对应过一次真实的故障。比如
> "客户端断开必须记 499"那条 —— Windows 上抛的是 connection abort，不显式
> 归到 499 就会被记成上游的 200，把"用户取消"算成"成功"，成功率、token 与
> 费用统计一起被污染。又比如 "解析 `/proc/<pid>/stat` 要从最后一个 `)` 之后
> 切" —— comm 字段里的空格会让字段整体错位。

---

---

## 参与贡献

欢迎提 issue 和 PR。如果你要改缓存相关逻辑，请附上压测数据或日志片段说明改前
改后 —— 这个代码库有个习惯：看起来「显然正确」的优化，实测往往是错的。

### CI 做什么，发布什么产物

**`ci.yml` —— 只跑测试，不发布任何东西。** 每次 push 和 PR 触发：

| 步骤 | 检查什么 |
|---|---|
| `gofmt -l .` | 格式统一，输出必须为空 |
| `go vet ./...` | 静态检查 |
| `go test ./...` | 全部测试（含端到端） |
| `go test -race ./internal/...` | 竞态检测，只在 Linux 腿跑（Windows 上 race detector 需要额外工具链） |
| `go build` 交叉编译 | `windows/amd64`、`linux/amd64`、`linux/arm64`、`darwin/amd64`、`darwin/arm64` 都能构建 |

矩阵覆盖 Ubuntu 与 Windows；macOS 不进测试矩阵（托管 macOS 按 10 倍计费、
队列经常分配不到机器，得到一个和代码无关的红叉），但**交叉编译产物里有 macOS**
—— 编译能过就说明没有平台特有的代码路径被写在错误的文件里。

**`release.yml` —— 只在打 tag 时发布。** push 一个 `v1.2.3`，它会先重跑测试，
再把**编译好的二进制**挂到 GitHub Release：

```
simple-llm-router-v1.2.3-windows-amd64.zip
simple-llm-router-v1.2.3-linux-amd64.tar.gz
simple-llm-router-v1.2.3-linux-arm64.tar.gz
simple-llm-router-v1.2.3-darwin-amd64.tar.gz
simple-llm-router-v1.2.3-darwin-arm64.tar.gz
SHA256SUMS.txt
```

**编译产物就是最终产物**：零运行时依赖（`CGO_ENABLED=0`，SQLite 用纯 Go
实现），不需要额外的打包器、签名链或每平台一套构建矩阵。压缩包里是二进制 + `README` +
`.env.example` + 三个平台的启动脚本。

