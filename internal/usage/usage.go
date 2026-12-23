// Package usage 解析四套协议的用量字段，以及流式响应里的“首字”判定。
//
// 四套协议的 usage 字段名完全不同，但语义一一对应：
//
//	chat       prompt_tokens / completion_tokens / *_tokens_details
//	responses  input_tokens  / output_tokens     / *_tokens_details
//	messages   input_tokens  / output_tokens     / cache_read_input_tokens
//	google     usageMetadata(promptTokenCount / candidatesTokenCount / ...)
//	           interactions 的 usage(total_input_tokens / total_output_tokens / ...)
//
// 费用块方面 chat / responses / messages 同名（usage.cost + usage.opencode.*），
// Google 原生协议在 usageMetadata.cost / usageMetadata.opencode（interactions 在
// usage 里），字段形状一致，只是外层容器不同。
package usage

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// 协议名。同时用于记账（requests.protocol）和响应解析。
const (
	ProtoChat      = "chat"
	ProtoResponses = "responses"
	ProtoMessages  = "messages"
	ProtoGoogle    = "google"
)

// Usage 是统一后的用量。
type Usage struct {
	PromptTokens    int      `json:"prompt_tokens"`
	CachedTokens    int      `json:"cached_tokens"`
	OutputTokens    int      `json:"output_tokens"`
	ReasoningTokens int      `json:"reasoning_tokens"`
	CostUSD         *float64 `json:"cost_usd"`
	ListCostUSD     *float64 `json:"list_cost_usd"`
	AllowanceUSD    *float64 `json:"allowance_usd"`
	BillingSource   string   `json:"billing_source"`
}

func num(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	}
	return 0, false
}

func numPtr(v any) *float64 {
	if v == nil {
		return nil
	}
	if f, ok := num(v); ok {
		return &f
	}
	return nil
}

