package store

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/Jayvinz/opencode-go-proxy/internal/usage"
)

func benchStore(b *testing.B) *Store {
	b.Helper()
	s, err := Open(filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(s.Close)
	return s
}

// BenchmarkInsert 覆盖请求热路径上的两次写：插入 + 收尾。
//
// 这个数字决定"每秒能服务多少请求不被数据库拖住"。历史上这里是瓶颈：
// 每请求两次 commit（两次 fsync）把上限压到 5.3k op/s。
func BenchmarkInsert(b *testing.B) {
	s := benchStore(b)
	u := usage.Usage{PromptTokens: 2000, CachedTokens: 1800, OutputTokens: 200,
		CostUSD: f64(0), ListCostUSD: f64(0.1), AllowanceUSD: f64(0.05)}
	ttft := 800.0
	gen := 3000.0
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		id := s.Begin(BeginArgs{RID: fmt.Sprintf("r%d", i), Model: "m",
			Protocol: "chat", SID: "ses_bench", KeyID: "key_1"})
		s.Finish(id, FinishArgs{Status: 200, TTFTms: &ttft, DurationMs: 3800,
			GenMs: &gen, Usage: u, KeyID: "key_1"})
	}
}

// BenchmarkSummary 是面板每秒三次轮询的那条查询。
//
// 它必须留在毫秒级：面板会在浏览器标签页可见时持续轮询，而这个查询扫的是
// 整个时间窗口。
func BenchmarkSummary(b *testing.B) {
	s := benchStore(b)
	u := usage.Usage{PromptTokens: 2000, CachedTokens: 1800, OutputTokens: 200,
		ListCostUSD: f64(0.1), AllowanceUSD: f64(0.05)}
	for i := 0; i < 2000; i++ {
		id := s.Begin(BeginArgs{RID: fmt.Sprintf("r%d", i), Model: "m",
			Protocol: "chat", SID: fmt.Sprintf("ses_%d", i%50)})
		s.Finish(id, FinishArgs{Status: 200, DurationMs: 3000, GenMs: f64(2000), Usage: u})
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = s.Summary(24, "")
	}
}

// BenchmarkRequestsPage 是明细分页（面板默认每页 50 条）。
func BenchmarkRequestsPage(b *testing.B) {
	s := benchStore(b)
	for i := 0; i < 2000; i++ {
		id := s.Begin(BeginArgs{RID: fmt.Sprintf("r%d", i), Model: "m",
			Protocol: "chat", SID: fmt.Sprintf("ses_%d", i%50)})
		s.Finish(id, FinishArgs{Status: 200, DurationMs: 300, Usage: usage.Usage{}})
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = s.Requests(50, "", "", "", 24, 0)
	}
}
