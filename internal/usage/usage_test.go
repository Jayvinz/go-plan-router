package usage

import (
	"encoding/json"
	"testing"
)

func decode(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("bad json: %v", err)
	}
	return m
}

func TestChatUsageAndCost(t *testing.T) {
	body := decode(t, `{"usage":{
		"prompt_tokens": 1000, "completion_tokens": 200,
		"prompt_tokens_details": {"cached_tokens": 800},
		"completion_tokens_details": {"reasoning_tokens": 50},
		"cost": 0,
		"opencode": {"list_cost": 0.12, "allowance": 0.06, "billing_source": "go"}
	}}`)
	u := FromObject(body, ProtoChat)
	if u.PromptTokens != 1000 || u.CachedTokens != 800 || u.OutputTokens != 200 {
		t.Fatalf("token 解析错误: %+v", u)
	}
	if u.ReasoningTokens != 50 {
		t.Fatalf("推理 token = %d", u.ReasoningTokens)
	}
	if u.CostUSD == nil || *u.CostUSD != 0 {
		t.Fatal("cost 为 0 也要保留（0 与缺失含义不同：0 是确认为免费）")
	}
	if u.ListCostUSD == nil || *u.ListCostUSD != 0.12 {
		t.Fatalf("list_cost = %v", u.ListCostUSD)
	}
	if u.AllowanceUSD == nil || *u.AllowanceUSD != 0.06 {
		t.Fatalf("allowance = %v", u.AllowanceUSD)
	}
	if u.BillingSource != "go" {
		t.Fatalf("billing_source = %q", u.BillingSource)
	}
}

func TestMissingOpencodeBlockLeavesCostEmpty(t *testing.T) {
	// 部分模型（如 deepseek-v4-pro）不带 opencode 块。此时费用必须留空而不是
	// 记 0，否则"确实免费"和"没有数据"就分不开了。
	u := FromObject(decode(t, `{"usage":{"prompt_tokens":10,"completion_tokens":2}}`), ProtoChat)
	if u.ListCostUSD != nil || u.AllowanceUSD != nil || u.CostUSD != nil {
		t.Fatalf("缺失的费用字段应为 nil: %+v", u)
	}
}

func TestAnthropicUsageTotals(t *testing.T) {
	// input_tokens 只是"没命中缓存的剩余部分"，总和必须把 cache_read 与
	// cache_creation 加回来。直接拿 input_tokens 当 prompt 会算出 41623%
	// 这样的命中率（实测）。
	body := decode(t, `{"usage":{
		"input_tokens": 13,
		"cache_read_input_tokens": 5411,
		"cache_creation_input_tokens": 100,
		"output_tokens": 42,
		"output_tokens_details": {"thinking_tokens": 20}
	}}`)
	u := FromObject(body, ProtoMessages)
	want := 13 + 5411 + 100
	if u.PromptTokens != want {
		t.Fatalf("总输入 = %d, want %d", u.PromptTokens, want)
	}
	if u.CachedTokens != 5411 {
		t.Fatalf("命中应为 cache_read = %d", u.CachedTokens)
	}
	if u.ReasoningTokens != 20 {
		t.Fatalf("thinking tokens = %d", u.ReasoningTokens)
	}
	if u.OutputTokens != 42 {
		t.Fatalf("输出 = %d", u.OutputTokens)
	}
}

func TestResponsesUsage(t *testing.T) {
	body := decode(t, `{"usage":{
		"input_tokens": 500, "output_tokens": 80,
		"input_tokens_details": {"cached_tokens": 400},
		"output_tokens_details": {"reasoning_tokens": 10}
	}}`)
	u := FromObject(body, ProtoResponses)
	if u.PromptTokens != 500 || u.CachedTokens != 400 || u.OutputTokens != 80 {
		t.Fatalf("responses usage 解析错误: %+v", u)
	}
	if u.ReasoningTokens != 10 {
		t.Fatalf("reasoning = %d", u.ReasoningTokens)
	}
}