func stringOf(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func mapOf(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return nil
}

func intOf(m map[string]any, key string) int {
	if m == nil {
		return 0
	}
	if f, ok := num(m[key]); ok {
		return int(f)
	}
	return 0
}

// intOfAny 依次尝试多个字段名，返回第一个存在的数值。Google 原生协议里
// generateContent 用 camelCase、interactions 用 snake_case，字段名不同但
// 语义相同，靠这里归一。
func intOfAny(m map[string]any, keys ...string) int {
	if m == nil {
		return 0
	}
	for _, key := range keys {
		if v, ok := m[key]; ok && v != nil {
			if f, ok := num(v); ok {
				return int(f)
			}
		}
	}
	return 0
}

// FromObject 从完整的响应对象里取 usage 与费用。
//
// 费用字段口径（上游 /docs/console/api/inference#cost）：
//
//	usage.cost                 实际向你计费的美元；Go 额度内为 0
//	usage.opencode.list_cost   按模型牌价算的美元（含峰时/长上下文溢价）
//	usage.opencode.allowance   仅 Go：本次消耗了多少额度美元
//	usage.opencode.billing_source  free/balance/go/go-plus/byok
//
// 注意：部分模型不带 opencode 块（如 deepseek-v4-pro），此时费用留空而非记 0，
// 以便和“确实免费”区分开。
func FromObject(d map[string]any, proto string) Usage {
	var u map[string]any
	if proto == ProtoGoogle {
		// Gemini generateContent 把用量与费用放在 usageMetadata；interactions
		// 放在 usage。两者字段名一套 camelCase、一套 snake_case，统一在这里
		// 映射到同一组内部字段。
		u = mapOf(d["usageMetadata"])
		if u == nil {
			u = mapOf(d["usage"])
		}
	} else {
		u = mapOf(d["usage"])
	}
	if u == nil {
		return Usage{}
	}
	var pdet, cdet map[string]any
	var ptok, otok any
	switch proto {
	case ProtoResponses:
		pdet = mapOf(u["input_tokens_details"])
		cdet = mapOf(u["output_tokens_details"])
		ptok, otok = u["input_tokens"], u["output_tokens"]
	case ProtoMessages:
		// Anthropic 口径：input_tokens 只是“没命中缓存的剩余部分”，
		// 总输入 = input + cache_read + cache_creation。直接拿 input_tokens
		// 当 prompt 会让命中率算成几万个百分点（实测 cache_read=5411 /
		// input=13 -> 41623%）。cache_read 才是“命中”，cache_creation 是
		// “写缓存”，不算命中。
		pdet = map[string]any{"cached_tokens": u["cache_read_input_tokens"]}
		thinking := mapOf(u["output_tokens_details"])
		cdet = map[string]any{"reasoning_tokens": nil}
		if thinking != nil {
			cdet["reasoning_tokens"] = thinking["thinking_tokens"]
		}
		sum := intOf(u, "input_tokens") + intOf(u, "cache_read_input_tokens") +
			intOf(u, "cache_creation_input_tokens")
		ptok, otok = float64(sum), u["output_tokens"]
	case ProtoGoogle:
		// Gemini 的 candidatesTokenCount / total_output_tokens 只算可见输出，
		// 思考 token 另算（totalTokenCount 才包含它）。与 OpenAI 的
		// output_tokens 含 reasoning 的口径对齐：输出 = 候选 + 思考，
		// reasoning 单列思考数。cachedContentTokenCount 已包含在 prompt 里，
		// 与 chat 的 prompt_tokens 口径一致。
		cand := intOfAny(u, "candidatesTokenCount", "total_output_tokens", "output_tokens")
		thought := intOfAny(u, "thoughtsTokenCount", "total_thought_tokens", "reasoning_tokens")
		return Usage{
			PromptTokens:    intOfAny(u, "promptTokenCount", "total_input_tokens", "input_tokens"),
			CachedTokens:    intOfAny(u, "cachedContentTokenCount", "total_cached_tokens", "cached_tokens"),
			OutputTokens:    cand + thought,
			ReasoningTokens: thought,
			CostUSD:         numPtr(u["cost"]),
			ListCostUSD:     numPtr(mapOf(u["opencode"])["list_cost"]),
			AllowanceUSD:    numPtr(mapOf(u["opencode"])["allowance"]),
			BillingSource:   stringOf(mapOf(u["opencode"])["billing_source"]),
		}
	default:
		pdet = mapOf(u["prompt_tokens_details"])
		cdet = mapOf(u["completion_tokens_details"])
		ptok, otok = u["prompt_tokens"], u["completion_tokens"]
	}
	oc := mapOf(u["opencode"])
	var listCost, allowance *float64
	var billing string
	if oc != nil {
		listCost = numPtr(oc["list_cost"])
		allowance = numPtr(oc["allowance"])
		if s, ok := oc["billing_source"].(string); ok {
			billing = s
		}
	}
	p, _ := num(ptok)
	o, _ := num(otok)
	return Usage{
		PromptTokens:    int(p),
		CachedTokens:    intOf(pdet, "cached_tokens"),
		OutputTokens:    int(o),
		ReasoningTokens: intOf(cdet, "reasoning_tokens"),
		CostUSD:         numPtr(u["cost"]),
		ListCostUSD:     listCost,
		AllowanceUSD:    allowance,
		BillingSource:   billing,
	}
}

// ParseBytes 解析一个完整的响应体。
func ParseBytes(data []byte, proto string) Usage {
	var d map[string]any
	if err := json.Unmarshal(data, &d); err != nil {
		return Usage{}
	}
	return FromObject(d, proto)
}

// respFirstEvents：responses 流里哪些事件代表“模型开始吐内容”。
//
// response.created / response.in_progress 只是握手，早于任何生成，把它们算成
// 首字会让 TTFT 少算几十毫秒甚至上百毫秒。reasoning 的 delta 事件算首字，
// 与 chat 侧把 delta.reasoning_content 计入首字的口径一致。
var respFirstEvents = map[string]bool{
	"response.output_text.delta":             true,
	"response.function_call_arguments.delta": true,
	"response.reasoning_summary_text.delta":  true,
	"response.reasoning_text.delta":          true,
}

// SSEHasContent 判断一行 SSE 是不是“有实际内容的首字”。
func SSEHasContent(line []byte, proto string) bool {
	if !bytes.HasPrefix(line, []byte("data:")) {
		return false
	}
	payload := bytes.TrimSpace(line[5:])
	if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
		return false
	}
	var d map[string]any
	if err := json.Unmarshal(payload, &d); err != nil {
		return false
	}
	switch proto {
	case ProtoMessages:
		t, _ := d["type"].(string)
		switch t {
		case "content_block_delta":
			// 与 chat 的 reasoning_content 口径一致：思考流也算首字。
			dt, _ := mapOf(d["delta"])["type"].(string)
			return dt == "text_delta" || dt == "input_json_delta" || dt == "thinking_delta"
		case "content_block_start":
			// thinking 块的 start 早于任何可见内容，不算首字。
			bt, _ := mapOf(d["content_block"])["type"].(string)
			return bt == "text" || bt == "tool_use"
		}
		return false
	case ProtoResponses:
		t, _ := d["type"].(string)
		if respFirstEvents[t] {
			return true
		}
		if t == "response.output_item.added" {
			// reasoning item 的 added 早于任何可见内容，只表示“开始思考”。
			it, _ := mapOf(d["item"])["type"].(string)
			return it == "message" || it == "function_call"
		}
		return false
	case ProtoGoogle:
		return googleSSEHasContent(d)
	}
	for _, ch := range listOf(d["choices"]) {
		dl := mapOf(mapOf(ch)["delta"])
		if dl == nil {
			continue
		}
		if s, ok := dl["content"].(string); ok && s != "" {
			return true
		}
		if s, ok := dl["reasoning_content"].(string); ok && s != "" {
			return true
		}
		if tc, ok := dl["tool_calls"].([]any); ok && len(tc) > 0 {
			return true
		}
	}
	return false
}

