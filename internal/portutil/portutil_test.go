package portutil

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func hostPort(t *testing.T, rawURL string) (string, int) {
	t.Helper()
	u := strings.TrimPrefix(rawURL, "http://")
	host, portStr, err := net.SplitHostPort(u)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	return host, port
}

func TestFreeDetectsOccupiedPort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	host, port := hostPort(t, "http://"+ln.Addr().String())
	if reason := Free(host, port); reason == "" {
		t.Fatalf("端口 %d 已被监听, Free 却报告可用", port)
	}
	_ = ln.Close()
	// 关掉之后应该又能绑（POSIX 上靠 SO_REUSEADDR 忽略 TIME_WAIT 残留，
	// 否则刚被杀掉的实例会让重启失败）
	if reason := Free(host, port); reason != "" {
		t.Fatalf("端口已空闲, 却报告: %s", reason)
	}
}

func TestListenIsExclusive(t *testing.T) {
	ln, err := Listen("127.0.0.1", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	_, port := hostPort(t, "http://"+ln.Addr().String())
	// 同一个端口不允许再绑一个监听者 —— Windows 上 SO_REUSEADDR 的语义会让
	// 两个进程都成功绑定、连接随机分配，正是"面板时好时坏"的成因。
	if _, err := Listen("127.0.0.1", port); err == nil {
		t.Fatal("同一个端口不该能被绑两次")
	}
}

func TestProbeSelfRecognizesOwnHealth(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok": true, "pool": map[string]any{}, "db": "/tmp/x.db",
			"instance": map[string]any{"name": "inst1", "dir": "/tmp/inst1"},
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	host, port := hostPort(t, srv.URL)

	got := ProbeSelf(host, port)
	if got == nil {
		t.Fatal("本程序的 /health 应被认出来")
	}
	inst, _ := got["instance"].(map[string]any)
	if inst["name"] != "inst1" {
		t.Fatalf("实例信息没读到: %+v", got)
	}
}

// TestProbeSelfRecognizesAppFieldWithoutPool：配了口令的实例匿名 /health
// 只回 ok+app（不带 pool），端口冲突时也要能认出是自己人。
func TestProbeSelfRecognizesAppFieldWithoutPool(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"app":"go-plan-router"}`))
	}))
	defer srv.Close()
	host, port := hostPort(t, srv.URL)
	if ProbeSelf(host, port) == nil {
		t.Fatal("带 app 标识的匿名 /health 应被认成本程序实例")
	}
	for _, body := range []string{`{"ok":true}`, `{"ok":true,"app":"other"}`} {
		srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(body))
		}))
		h2, p2 := hostPort(t, srv2.URL)
		got := ProbeSelf(h2, p2)
		srv2.Close()
		if got != nil {
			t.Fatalf("body=%s 不该被认成本程序实例: %+v", body, got)
		}
	}
}

// TestProbeSelfRecognizesLegacyAppName：更名前的 app 标识也要认，
// 否则升级窗口期旧版实例占着端口时会被当成陌生程序。
func TestProbeSelfRecognizesLegacyAppName(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"app":"simple-llm-router"}`))
	}))
	defer srv.Close()
	host, port := hostPort(t, srv.URL)
	if ProbeSelf(host, port) == nil {
		t.Fatal("旧版 app 标识在升级窗口期也应被认成本程序实例")
	}
}

func TestProbeSelfRejectsForeignService(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"hello":"world"}`))
	}))
	defer srv.Close()
	host, port := hostPort(t, srv.URL)
	if ProbeSelf(host, port) != nil {
		t.Fatal("不相干的服务不该被认成本程序")
	}
	// 连不上也要安全返回 nil
	if ProbeSelf("127.0.0.1", 1) != nil {
		t.Fatal("连不上应返回 nil")
	}
}

func TestOwnerReportIdentifiesSelf(t *testing.T) {
	ln, err := Listen("127.0.0.1", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	_, port := hostPort(t, "http://"+ln.Addr().String())

	report := OwnerReport("127.0.0.1", port)
	text := strings.Join(report, "\n")
	if !strings.Contains(text, strconv.Itoa(port)) {
		t.Fatalf("报告里应包含端口号:\n%s", text)
	}
	// 至少能定位到一个 PID（本测试进程自己），或者明确说明无法定位
	if !strings.Contains(text, "PID") && !strings.Contains(text, "无法定位") {
		t.Fatalf("报告没给出可操作的信息:\n%s", text)
	}
	if !strings.Contains(text, "处理") {
		t.Fatalf("报告应给出处置建议:\n%s", text)
	}
}

func TestFormatWinTime(t *testing.T) {
	cases := map[string]string{
		"20261210212511.000000+480": "2026-12-10 21:25:11",
		"/Date(1765322711000)/":     "",
		"":                          "",
		"看不懂的":                      "看不懂的",
	}
	for in, want := range cases {
		got := FormatWinTime(in)
		if want == "" && in != "" {
			// 时间戳格式的换算依赖本地时区，只要求它变成可读形状
			if !strings.Contains(got, "-") || !strings.Contains(got, ":") {
				t.Errorf("FormatWinTime(%q) = %q，应是一个可读时间", in, got)
			}
			continue
		}
		if got != want {
			t.Errorf("FormatWinTime(%q) = %q, want %q", in, got, want)
		}
	}
}
