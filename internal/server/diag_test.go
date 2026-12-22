package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Jayvinz/simple-llm-router/internal/cachediag"
	"github.com/Jayvinz/simple-llm-router/internal/logx"
	"github.com/Jayvinz/simple-llm-router/internal/usage"
)

// [CACHE] 结论行在请求结束时才写，而面板复制出的时间是请求开始时刻；
// 预览里的长请求会跨整分边界，按分钟 grep 会漏掉结论行。结论行（含告警行）
// 必须带 rid=，才能按 rid 精确 grep 到这一轮。
func TestCacheLogLineCarriesRID(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	rl, err := logx.OpenLog(path, 1<<20, 1)
	if err != nil {
		t.Fatalf("OpenLog: %v", err)
	}
	t.Cleanup(rl.Close)

	diag := cachediag.New()
	s := &Server{log: logx.New(rl, false), diag: diag}
	ttft := 3547.0
	sid := "ses_b39b2835231ca4a2c46309a12db86169"

	// 首轮：3 条消息，命中 1500（info 级，只写一行 [CACHE]）。
	r1 := diag.Compare(sid, []string{"m1", "m2", "m3"}, nil, "m")
	s.logDiag(r1, usage.Usage{PromptTokens: 2000, CachedTokens: 1500, OutputTokens: 20},
		&ttft, 500, 200, nil, "c04596b7a9")

	// 第二轮：正常追加但 cached 掉到 0，触发报警（alert 级，写 [CACHE] !!!! 多行）。
	r2 := diag.Compare(sid, []string{"m1", "m2", "m3", "m4", "m5"}, nil, "m")
	s.logDiag(r2, usage.Usage{PromptTokens: 2000, CachedTokens: 0, OutputTokens: 20},
		&ttft, 500, 200, nil, "next123456")

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	out := string(raw)
	if !strings.Contains(out, "[CACHE] init  rid=c04596b7a9 sid=ses_b39b2835231c") {
		t.Fatalf("结论行缺 rid:\n%s", out)
	}
	if !strings.Contains(out, "[CACHE] MISS! rid=next123456 sid=ses_b39b2835231c") {
		t.Fatalf("告警行缺 rid:\n%s", out)
	}
	if !strings.Contains(out, "[CACHE] !!!! rid=next123456") {
		t.Fatalf("告警明细行缺 rid:\n%s", out)
	}
}