// SSEIsDone 判断一行 SSE 是不是 data: [DONE] 结束标记。
func SSEIsDone(line []byte) bool {
	if !bytes.HasPrefix(line, []byte("data:")) {
		return false
	}
	return bytes.Equal(bytes.TrimSpace(line[5:]), []byte("[DONE]"))
}

// SSEIsTerminal 判断一行 SSE 是否代表“这次生成已经结束”的终止帧。
//
// 与 [DONE] 分开的原因：chat 协议先给 finish_reason、再另起一帧给 [DONE]
// （实测 deepseek-v4.1-flash-eco 两帧相隔约 1ms），客户端收到 finish_reason
// 就可能关流。这里只看终止语义，供代理识别“客户端其实已拿到完整结果”。
func SSEIsTerminal(line []byte, proto string) bool {
	if !bytes.HasPrefix(line, []byte("data:")) {
		return false
	}
	payload := bytes.TrimSpace(line[5:])
	if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
		return false
	}
	var d map[string]any
	if err := json.Unmarshal(payload, &d); err != nil {
		return false
	}
	switch proto {
	case ProtoMessages:
		t, _ := d["type"].(string)
		if t == "message_stop" {
			return true
		}
		if t == "message_delta" {
			if sr, ok := mapOf(d["delta"])["stop_reason"].(string); ok && sr != "" {
				return true
			}
		}
		return false
	case ProtoResponses:
		t, _ := d["type"].(string)
		return t == "response.completed" || t == "response.failed" ||
			t == "response.incomplete"
	case ProtoGoogle:
		return googleSSEIsTerminal(d)
	}
	for _, ch := range listOf(d["choices"]) {
		if fr, ok := mapOf(ch)["finish_reason"].(string); ok && fr != "" {
			return true
		}
	}
	return false
}

// googleSSEHasContent 判断 Google 原生协议的一帧是否已有可见输出。
//
// generateContent 看 candidates[].content.parts[]：text 非空、functionCall
// 或 inlineData 都算首字；thought 文本也算（与 messages 的 thinking_delta
// 口径一致）。interactions 看 step.delta 事件的 delta：text 非空、思考摘要
// 的 content.text、图片与函数调用参数都算首字；thought_signature 这类只有
// 密文的帧不算。
func googleSSEHasContent(d map[string]any) bool {
	ev := stringOf(d["event_type"])
	if ev == "" {
		ev = stringOf(d["type"])
	}
	if ev != "" {
		if ev != "step.delta" {
			return false
		}
		delta := mapOf(d["delta"])
		if delta == nil {
			return false
		}
		dt := stringOf(delta["type"])
		if s := stringOf(delta["text"]); s != "" && dt != "thought_signature" {
			return true
		}
		// thought_summary 的文本在 delta.content.text 里。
		if c := mapOf(delta["content"]); c != nil && stringOf(c["text"]) != "" {
			return true
		}
		// 图片增量：{"type":"image","mime_type":...,"data":...}。
		if dt == "image" {
			return true
		}
		if strings.Contains(dt, "function") || strings.Contains(dt, "tool") ||
			delta["arguments"] != nil || delta["function_call"] != nil {
			return true
		}
		return false
	}
	for _, craw := range listOf(d["candidates"]) {
		content := mapOf(mapOf(craw)["content"])
		for _, praw := range listOf(content["parts"]) {
			part := mapOf(praw)
			if part == nil {
				continue
			}
			if s := stringOf(part["text"]); s != "" {
				return true
			}
			if part["functionCall"] != nil || part["function_call"] != nil ||
				part["inlineData"] != nil || part["inline_data"] != nil {
				return true
			}
		}
	}
	return false
}

