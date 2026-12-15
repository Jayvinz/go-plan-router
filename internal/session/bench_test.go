package session

import (
	"strings"
	"testing"
)

// benchMessages 造一段接近真实长会话的历史：100 条消息、约 458KB。
func benchMessages(n, charsPer int) []any {
	out := make([]any, 0, n)
	for i := 0; i < n; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		out = append(out, map[string]any{
			"role":    role,
			"content": strings.Repeat("x", charsPer),
		})
	}
	return out
}

var benchSig []string

// BenchmarkBuildSigCold 是"完全没缓存"时的指纹构建成本。
//
// 历史: 100 条 / 458KB 全量重算曾要 19ms，而这段 CPU 在并发下会直接吃掉
// 吞吐 —— 所以有了下面的缓存版本。
func BenchmarkBuildSigCold(b *testing.B) {
	b.SetBytes(458 * 1000)
	for i := 0; i < b.N; i++ {
		r := NewRegistry(ModePrefix, 64, true, nil)
		benchSig = r.BuildSig(benchMessages(100, 4580))
	}
}

// BenchmarkBuildSigWarm 是常驻进程里的常态：历史前缀没变，逐条走缓存。
func BenchmarkBuildSigWarm(b *testing.B) {
	r := NewRegistry(ModePrefix, 64, true, nil)
	msgs := benchMessages(100, 4580)
	_ = r.BuildSig(msgs)
	b.SetBytes(458 * 1000)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		benchSig = r.BuildSig(msgs)
	}
}

// BenchmarkResolveAppend 是每轮请求都要做的定键：在同一条会话末尾追加两条。
func BenchmarkResolveAppend(b *testing.B) {
	r := NewRegistry(ModePrefix, 1024, true, nil)
	base := benchMessages(98, 200)
	sig := r.BuildSig(base)
	r.Resolve(sig, "m", "")
	next := r.BuildSig(append(base, benchMessages(2, 200)...))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r.Resolve(next, "m", "")
	}
}
