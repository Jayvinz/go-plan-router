package session

import (
	"strings"
	"testing"
)

func TestGoogleViewProjectsToolLoopAndMedia(t *testing.T) {
	body := map[string]any{
		"systemInstruction": map[string]any{"parts": []any{
			map[string]any{"text": "sys prompt"},
		}},
		"contents": []any{
			map[string]any{"role": "user", "parts": []any{
				map[string]any{"text": "查一下天气"},
				map[string]any{"inlineData": map[string]any{
					"mimeType": "image/png", "data": "AAAA"}},
			}},
			map[string]any{"role": "model", "parts": []any{
				map[string]any{"text": "每轮都变的思考", "thought": true},
				map[string]any{"thoughtSignature": "sig-1"},
				map[string]any{"functionCall": map[string]any{
					"name": "weather", "args": map[string]any{"city": "SH"}}},
			}},
			map[string]any{"role": "user", "parts": []any{
				map[string]any{"functionResponse": map[string]any{
					"name": "weather", "response": map[string]any{"temp": 20}}},
				map[string]any{"text": "谢谢"},
			}},
		},
	}
	view := GoogleView(body)
	if len(view) != 5 {
		t.Fatalf("应投影出 5 条 (system/user/assistant/tool/user), 得到 %d: %+v", len(view), view)
	}
	if view[0].(map[string]any)["role"] != "system" {
		t.Fatalf("systemInstruction 应变成 system 消息: %+v", view[0])
	}
	asst := view[2].(map[string]any)
	if asst["role"] != "assistant" || asst["tool_calls"] == nil {
		t.Fatalf("functionCall 应映射成 assistant.tool_calls: %+v", asst)
	}
	tool := view[3].(map[string]any)
	if tool["role"] != "tool" || tool["tool_call_id"] != "weather" {
		t.Fatalf("functionResponse 应映射成 tool 消息: %+v", tool)
	}
	for _, m := range view {
		if strings.Contains(toString(m), "每轮都变的思考") || strings.Contains(toString(m), "sig-1") {
			t.Fatal("thought / thoughtSignature 不该进投影")
		}
	}
	// 投影必须确定性，且两张不同图片指纹不同。
	r := NewRegistry(ModePrefix, 16, true, nil)
	if r.BuildSig(GoogleView(body))[0] != r.BuildSig(GoogleView(body))[0] {
		t.Fatal("投影不确定")
	}
	imgBody := func(data string) map[string]any {
		return map[string]any{"contents": []any{map[string]any{
			"role": "user", "parts": []any{map[string]any{
				"inlineData": map[string]any{"mimeType": "image/png", "data": data}}},
		}}}
	}
	if r.BuildSig(GoogleView(imgBody("AAAA")))[0] == r.BuildSig(GoogleView(imgBody("BBBB")))[0] {
		t.Fatal("两张不同图片必须得到不同指纹")
	}
	mods := ScanModalities(GoogleView(imgBody("AAAA")))
	if mods.Count != 1 || !strings.Contains(mods.Labels, "image") {
		t.Fatalf("模态统计没认出 inlineData 图片: %+v", mods)
	}
}

func TestInteractionsViewProjectsInputAndImage(t *testing.T) {
	body := map[string]any{
		"model":              "gemini-4-argon",
		"system_instruction": "sys",
		"input": []any{
			map[string]any{"type": "text", "text": "看图"},
			map[string]any{"type": "image", "mime_type": "image/png", "data": "AAAA"},
		},
	}
	view := InteractionsView(body)
	if len(view) != 2 {
		t.Fatalf("应投影出 system + user, 得到 %d: %+v", len(view), view)
	}
	if view[0].(map[string]any)["role"] != "system" {
		t.Fatalf("system_instruction 应变成 system: %+v", view[0])
	}
	mods := ScanModalities(view)
	if mods.Count != 1 || !strings.Contains(mods.Labels, "image") {
		t.Fatalf("interactions 图片模态统计错误: %+v", mods)
	}
	// 字符串 input 也要能投影。
	view = InteractionsView(map[string]any{"model": "m", "input": "hello"})
	if len(view) != 1 || view[0].(map[string]any)["content"] != "hello" {
		t.Fatalf("字符串 input 投影错误: %+v", view)
	}
}