// googleSSEIsTerminal 判断 Google 原生协议的终止帧。
//
// generateContent 看候选的 finishReason；interactions 看 interaction.* 终态
// 事件。有些实现把 usageMetadata 单独放在一个没有 candidates 的收尾块里，
// 也按终止帧处理。
func googleSSEIsTerminal(d map[string]any) bool {
	ev := stringOf(d["event_type"])
	if ev == "" {
		ev = stringOf(d["type"])
	}
	switch ev {
	case "interaction.completed", "interaction.failed", "interaction.incomplete",
		"interaction.cancelled":
		return true
	}
	cands := listOf(d["candidates"])
	for _, craw := range cands {
		if fr := stringOf(mapOf(craw)["finishReason"]); fr != "" {
			return true
		}
	}
	return len(cands) == 0 && len(mapOf(d["usageMetadata"])) > 0
}

func listOf(v any) []any {
	if l, ok := v.([]any); ok {
		return l
	}
	return nil
}

// scanMessagesUsage 合并 Anthropic 流式里的两份 usage。
//
// 标准 Anthropic 格式里 message_start 的 message.usage 带 input_tokens /
// cache_read_input_tokens / cache_creation_input_tokens，而尾部 message_delta
// 的 usage 通常只有 output_tokens。只从尾部倒着取第一条 usage 帧会把输入
// 与缓存字段记成 0。这里正序扫一遍并合并：数值字段以后出现的**非零**值为准，
// 其余字段以后出现者为准（这样 message_delta 若带了完整 usage 仍优先）。
func scanMessagesUsage(lines [][]byte) Usage {
	merged := map[string]any{}
	for _, raw := range lines {
		line := bytes.TrimSpace(raw)
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(line[5:])
		if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
			continue
		}
		var d map[string]any
		if err := json.Unmarshal(payload, &d); err != nil {
			continue
		}
		for _, u := range []map[string]any{
			mapOf(mapOf(d["message"])["usage"]),
			mapOf(d["usage"]),
		} {
			for k, v := range u {
				if _, exists := merged[k]; exists {
					if f, ok := num(v); ok && f == 0 {
						continue
					}
				}
				merged[k] = v
			}
		}
	}
	if len(merged) == 0 {
		return Usage{}
	}
	return FromObject(map[string]any{"usage": merged}, ProtoMessages)
}

// ScanStreamUsage 在 ScanUsage 的基础上额外接收流的首段 head。
//
// Anthropic Messages 的 message_start（带 input/cache token）在流的最开头，
// 长回复里它早已滑出 16KB 尾窗，只靠 tail 仍然会把输入与缓存记成 0。这里把
// head 与 tail 拼起来交给 ScanUsage；两段有重叠（短流）也无妨，合并规则对
// 重复的 usage 字段是幂等的。其余协议的用量都在尾部，忽略 head。
func ScanStreamUsage(head, tail []byte, proto string) Usage {
	if proto != ProtoMessages || len(head) == 0 {
		return ScanUsage(tail, proto)
	}
	combined := make([]byte, 0, len(head)+len(tail))
	combined = append(combined, head...)
	combined = append(combined, tail...)
	return ScanUsage(combined, proto)
}

