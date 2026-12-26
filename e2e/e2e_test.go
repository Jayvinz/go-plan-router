// Package e2e 是端到端测试：真的把二进制跑起来，验证多实例并存。
//
// 为什么这一层不能省：单元测试里的 server 是 httptest 起的，没有经过
// "解析 --dir / 读 .env / 探测端口 / 写 .instance.json / 真正 listen"
// 这条启动路径。而"同一台机器上多个目录各跑一个实例、互不干扰"恰恰是
// 只在这条路径上才会暴露问题的需求。
package e2e

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

var binary string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "go-plan-router-e2e")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	name := "go-plan-router"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	binary = filepath.Join(dir, name)
	build := exec.Command("go", "build", "-o", binary, "../cmd/go-plan-router")
	build.Stdout = os.Stderr
	build.Stderr = os.Stderr
	if err := build.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "构建失败: %v\n", err)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func waitHealth(t *testing.T, port int, timeout time.Duration) map[string]any {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/health", port))
		if err == nil {
			var body map[string]any
			decodeErr := json.NewDecoder(resp.Body).Decode(&body)
			_ = resp.Body.Close()
			if decodeErr == nil && body["ok"] == true {
				return body
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("等 %d 端口就绪超时", port)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

type proc struct {
	cmd  *exec.Cmd
	logs *strings.Builder
}

func startInstance(t *testing.T, dir string, port int, extra ...string) *proc {
	t.Helper()
	args := append([]string{"--dir", dir, "--port", fmt.Sprint(port),
		"--name", filepath.Base(dir)}, extra...)
	cmd := exec.Command(binary, args...)
	cmd.Dir = dir
	var logs strings.Builder
	cmd.Stdout = &logs
	cmd.Stderr = &logs
	// .env 由程序自己从 --dir 读，这里只给它上游地址
	cmd.Env = append(os.Environ(),
		"UPSTREAM_BASE_URL="+mockURL,
		"UPSTREAM_PROVIDER=generic",
		"UPSTREAM_API_KEY=oc_sk_e2e_123456",
		"PROXY_NO_DOTENV=1",
	)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	})
	return &proc{cmd: cmd, logs: &logs}
}

var mockURL string

func startMock(t *testing.T) {
	t.Helper()
	port := freePort(t)
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","choices":[{"message":{"role":"assistant","content":"ok"}}],
			"usage":{"prompt_tokens":100,"completion_tokens":5,
			"prompt_tokens_details":{"cached_tokens":80}}}`))
	})
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"m1","name":"m1"}]}`))
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	mockURL = fmt.Sprintf("http://127.0.0.1:%d/v1", port)
}

