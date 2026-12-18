package cachediag

import (
	"strings"
	"testing"
	"time"

	"github.com/Jayvinz/simple-llm-router/internal/session"
	"github.com/Jayvinz/simple-llm-router/internal/usage"
)

func msg(role, content string) map[string]any {
	return map[string]any{"role": role, "content": content}
}

func conv(n int) []any {
	out := []any{msg("system", "system prompt")}
	for i := 0; i < n; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		out = append(out, msg(role, "回合"+string(rune('a'+i))))
	}
	return out
}

func usageOf(prompt, cached int) usage.Usage {
	return usage.Usage{PromptTokens: prompt, CachedTokens: cached}
}

func TestFirstTurnVerdict(t *testing.T) {
	d := New()
	msgs := conv(1)
	r := d.Compare("ses_a", d.RawSig(msgs), msgs, "m")
	if !r.FirstTurn {
		t.Fatal("内存里没有基线时应判为首轮")
	}
	d.Record(r, usageOf(2000, 0), nil, 100)
	if !strings.Contains(r.Verdict, "首轮") {
		t.Fatalf("结论 = %q", r.Verdict)
	}
}

func TestAppendAndCacheGrowth(t *testing.T) {
	d := New()
	msgs := conv(3)
	sig := d.RawSig(msgs)
	r := d.Compare("ses_a", sig, msgs, "m")
	d.Record(r, usageOf(2000, 0), nil, 100)

	msgs2 := conv(4)
	r2 := d.Compare("ses_a", d.RawSig(msgs2), msgs2, "m")
	if !r2.SameConversation {
		t.Fatal("追加一轮应判为同一对话")
	}
	if r2.DivergeAt != nil {
		t.Fatalf("正常追加不该报分叉: %v", *r2.DivergeAt)
	}
	if !strings.HasPrefix(r2.DivergeReason, "正常追加 1 条") {
		t.Fatalf("原因 = %q", r2.DivergeReason)
	}
	d.Record(r2, usageOf(3000, 2000), nil, 100)
	if !strings.Contains(r2.Verdict, "cached 增长") {
		t.Fatalf("结论 = %q", r2.Verdict)
	}
}

func TestPrefixBreakReportsDivergePoint(t *testing.T) {
	d := New()
	msgs := conv(6)
	d.Record(d.Compare("ses_a", d.RawSig(msgs), msgs, "m"), usageOf(9000, 8000), nil, 100)

	// 第 3 条被改写（index 3 = 第三个回合）
	broken := conv(6)
	broken[3] = msg("assistant", "被改写的内容")
	r := d.Compare("ses_a", d.RawSig(broken), broken, "m")
	if r.DivergeAt == nil || *r.DivergeAt != 3 {
		t.Fatalf("分叉位置 = %v, want 3", r.DivergeAt)
	}
	if !strings.Contains(r.DivergeReason, "与上轮不同") {
		t.Fatalf("原因 = %q", r.DivergeReason)
	}
	d.Record(r, usageOf(9000, 2000), nil, 100)
	if !strings.Contains(r.Verdict, "下降") {
		t.Fatalf("结论 = %q（cached 8000 -> 2000 应报下降）", r.Verdict)
	}
}

func TestCacheFromSomeToNone(t *testing.T) {
	d := New()
	msgs := conv(5)
	d.Record(d.Compare("ses_a", d.RawSig(msgs), msgs, "m"), usageOf(9000, 8000), nil, 100)
	next := conv(6)
	r := d.Compare("ses_a", d.RawSig(next), next, "m")
	d.Record(r, usageOf(9000, 0), nil, 100)
	if !strings.Contains(r.Verdict, "破坏") {
		t.Fatalf("结论 = %q（命中从 8000 掉到 0 应报前缀被破坏）", r.Verdict)
	}
}

func TestTruncationIsNotAFault(t *testing.T) {
	d := New()
	msgs := conv(8)
	d.Record(d.Compare("ses_a", d.RawSig(msgs), msgs, "m"), usageOf(9000, 8000), nil, 100)

	shorter := conv(3)
	r := d.Compare("ses_a", d.RawSig(shorter), shorter, "m")
	if !r.Truncated {
		t.Fatal("历史变短应标记 truncated")
	}
	d.Record(r, usageOf(3000, 2500), nil, 100)
	if !strings.Contains(r.Verdict, "会话回退") {
		t.Fatalf("结论 = %q（回退不是故障，不该报破坏）", r.Verdict)
	}
}

func TestCompressionDetected(t *testing.T) {
	d := New()
	msgs := conv(4)
	d.Record(d.Compare("ses_a", d.RawSig(msgs), msgs, "m"), usageOf(9000, 8000), nil, 100)

	compressed := []any{
		msg("system", "system prompt"),
		msg("system", `<system-reminder data-role="compact-summary">前情提要</system-reminder>`),
		msg("user", "接着来"),
	}
	r := d.Compare("ses_a", d.RawSig(compressed), compressed, "m")
	if !r.Compressed {
		t.Fatalf("分叉点是压缩摘要，应标记 compressed: %+v", r)
	}
	d.Record(r, usageOf(20000, 12000), nil, 100)
	if !strings.Contains(r.Verdict, "原地压缩") {
		t.Fatalf("结论 = %q", r.Verdict)
	}
}