// ScanUsage 从流的尾部（最后 16KB）倒着找 usage 结算帧。
func ScanUsage(tail []byte, proto string) Usage {
	if len(tail) == 0 {
		return Usage{}
	}
	lines := bytes.Split(tail, []byte("\n"))
	if proto == ProtoMessages {
		return scanMessagesUsage(lines)
	}
	for i := len(lines) - 1; i >= 0; i-- {
		raw := bytes.TrimSpace(lines[i])
		if !bytes.HasPrefix(raw, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(raw[5:])
		if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
			continue
		}
		var d map[string]any
		if err := json.Unmarshal(payload, &d); err != nil {
			continue
		}
		switch proto {
		case ProtoResponses:
			// responses 的用量挂在事件里：终止帧形如
			// {"type":"response.completed","response":{"usage":{...}}}。
			u := mapOf(d["usage"])
			if u == nil {
				u = mapOf(mapOf(d["response"])["usage"])
			}
			if len(u) > 0 {
				return FromObject(map[string]any{"usage": u}, proto)
			}
			continue
		case ProtoGoogle:
			// generateContent 流式在最后一个数据块的 usageMetadata；interactions
			// 在 interaction.completed 事件的 interaction.usage（或顶层 usage）。
			if len(mapOf(d["usageMetadata"])) > 0 {
				return FromObject(d, proto)
			}
			if inter := mapOf(d["interaction"]); len(inter) > 0 {
				if u := mapOf(inter["usage"]); len(u) > 0 {
					return FromObject(map[string]any{"usage": u}, proto)
				}
			}
			if u := mapOf(d["usage"]); len(u) > 0 {
				return FromObject(d, proto)
			}
			continue
		}
		if u := mapOf(d["usage"]); len(u) > 0 {
			return FromObject(d, proto)
		}
	}
	return Usage{}
}

// ExtractError 从上游错误体里取出最有用的一句话。
func ExtractError(detail []byte) string {
	var d map[string]any
	if err := json.Unmarshal(detail, &d); err == nil {
		switch e := d["error"].(type) {
		case map[string]any:
			if m, ok := e["message"].(string); ok && m != "" {
				return truncate(m, 200)
			}
			if t, ok := e["type"].(string); ok && t != "" {
				return truncate(t, 200)
			}
			return ""
		case string:
			return truncate(e, 200)
		case nil:
			return ""
		default:
			return truncate(fmt.Sprintf("%v", e), 200)
		}
	}
	return truncate(string(detail), 200)
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// BodyShape 把请求体的“形状”压成一行：顶层字段类型 + 每条消息的 role/content 类型。
//
// 为什么需要：上游回 4xx 时给的是 "The request is invalid. Please check the
// request parameters." 这种通用文案，到底哪个字段不对完全看不出来。实测下来
// 最常见的两类是“数值字段被客户端写成字符串”（max_tokens="32"）和
// “content 不是字符串”（dict / list / 数字），这一行足以定位。
//
// 只记字段名与类型、不记内容 —— 所以可以默认开着，不会把 prompt 写进日志。
func BodyShape(body map[string]any, maxMsgs, maxKeys int) string {
	var parts []string
	n := 0
	for k, v := range body {
		if n >= maxKeys {
			parts = append(parts, fmt.Sprintf("+%d", len(body)-maxKeys))
			break
		}
		parts = append(parts, k+":"+typeName(v))
		n++
	}
	keys := strings.Join(parts, ", ")

	var shape []string
	switch msgs := body["messages"].(type) {
	case []any:
		for i, m := range msgs {
			if i >= maxMsgs {
				shape = append(shape, fmt.Sprintf("+%d", len(msgs)-maxMsgs))
				break
			}
			mm, ok := m.(map[string]any)
			if !ok {
				shape = append(shape, typeName(m))
				continue
			}
			var ct string
			switch c := mm["content"].(type) {
			case string:
				ct = fmt.Sprintf("str(%d)", len(c))
			case []any:
				ct = fmt.Sprintf("list(%d)", len(c))
			case nil:
				ct = "null"
			default:
				ct = typeName(c)
			}
			extra := ""
			if mm["tool_calls"] != nil {
				extra = "+tools"
			}
			shape = append(shape, fmt.Sprintf("%v:%s%s", mm["role"], ct, extra))
		}
	case nil:
		// 没有 messages（responses / messages 协议）—— 不算异常
	default:
		shape = append(shape, "not-a-list:"+typeName(msgs))
	}
	return fmt.Sprintf("keys={%s} msgs=[%s]", keys, strings.Join(shape, ", "))
}

func typeName(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case float64, int, int64, json.Number:
		return "number"
	case bool:
		return "bool"
	case []any:
		return "list"
	case map[string]any:
		return "dict"
	}
	return fmt.Sprintf("%T", v)
}