func TestSSEHasContentChat(t *testing.T) {
	cases := []struct {
		line string
		want bool
	}{
		{`data: {"choices":[{"delta":{"content":"H"}}]}`, true},
		{`data: {"choices":[{"delta":{"reasoning_content":"想"}}]}`, true},
		{`data: {"choices":[{"delta":{"tool_calls":[{"id":"1"}]}}]}`, true},
		{`data: {"choices":[{"delta":{}}]}`, false},
		{`data: {"usage":{"prompt_tokens":1}}`, false},
		{`data: [DONE]`, false},
		{`: keep-alive`, false},
	}
	for _, c := range cases {
		if got := SSEHasContent([]byte(c.line), ProtoChat); got != c.want {
			t.Errorf("SSEHasContent(%q) = %v, want %v", c.line, got, c.want)
		}
	}
}

func TestSSEHasContentResponses(t *testing.T) {
	cases := []struct {
		line string
		want bool
	}{
		{`data: {"type":"response.output_text.delta","delta":"H"}`, true},
		{`data: {"type":"response.function_call_arguments.delta","delta":"{"}`, true},
		// created / in_progress 只是握手，算成首字会让 TTFT 少算几十毫秒
		{`data: {"type":"response.created"}`, false},
		{`data: {"type":"response.in_progress"}`, false},
		// reasoning item 的 added 早于任何可见内容
		{`data: {"type":"response.output_item.added","item":{"type":"reasoning"}}`, false},
		{`data: {"type":"response.output_item.added","item":{"type":"message"}}`, true},
	}
	for _, c := range cases {
		if got := SSEHasContent([]byte(c.line), ProtoResponses); got != c.want {
			t.Errorf("SSEHasContent(%q) = %v, want %v", c.line, got, c.want)
		}
	}
}

func TestSSEHasContentMessages(t *testing.T) {
	cases := []struct {
		line string
		want bool
	}{
		{`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"H"}}`, true},
		{`data: {"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"想"}}`, true},
		{`data: {"type":"content_block_start","content_block":{"type":"text"}}`, true},
		// thinking 块的 start 早于任何可见内容
		{`data: {"type":"content_block_start","content_block":{"type":"thinking"}}`, false},
		{`data: {"type":"message_start"}`, false},
	}
	for _, c := range cases {
		if got := SSEHasContent([]byte(c.line), ProtoMessages); got != c.want {
			t.Errorf("SSEHasContent(%q) = %v, want %v", c.line, got, c.want)
		}
	}
}

func TestScanUsageFromTail(t *testing.T) {
	tail := []byte("event: x\ndata: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n" +
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":3," +
		"\"prompt_tokens_details\":{\"cached_tokens\":7}}}\n\ndata: [DONE]\n\n")
	u := ScanUsage(tail, ProtoChat)
	if u.PromptTokens != 11 || u.CachedTokens != 7 || u.OutputTokens != 3 {
		t.Fatalf("从尾部扫描 usage 失败: %+v", u)
	}
}

func TestScanUsageMessagesPrefersMessageDelta(t *testing.T) {
	// message_start 里的 usage 只有 token；message_delta 才是完整那份。
	tail := []byte(`data: {"type":"message_start","message":{"usage":{"input_tokens":5}}}` + "\n\n" +
		`data: {"type":"message_delta","usage":{"input_tokens":5,"cache_read_input_tokens":100,"output_tokens":9}}` + "\n\n")
	u := ScanUsage(tail, ProtoMessages)
	if u.PromptTokens != 105 {
		t.Fatalf("应取 message_delta 的完整 usage, 得到 prompt=%d", u.PromptTokens)
	}
	if u.CachedTokens != 100 || u.OutputTokens != 9 {
		t.Fatalf("usage = %+v", u)
	}
}

func TestScanUsageMessagesMergesStartAndDelta(t *testing.T) {
	// 标准 Anthropic 格式：message_start 带 input/cache 计数，message_delta
	// 只有 output_tokens。旧实现倒着取第一条 usage 帧，会把输入与缓存记成 0。
	tail := []byte(`data: {"type":"message_start","message":{"usage":{"input_tokens":100,"cache_read_input_tokens":50,"cache_creation_input_tokens":10,"output_tokens":1}}}` + "\n\n" +
		`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"hi"}}` + "\n\n" +
		`data: {"type":"message_delta","usage":{"output_tokens":42}}` + "\n\n" +
		`data: {"type":"message_stop"}` + "\n\n")
	u := ScanUsage(tail, ProtoMessages)
	if u.PromptTokens != 160 || u.CachedTokens != 50 || u.OutputTokens != 42 {
		t.Fatalf("合并 usage 失败: %+v", u)
	}
}