func TestShortPromptIsExpectedMiss(t *testing.T) {
	d := New()
	msgs := conv(1)
	d.Record(d.Compare("ses_a", d.RawSig(msgs), msgs, "m"), usageOf(300, 0), nil, 100)
	next := conv(2)
	r := d.Compare("ses_a", d.RawSig(next), next, "m")
	d.Record(r, usageOf(400, 0), nil, 100)
	if !strings.Contains(r.Verdict, "prompt 过短") {
		t.Fatalf("结论 = %q", r.Verdict)
	}
}

func TestIdleExpiryViaDBLookback(t *testing.T) {
	d := New()
	d.AttachPrevLookup(func(sid string) *PrevRecord {
		return &PrevRecord{TS: float64(time.Now().Unix()) - 45*60,
			Prompt: 20000, Cached: 18000, Agent: "main"}
	})
	msgs := conv(10)
	r := d.Compare("ses_a", d.RawSig(msgs), msgs, "m")
	if r.FirstTurn {
		t.Fatal("库里有过记录，不该判成首轮")
	}
	if r.IdleMin == nil || *r.IdleMin < 44 {
		t.Fatalf("空闲分钟数 = %v", r.IdleMin)
	}
	d.Record(r, usageOf(20000, 0), nil, 100)
	if !strings.Contains(r.Verdict, "上游缓存过期") {
		t.Fatalf("结论 = %q（空闲 45 分钟且前缀未变，应归因为上游 TTL）", r.Verdict)
	}
	if !r.Idle {
		t.Fatal("应标记 idle，否则统计里会和真故障混在一起")
	}
}

// TestDBLookbackNormalHitNotIdle：重启后回查库内上一轮时会算出 IdleMin，
// 但那只是间隔；命中没掉不能被判成空闲过期（否则面板/analyze 会把正常
// 命中误标成"上游缓存已过期"）。
func TestDBLookbackNormalHitNotIdle(t *testing.T) {
	d := New()
	d.AttachPrevLookup(func(sid string) *PrevRecord {
		return &PrevRecord{TS: float64(time.Now().Unix()) - 45*60,
			Prompt: 20000, Cached: 18000}
	})
	msgs := conv(10)
	r := d.Compare("ses_a", d.RawSig(msgs), msgs, "m")
	if r.IdleMin == nil || *r.IdleMin < 44 {
		t.Fatalf("应算出与上一轮的间隔供判定: %v", r.IdleMin)
	}
	d.Record(r, usageOf(20000, 18000), nil, 100)
	if r.Idle {
		t.Fatal("命中未下降时不该判成空闲过期")
	}
	if !strings.Contains(r.Verdict, "仍被复用") {
		t.Fatalf("结论 = %q", r.Verdict)
	}
}

func TestShortIdleIsNotBlamedOnTTL(t *testing.T) {
	d := New()
	d.AttachPrevLookup(func(sid string) *PrevRecord {
		// 只空了 3 分钟，远低于 30 分钟的下界
		return &PrevRecord{TS: float64(time.Now().Unix()) - 3*60,
			Prompt: 20000, Cached: 18000}
	})
	msgs := conv(10)
	r := d.Compare("ses_a", d.RawSig(msgs), msgs, "m")
	d.Record(r, usageOf(20000, 0), nil, 100)
	if strings.Contains(r.Verdict, "过期") {
		t.Fatalf("3 分钟的空隙不该拿 TTL 当解释: %q", r.Verdict)
	}
	// 掉到 0 且空隙很短 => 这是真的前缀被改写，应该报警而不是归因于 TTL。
	if !strings.Contains(r.Verdict, "破坏") {
		t.Fatalf("短空隙 + 命中归零应报前缀被破坏: %q", r.Verdict)
	}
}

func TestReportAggregates(t *testing.T) {
	d := New()
	for i := 0; i < 3; i++ {
		msgs := conv(3)
		r := d.Compare("ses_"+string(rune('a'+i)), d.RawSig(msgs), msgs, "m")
		d.Record(r, usageOf(1000, 0), nil, 10)
	}
	rep := d.Report()
	if rep["total"].(int) != 3 {
		t.Fatalf("total = %v", rep["total"])
	}
	if rep["sessions"].(int) != 3 {
		t.Fatalf("sessions = %v", rep["sessions"])
	}
	if len(d.Recent(2)) != 2 {
		t.Fatalf("Recent 应只返回 2 条")
	}
}

func TestModelSwitchFlag(t *testing.T) {
	d := New()
	msgs := conv(4)
	d.Compare("ses_a", d.RawSig(msgs), msgs, "model-1")
	next := conv(5)
	r := d.Compare("ses_a", d.RawSig(next), next, "model-2")
	if !r.ModelSwitched {
		t.Fatal("同一会话切换模型应被记下来（排查命中率异常时要能看出这点）")
	}
}

// TestRawSigIgnoresNormalization 是一个"元测试"：如果哪天有人把诊断用的指纹
// 换成会话指纹（会归一化时间戳），这里会红 —— 那样"因为时间变了所以 miss"
// 这个最常见的缓存破坏原因就再也查不出来了。
func TestRawSigIgnoresNormalization(t *testing.T) {
	a := []any{msg("system", "当前时间: 2026-12-15 19:40:11")}
	b := []any{msg("system", "当前时间: 2027-01-01 08:00:00")}
	d := New()
	if d.RawSig(a)[0] == d.RawSig(b)[0] {
		t.Fatal("诊断指纹必须区分原始字节")
	}
	r := session.NewRegistry(session.ModePrefix, 16, true, nil)
	if r.BuildSig(a)[0] != r.BuildSig(b)[0] {
		t.Fatal("会话指纹应当归一化掉时间戳（否则每轮都换会话）")
	}
}
