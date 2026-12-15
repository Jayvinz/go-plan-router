// Package session 负责“这段对话属于哪个会话”，也就是上游缓存命名空间的键。
//
// 上游的 prompt cache 按 session 命名（chat / responses）或按 cache_control
// 断点（messages）。sid 怎么算直接决定会不会白花钱，所以这里的每一处取舍
// 都带着实测数字。
package session

import (
	"bytes"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"sync"
)

// volatilePatterns 是“每轮都会变、但语义没变”的文本。
//
// 归一化它们是为了让会话指纹跨轮稳定：客户端把“当前时间: 19:40:11”写进
// system prompt 时，若不归一化，每一轮的整条前缀都算新内容，上游缓存永远
// miss。注意缓存诊断走的是**不归一化**的指纹（见 CacheDiag），因为上游是按
// 原始字节做前缀匹配的。
var volatilePatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?s)<current_time>.*?</current_time>`),
	regexp.MustCompile(`\d{4}-\d{2}-\d{2}(?:[T ]\d{2}:\d{2}(?::\d{2})?(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?)?`),
	regexp.MustCompile(`\b(?:Mon|Tue|Wed|Thu|Fri|Sat|Sun)[a-z]*,?\s+(?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)[a-z]*\s+\d{1,2},\s+\d{4}\b`),
	regexp.MustCompile(`\b\d{1,2}:\d{2}(?::\d{2})?\s*(?:GMT|UTC)?[+-]?\d{0,4}\b`),
}

var (
	stripWarned bool
	stripMu     sync.Mutex
	onStrip     func()
)

// OnFirstStrip 注册“第一次发生归一化”的回调（打一次提示用）。
func OnFirstStrip(fn func()) {
	stripMu.Lock()
	onStrip = fn
	stripMu.Unlock()
}

// Normalize 把时间类易变文本替换成 \x00。
func Normalize(text string, strip bool) string {
	if !strip || text == "" {
		return text
	}
	out := text
	for _, pat := range volatilePatterns {
		if pat.MatchString(out) {
			out = pat.ReplaceAllString(out, "\x00")
		}
	}
	if out != text {
		stripMu.Lock()
		first := !stripWarned
		stripWarned = true
		fn := onStrip
		stripMu.Unlock()
		if first && fn != nil {
			fn()
		}
	}
	return out
}

// jsonCompact 与 Python 的 json.dumps(sort_keys=True, ensure_ascii=False) 对齐。
//
// 关键差异只有一处：Go 默认会把 < > & 转义成 \u003c 之类，Python 不会 ——
// 那会让同一条消息在两边算出不同指纹。关掉 HTML 转义后行为一致（Go 自己
// 对 map 键排序，正好等于 sort_keys）。
func jsonCompact(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return ""
	}
	return strings.TrimRight(buf.String(), "\n")
}

// 入站血缘头（只读）。
//
// WorkBuddy 起子代理时会带上 X-Parent-Conversation-ID，但主键
// X-Conversation-ID 永远指向子自己 —— 也就是说它给了“链路”，没给“用谁的
// 缓存”。记下来是为了回答两件事：① 子代理请求占多大比例；② 带父 id 的那些，
// 其消息前缀是否真与父同源。
// agent 给 12 个字符：实测有 "compacting"/"compaction" 这种比 8 个字符长的
// 取值，截到 8 会变成 "compacti"，分不清是哪个。
type lineageField struct {
	name string
	tag  string
	cap  int
}

var lineageFields = []lineageField{
	{"X-Conversation-Id", "conv", 8},
	{"X-Parent-Conversation-Id", "par", 8},
	{"X-Agent-Type", "agent", 12},
}

// 压缩是缓存 miss 的头号嫌疑：客户端一旦压缩，前缀被重写，整段重读。
var compactHeaders = []string{"X-Compaction", "X-Context-Compacted"}

// LineageHint 把入站会话血缘头压成一行短摘要；一个都没有就返回空串。
//
// 客户端不保证发这些头（原生 opencode 只发 x-opencode-session），所以这里
// 必须对缺失、空值全部容错，绝不能因为日志把请求搞挂。
func LineageHint(h http.Header) string {
	if h == nil {
		return ""
	}
	var out []string
	for _, f := range lineageFields {
		if v := strings.TrimSpace(h.Get(f.name)); v != "" {
			if len(v) > f.cap {
				v = v[:f.cap]
			}
			out = append(out, f.tag+"="+v)
		}
	}
	for _, name := range compactHeaders {
		if strings.TrimSpace(h.Get(name)) != "" {
			out = append(out, "cmp=1")
			break
		}
	}
	return strings.Join(out, " ")
}

// agentChars 是 X-Agent-Type 允许的字符。
//
// 刻意不用 unicode.IsLetter/IsDigit：它对中文、全角字母和带重音的字母都判真，
// 那类值会原样进面板列和 CSV。
var agentChars = func() [256]bool {
	var t [256]bool
	for _, c := range "abcdefghijklmnopqrstuvwxyz0123456789._-" {
		t[byte(c)] = true
	}
	return t
}()

// AgentType 是客户端声明的 agent 类型，用于在面板上区分请求来源。
//
// 实测取值：main / subagent / team / compacting。三者的缓存行为完全不同 ——
// main 是正常追加，subagent 每次 2 条消息 25k token，team 首轮会把整份共享
// transcript（340k+）灌进来，compacting 则要读全文再摘要（388k）。所以这一列
// 是“这笔钱花在哪种形态上”的唯一线索。
//
// 归一化：小写、只留 ASCII 的 [a-z0-9._-]、截 24 字符。不做白名单 ——
// 客户端以后加新类型时，面板原样显示比归成 "other" 有用。
func AgentType(h http.Header) string {
	if h == nil {
		return ""
	}
	v := strings.TrimSpace(strings.ToLower(h.Get("X-Agent-Type")))
	if v == "" {
		return ""
	}
	if len(v) > 24 {
		v = v[:24]
	}
	out := make([]byte, 0, len(v))
	for i := 0; i < len(v); i++ {
		if agentChars[v[i]] {
			out = append(out, v[i])
		}
	}
	return string(out)
}

// Affinity 是客户端声明的会话归属 id，用作**缓存命名空间**。
//
// WorkBuddy 每个模型请求都带 X-Conversation-ID（实测 100%），同一个会话内
// 恒定。所以它是我们能拿到的最稳定的“这段历史属于谁”的信号，比拿消息指纹
// 现算可靠得多：指纹一变（改图 / system-reminder 改写 / 工具结果重排）就换
// 命名空间，上游那整段缓存立刻读不到；而 conv 不会变。
//
// 原生 opencode 客户端不发这个头，返回空串，调用方回退到指纹模式。
func Affinity(h http.Header) string {
	if h == nil {
		return ""
	}
	v := strings.TrimSpace(h.Get("X-Conversation-Id"))
	// UUID 是 36 字符；留 128 只是防御异常客户端把整个 header 塞进来。
	if len(v) > 128 {
		v = v[:128]
	}
	return v
}