func TestTwoInstancesInSeparateDirsRunConcurrently(t *testing.T) {
	if testing.Short() {
		t.Skip("端到端测试在 -short 下跳过")
	}
	startMock(t)

	dirA := t.TempDir()
	dirB := t.TempDir()
	portA, portB := freePort(t), freePort(t)

	startInstance(t, dirA, portA)
	startInstance(t, dirB, portB)

	healthA := waitHealth(t, portA, 10*time.Second)
	healthB := waitHealth(t, portB, 10*time.Second)

	instA := healthA["instance"].(map[string]any)
	instB := healthB["instance"].(map[string]any)
	if instA["dir"] == instB["dir"] {
		t.Fatal("两个实例的目录必须不同")
	}
	if instA["port"] == instB["port"] {
		t.Fatal("两个实例的端口必须不同")
	}
	if healthA["db"] == healthB["db"] {
		t.Fatalf("两个实例不能共用一个指标库: %v", healthA["db"])
	}

	// 各打一发，验证数据真的落在各自的库里
	for _, port := range []int{portA, portB} {
		resp, err := http.Post(fmt.Sprintf("http://127.0.0.1:%d/v1/chat/completions", port),
			"application/json",
			strings.NewReader(`{"model":"m1","messages":[{"role":"user","content":"hi"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("端口 %d 状态码 = %d", port, resp.StatusCode)
		}
	}

	for _, tc := range []struct {
		port int
		dir  string
	}{{portA, dirA}, {portB, dirB}} {
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/api/summary?hours=24", tc.port))
		if err != nil {
			t.Fatal(err)
		}
		var sum map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&sum)
		_ = resp.Body.Close()
		if sum["total"].(float64) != 1 {
			t.Fatalf("实例 %s 应该只看到自己那一条请求, 实际 %v", tc.dir, sum["total"])
		}
	}

	// 两个目录里各自有自己的 .instance.json 与 metrics.db
	for _, dir := range []string{dirA, dirB} {
		if _, err := os.Stat(filepath.Join(dir, ".instance.json")); err != nil {
			t.Fatalf("%s 缺少实例登记: %v", dir, err)
		}
		if _, err := os.Stat(filepath.Join(dir, "metrics.db")); err != nil {
			t.Fatalf("%s 缺少指标库: %v", dir, err)
		}
	}
}

func TestSecondInstanceInSameDirIsRefused(t *testing.T) {
	if testing.Short() {
		t.Skip("端到端测试在 -short 下跳过")
	}
	startMock(t)
	dir := t.TempDir()
	port := freePort(t)
	startInstance(t, dir, port)
	waitHealth(t, port, 10*time.Second)

	// 同一个目录再起一个（换端口也不行）：两个进程共享一份 metrics.db 会让
	// 账混在一起，面板上分不清是谁的数据。
	otherPort := freePort(t)
	cmd := exec.Command(binary, "--dir", dir, "--port", fmt.Sprint(otherPort))
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "UPSTREAM_API_KEY=oc_sk_e2e_123456",
		"PROXY_NO_DOTENV=1")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("同目录的第二个实例应当拒绝启动, 输出:\n%s", out)
	}
	text := string(out)
	if !strings.Contains(text, "已有实例在运行") {
		t.Fatalf("错误信息应说明同目录已有实例:\n%s", text)
	}
	if !strings.Contains(text, "metrics.db") {
		t.Fatalf("错误信息应解释为什么不允许（共享指标库）:\n%s", text)
	}
}

func TestAutoPortPicksAnotherPort(t *testing.T) {
	if testing.Short() {
		t.Skip("端到端测试在 -short 下跳过")
	}
	startMock(t)
	// 先占住一个端口
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	busy := ln.Addr().(*net.TCPAddr).Port

	// 让代理从被占的端口往上找 —— 顺延的端口由 --auto-port-span 限制
	dir := t.TempDir()
	cmd := exec.Command(binary, "--dir", dir, "--port", fmt.Sprint(busy),
		"--auto-port", "--auto-port-span", "5", "--name", "auto")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "UPSTREAM_BASE_URL="+mockURL,
		"UPSTREAM_PROVIDER=generic", "UPSTREAM_API_KEY=oc_sk_e2e_123456",
		"PROXY_NO_DOTENV=1")
	var logs strings.Builder
	cmd.Stdout = &logs
	cmd.Stderr = &logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	}()

	// 实际端口写在 .instance.json 里
	var inst struct {
		Port int `json:"port"`
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		raw, err := os.ReadFile(filepath.Join(dir, ".instance.json"))
		if err == nil && json.Unmarshal(raw, &inst) == nil && inst.Port != 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("等实例登记超时, 日志:\n%s", logs.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	if inst.Port == busy {
		t.Fatalf("被占用的端口不该被选中: %d", inst.Port)
	}
	if inst.Port <= busy || inst.Port > busy+5 {
		t.Fatalf("自动端口 %d 不在 [%d, %d] 范围里", inst.Port, busy+1, busy+5)
	}
	if !strings.Contains(logs.String(), "自动改用") {
		t.Fatalf("横幅里应说明端口被自动改掉了:\n%s", logs.String())
	}
	waitHealth(t, inst.Port, 5*time.Second)
}

// TestStartupNotBlockedBySlowModels 守住一个真的踩到过的坑。
//
// 原实现把"启动时同步一次模型目录"放在 listen() 之前。这一步只是为了面板的
// 下拉框，要打一次上游 /v1/models；网关一慢，进程就卡在"端口还没绑定"上 ——
// 而上游慢或挂掉的时候，恰恰最需要代理先起来把现场记录下来。
// 实测那个网关的 /v1/models 偶发 20 秒，启动跟着慢 20 秒。
func TestStartupNotBlockedBySlowModels(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(10 * time.Second):
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"slow-model"}]}`))
	})
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","choices":[{"message":{"content":"ok"}}],
			"usage":{"prompt_tokens":10,"completion_tokens":2}}`))
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	dir := t.TempDir()
	port := freePort(t)
	cmd := exec.Command(binary, "--dir", dir, "--port", fmt.Sprint(port), "--name", "slow")
	cmd.Dir = dir
	var logs strings.Builder
	cmd.Stdout = &logs
	cmd.Stderr = &logs
	cmd.Env = append(os.Environ(),
		"UPSTREAM_BASE_URL=http://"+ln.Addr().String()+"/v1",
		"UPSTREAM_PROVIDER=generic",
		"UPSTREAM_API_KEY=oc_sk_e2e_slow_1234",
		"PROXY_NO_DOTENV=1",
	)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	})

	t0 := time.Now()
	waitHealth(t, port, 6*time.Second)
	if elapsed := time.Since(t0); elapsed > 3*time.Second {
		t.Fatalf("上游 /v1/models 慢就把启动拖住了: 就绪用了 %v", elapsed)
	}

	// 起来了就得能干活，不能因为目录还没同步就拒绝请求。
	resp, err := http.Post(fmt.Sprintf("http://127.0.0.1:%d/v1/chat/completions", port),
		"application/json",
		strings.NewReader(`{"model":"slow-model","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		t.Fatalf("目录同步尚未完成时请求不该失败: %d\n%s", resp.StatusCode, logs.String())
	}
}
