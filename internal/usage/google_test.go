package usage

import "testing"

func TestGoogleUsageMetadata(t *testing.T) {
	body := decode(t, `{
		"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}],
		"usageMetadata":{
			"promptTokenCount": 1000,
			"cachedContentTokenCount": 800,
			"candidatesTokenCount": 150,
			"thoughtsTokenCount": 50,
			"totalTokenCount": 1200,
			"cost": 0,
			"opencode": {"list_cost": 0.12, "allowance": 0.06, "billing_source": "go"}
		}
	}`)
	u := FromObject(body, ProtoGoogle)
	if u.PromptTokens != 1000 || u.CachedTokens != 800 {
		t.Fatalf("输入/命中解析错误: %+v", u)
	}
	// Gemini 的 candidatesTokenCount 不含思考 token，输出按 OpenAI 口径含思考。
	if u.OutputTokens != 200 || u.ReasoningTokens != 50 {
		t.Fatalf("输出/思考解析错误: %+v", u)
	}
	if u.CostUSD == nil || *u.CostUSD != 0 {
		t.Fatal("cost=0 必须保留")
	}
	if u.ListCostUSD == nil || *u.ListCostUSD != 0.12 {
		t.Fatalf("list_cost = %v", u.ListCostUSD)
	}
	if u.AllowanceUSD == nil || *u.AllowanceUSD != 0.06 || u.BillingSource != "go" {
		t.Fatalf("opencode 费用块 = %+v", u)
	}
}

func TestGoogleInteractionsUsage(t *testing.T) {
	// 真实形状：total_tokens = input + output + thought（output 不含 thought）。
	body := decode(t, `{
		"id":"v1_x","status":"completed",
		"usage":{
			"total_tokens":346,
			"total_input_tokens":11,
			"total_cached_tokens":7,
			"total_output_tokens":90,
			"total_tool_use_tokens":0,
			"total_thought_tokens":245,
			"opencode":{"list_cost":0.01,"allowance":0.005,"billing_source":"go"}
		}
	}`)
	u := FromObject(body, ProtoGoogle)
	if u.PromptTokens != 11 || u.CachedTokens != 7 {
		t.Fatalf("输入/命中解析错误: %+v", u)
	}
	if u.OutputTokens != 335 || u.ReasoningTokens != 245 {
		t.Fatalf("输出/思考解析错误: %+v", u)
	}
	if u.BillingSource != "go" || u.ListCostUSD == nil || *u.ListCostUSD != 0.01 {
		t.Fatalf("费用块解析错误: %+v", u)
	}
}

func TestGoogleSSEHasContent(t *testing.T) {
	cases := []struct {
		line string
		want bool
	}{
		// generateContent
		{`data: {"candidates":[{"content":{"parts":[{"text":"H"}]}}]}`, true},
		{`data: {"candidates":[{"content":{"parts":[{"text":"想","thought":true}]}}]}`, true},
		{`data: {"candidates":[{"content":{"parts":[{"functionCall":{"name":"f","args":{}}}]}}]}`, true},
		{`data: {"candidates":[{"content":{"parts":[{"text":""}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1}}`, false},
		// interactions
		{`data: {"event_type":"step.delta","delta":{"type":"text","text":"H"}}`, true},
		{`data: {"event_type":"step.delta","delta":{"type":"thought_summary","content":{"type":"text","text":"想"}}}`, true},
		{`data: {"event_type":"step.delta","delta":{"type":"image","mime_type":"image/png","data":"AAAA"}}`, true},
		{`data: {"event_type":"step.delta","delta":{"type":"arguments_delta","arguments":"{\"a\":1}"}}`, true},
		{`data: {"event_type":"step.delta","delta":{"type":"thought_signature","signature":"..."}}`, false},
		{`data: {"event_type":"step.delta","delta":{"type":"thought_summary","content":{"type":"text","text":""}}}`, false},
		{`data: {"event_type":"interaction.created","interaction":{"id":"x"}}`, false},
		{`data: {"event_type":"step.start","step":{"type":"model_output"}}`, false},
		{`data: [DONE]`, false},
	}
	for _, c := range cases {
		if got := SSEHasContent([]byte(c.line), ProtoGoogle); got != c.want {
			t.Errorf("SSEHasContent(%q) = %v, want %v", c.line, got, c.want)
		}
	}
}

func TestGoogleSSETerminalAndScanUsage(t *testing.T) {
	finish := []byte(`data: {"candidates":[{"content":{"parts":[]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2}}`)
	if !SSEIsTerminal(finish, ProtoGoogle) {
		t.Fatal("finishReason 应判为终止帧")
	}
	if SSEIsTerminal([]byte(`data: {"candidates":[{"content":{"parts":[{"text":"x"}]},"finishReason":null}]}`), ProtoGoogle) {
		t.Fatal("finishReason:null 不是终止帧")
	}
	if !SSEIsTerminal([]byte(`data: {"event_type":"interaction.completed","interaction":{"id":"x"}}`), ProtoGoogle) {
		t.Fatal("interaction.completed 应判为终止帧")
	}

	tail := []byte(`data: {"candidates":[{"content":{"parts":[{"text":"a"}]}}]}` + "\n\n" +
		`data: {"candidates":[{"content":{"parts":[]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":11,"cachedContentTokenCount":7,"candidatesTokenCount":3,"thoughtsTokenCount":2}}` + "\n\n")
	u := ScanUsage(tail, ProtoGoogle)
	if u.PromptTokens != 11 || u.CachedTokens != 7 || u.OutputTokens != 5 || u.ReasoningTokens != 2 {
		t.Fatalf("generateContent 流式 usage 扫描失败: %+v", u)
	}

	tail = []byte(`data: {"event_type":"step.delta","delta":{"type":"text","text":"a"}}` + "\n\n" +
		`data: {"event_type":"interaction.completed","interaction":{"id":"x","usage":{"total_input_tokens":20,"total_cached_tokens":5,"total_output_tokens":4,"total_thought_tokens":6}}}` + "\n\n")
	u = ScanUsage(tail, ProtoGoogle)
	if u.PromptTokens != 20 || u.CachedTokens != 5 || u.OutputTokens != 10 || u.ReasoningTokens != 6 {
		t.Fatalf("interactions 流式 usage 扫描失败: %+v", u)
	}
}