func TestScanStreamUsageKeepsHeadWhenTailScrolled(t *testing.T) {
	// 长流里 message_start 早已滑出 16KB 尾窗，只剩尾部 message_delta。
	head := []byte(`data: {"type":"message_start","message":{"usage":{"input_tokens":800,"cache_read_input_tokens":600,"output_tokens":1}}}` + "\n\n")
	tail := []byte(`data: {"type":"message_delta","usage":{"output_tokens":123}}` + "\n\n" +
		`data: {"type":"message_stop"}` + "\n\n")
	u := ScanStreamUsage(head, tail, ProtoMessages)
	if u.PromptTokens != 1400 || u.CachedTokens != 600 || u.OutputTokens != 123 {
		t.Fatalf("应合并首段与尾段 usage: %+v", u)
	}
	// 其它协议忽略 head，只按尾段解析。
	chatTail := []byte(`data: {"choices":[{"delta":{"content":"x"}}]}` + "\n\n")
	if got := ScanStreamUsage(head, chatTail, ProtoChat); got.PromptTokens != 0 || got.OutputTokens != 0 {
		t.Fatalf("非 Messages 协议不该读 head: %+v", got)
	}
}

func TestScanUsageResponses(t *testing.T) {
	tail := []byte(`event: response.completed` + "\n" +
		`data: {"type":"response.completed","response":{"usage":{"input_tokens":20,"output_tokens":4}}}` + "\n\n")
	u := ScanUsage(tail, ProtoResponses)
	if u.PromptTokens != 20 || u.OutputTokens != 4 {
		t.Fatalf("responses 终止事件里的 usage 没取到: %+v", u)
	}
}

func TestExtractError(t *testing.T) {
	if got := ExtractError([]byte(`{"error":{"message":"model not found"}}`)); got != "model not found" {
		t.Fatalf("got %q", got)
	}
	if got := ExtractError([]byte(`{"error":"plain string"}`)); got != "plain string" {
		t.Fatalf("got %q", got)
	}
	if got := ExtractError([]byte(`<html>502</html>`)); got != "<html>502</html>" {
		t.Fatalf("非 JSON 应原样截断: %q", got)
	}
}

func TestBodyShape(t *testing.T) {
	body := decode(t, `{"model":"m","max_tokens":"32","messages":[
		{"role":"user","content":"hi"},
		{"role":"assistant","content":null,"tool_calls":[{"id":"1"}]}
	]}`)
	got := BodyShape(body, 5, 12)
	for _, want := range []string{"model:string", "max_tokens:string", "user:str(2)",
		"assistant:null+tools"} {
		if !contains(got, want) {
			t.Fatalf("形状描述里缺少 %q: %s", want, got)
		}
	}
	// 只记类型不记内容 —— 不能把 prompt 写进日志
	if contains(got, "hi") {
		t.Fatalf("不该把消息内容写进形状描述: %s", got)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func TestSSETerminalAndDone(t *testing.T) {
	chatFinish := []byte(`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`)
	chatDelta := []byte(`data: {"choices":[{"index":0,"delta":{"content":"x"},"finish_reason":null}]}`)
	if !SSEIsTerminal(chatFinish, ProtoChat) {
		t.Fatal("chat 的 finish_reason 应判为终止帧")
	}
	if SSEIsTerminal(chatDelta, ProtoChat) || SSEIsTerminal(chatDelta, ProtoMessages) {
		t.Fatal("finish_reason:null 不是终止帧")
	}
	if SSEIsTerminal(chatFinish, ProtoMessages) {
		t.Fatal("chat 帧不该按 messages 判终止")
	}
	if !SSEIsTerminal([]byte(`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"}}`), ProtoMessages) ||
		!SSEIsTerminal([]byte(`data: {"type":"message_stop"}`), ProtoMessages) {
		t.Fatal("messages 的 stop_reason / message_stop 应判为终止帧")
	}
	if SSEIsTerminal([]byte(`data: {"type":"message_delta","delta":{"stop_reason":null}}`), ProtoMessages) {
		t.Fatal("stop_reason:null 不是终止帧")
	}
	if !SSEIsTerminal([]byte(`data: {"type":"response.completed","response":{"id":"r"}}`), ProtoResponses) {
		t.Fatal("response.completed 应判为终止帧")
	}
	if !SSEIsDone([]byte(`data: [DONE]`)) || SSEIsDone(chatFinish) {
		t.Fatal("SSEIsDone 只认 data: [DONE]")
	}
}
