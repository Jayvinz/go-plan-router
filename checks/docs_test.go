// Package checks 是"仓库卫生"测试：文档里的链接、锚点，以及不该再出现的
// 遗留文件。它们不属于运行时行为，但坏掉之后同样是真故障 —— 一个指向不存在
// 章节的链接会把读者送到页首，而维护者通常不会自己点。
package checks

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var linkRe = regexp.MustCompile(`\[[^\]]*\]\(([^)]+)\)`)

// slug 近似 GitHub 的标题锚点规则：转小写、去掉标点、空格换成连字符。
//
// 不追求 100% 等价（GitHub 的规则没有正式文档），只要求对**本项目实际用到的
// 标题**一致；对不上的时候测试会红，提醒改写标题或链接，而不是静默失效。
func slug(heading string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(heading) {
		switch r {
		case ' ', '\t':
			b.WriteRune('-')
		case '-', '_':
			b.WriteRune(r)
		case '.', '、', '，', '。', '：', '！', '？', '（', '）', '(', ')', '[', ']',
			'{', '}', '"', '\'', '`', '~', '!', '@', '#', '$', '%', '^', '&', '*',
			'+', '=', '|', '\\', '<', '>', '/', ';', ':', '?', ',', '·', '—':
			// 丢掉
		default:
			if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r > 0x7f {
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}

func headingsOf(path string) map[string]bool {
	out := map[string]bool{}
	raw, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimLeft(line, "#")
		out[slug(strings.TrimSpace(line))] = true
	}
	return out
}

func TestDocLinksResolve(t *testing.T) {
	root := ".."
	files := []string{"README.md", "README.zh-CN.md"}
	entries, err := os.ReadDir(filepath.Join(root, "docs"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".md") {
			files = append(files, filepath.Join("docs", e.Name()))
		}
	}

	for _, f := range files {
		raw, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			t.Fatalf("读不到 %s: %v", f, err)
		}
		base := filepath.Dir(filepath.Join(root, f))
		for _, m := range linkRe.FindAllStringSubmatch(string(raw), -1) {
			target := m[1]
			// 外链、mailto、本页锚点都不在这里校验
			if strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://") ||
				strings.HasPrefix(target, "mailto:") {
				continue
			}
			if strings.HasPrefix(target, "#") {
				continue
			}
			path := target
			anchor := ""
			if i := strings.Index(target, "#"); i >= 0 {
				path, anchor = target[:i], target[i+1:]
			}
			full := filepath.Join(base, path)
			if _, err := os.Stat(full); err != nil {
				t.Errorf("%s 里的链接指向不存在的文件: %s", f, target)
				continue
			}
			if anchor != "" && strings.HasSuffix(full, ".md") {
				if !headingsOf(full)[anchor] {
					t.Errorf("%s 里的锚点不存在: %s（该文件没有对应标题，或标题被改写过）", f, target)
				}
			}
		}
	}
}

// TestLocalAnchorsResolve 校验"同一文件内部的 #锚点"。
func TestLocalAnchorsResolve(t *testing.T) {
	root := ".."
	for _, f := range []string{"README.md", "README.zh-CN.md", "docs/reference.md",
		"docs/reference.zh-CN.md", "docs/protocols.md", "docs/protocols.zh-CN.md"} {
		raw, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			continue
		}
		text := string(raw)
		have := headingsOf(filepath.Join(root, f))
		for _, m := range linkRe.FindAllStringSubmatch(text, -1) {
			target := m[1]
			if !strings.HasPrefix(target, "#") || target == "#" {
				continue
			}
			if !have[strings.TrimPrefix(target, "#")] {
				t.Errorf("%s 里的本页锚点不存在: %s", f, target)
			}
		}
	}
}

// TestNoLeftoverPython 确保重写之后没有把 Python 文件留在仓库里。
//
// 留着它们比"看起来都删了"更糟: 有人会照着旧文件改，然后发现改了没效果。
//
// 跳过所有点目录（.git / .workbuddy / .selftest 等）: 它们要么是工具自己的
// 状态，要么是本地联调现场，都不属于"仓库内容"，也不该因为这个检查而被迫
// 把压测脚本搬到别处。
func TestNoLeftoverPython(t *testing.T) {
	root := ".."
	skip := map[string]bool{"node_modules": true}
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.IsDir() {
			name := info.Name()
			if path != root && (skip[name] || strings.HasPrefix(name, ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		name := info.Name()
		if strings.HasSuffix(name, ".py") || strings.HasSuffix(name, ".pyc") {
			t.Errorf("仓库里还有 Python 文件: %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestEnvExampleCoversDocumentedSwitches 抽查几个"必须写进示例"的开关。
//
// 不追求覆盖全部变量（有些只在代码里有意义），只保证容易被忘掉、而且忘了
// 会直接影响多实例使用的那几个在 .env.example 里有位置。
func TestEnvExampleCoversDocumentedSwitches(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", ".env.example"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, want := range []string{"PORT=", "PROXY_NAME=", "PROXY_ACCESS_KEYS=",
		"UPSTREAM_API_KEY=", "UPSTREAM_PROXY=", "UPSTREAM_TIMEOUT_IDLE=",
		"UPSTREAM_BREAKER_THRESHOLD=", "UPSTREAM_HTTP2=", "UPSTREAM_HTTP2_PING_SECONDS=",
		"UPSTREAM_HTTP2_PING_TIMEOUT_SECONDS=", "UPSTREAM_HTTP2_WRITE_TIMEOUT_SECONDS=",
		"UPSTREAM_HTTP2_LARGE_MB=", "UPSTREAM_HTTP3="} {
		if !strings.Contains(text, want) {
			t.Errorf(".env.example 里缺少 %s", want)
		}
	}
}
