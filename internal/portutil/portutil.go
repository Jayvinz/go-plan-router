// Package portutil 负责“端口能不能用”和“占着端口的是谁”。
//
// 这一层的存在理由：直接 bind 失败抛出的是 "address already in use"，
// 信息量等于零 —— 用户不知道该杀谁。更糟的是 Windows 上 SO_REUSEADDR 的
// 语义和 POSIX 相反（它允许两个进程绑定同一地址端口，两个都成功，连接被
// 随机分给其中一个），于是两个实例能同时“监听”同一端口，症状是面板时好
// 时坏。所以必须显式探测 + 显式报告。
package portutil

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/Jayvinz/go-plan-router/internal/config"
)

// Free 判断端口能不能绑。能绑返回空串，不能绑返回一句原因。
//
// 用一个独占 socket 真的 bind 一下试试：Windows 上用 SO_EXCLUSIVEADDRUSE
// （这样才能检测出“别人已经绑上了”）；POSIX 上开 SO_REUSEADDR，与真正的
// server 保持一致 —— 否则刚被杀掉的实例会让端口处于 TIME_WAIT（可达 60 秒），
// 探测报“被占用”，用户重启服务就失败，而实际没有任何进程在监听。
// POSIX 的 SO_REUSEADDR 只忽略 TIME_WAIT 残留，不会让两个活跃监听者共存。
func Free(host string, port int) string {
	ln, err := Listen(host, port)
	if err != nil {
		if isAddrInUse(err) {
			return "in use"
		}
		return err.Error()
	}
	_ = ln.Close()
	return ""
}

// Listen 以独占方式绑定端口，返回的 listener 供服务器直接使用。
//
// 这里已经处理了两个平台的差异，调用方不需要再判断系统：
//   - Windows：不设 reuse，Go 默认就是独占；探测额外设 SO_EXCLUSIVEADDRUSE。
//   - POSIX：Go 默认给 listener 设 SO_REUSEADDR，允许 TIME_WAIT 期间重绑。
func Listen(host string, port int) (net.Listener, error) {
	lc := net.ListenConfig{Control: control}
	return lc.Listen(context.Background(), "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
}

func isAddrInUse(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "address already in use") ||
		strings.Contains(s, "only one usage of each socket address") ||
		strings.Contains(s, "in use")
}

// legacyAppName 是更名前 /health 的 app 标识，升级窗口期旧版实例仍可能
// 占着端口，探测时要能认出来。
const legacyAppName = "simple-llm-router"

// ProbeSelf 问一下端口上那个服务是不是本程序的另一个实例。
//
// 返回 nil 表示不是 / 问不到。只看两个字段是否齐备，不校验版本 ——
// 老版本没有 version 字段时也该被认出来，否则用户拿到的提示会退化成
// “某个陌生 PID”，而实际只要双击一下自己就能解决。
func ProbeSelf(host string, port int) map[string]any {
	probe := host
	if probe == "" || probe == "0.0.0.0" || probe == "::" {
		probe = "127.0.0.1"
	}
	url := fmt.Sprintf("http://%s/health", net.JoinHostPort(probe, strconv.Itoa(port)))
	client := &http.Client{Timeout: 800 * time.Millisecond}
	resp, err := client.Get(url)
	if err != nil {
		return nil
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		return nil
	}
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil
	}
	if ok, _ := body["ok"].(bool); !ok {
		return nil
	}
	// app 字段是开鉴权后匿名 /health 也保留的公共标识；更名前的 app 标识
	// 也认（升级窗口期旧版实例可能还占着端口）；更早的版本没有 app 字段，
	// 继续用 pool 字段兜底识别。
	app, _ := body["app"].(string)
	if _, hasPool := body["pool"]; app != config.AppName && app != legacyAppName && !hasPool {
		return nil
	}
	return body
}

type procInfo struct {
	PID     int
	Name    string
	Exe     string
	Started string
	Cmd     string
}

// OwnerReport 把“谁占着端口”整理成几行可直接阅读、可直接动手的文本。
//
// 信息层级是刻意安排的：
//  1. 结论行 —— 端口被谁占、是不是自己人
//  2. 身份   —— pid / 进程名 / exe 路径 / 启动时间
//  3. 命令   —— 直接可复制的处置命令
func OwnerReport(host string, port int) []string {
	var lines []string
	me := ProbeSelf(host, port)
	pids := ListenerPIDs(port)

	if me != nil {
		// 最常见的情况：上一次启动的实例还活着（尤其是自启 + 手动双击撞在
		// 一起）。这时的正确处置是“杀掉旧的”，而不是换端口 —— 换端口会让
		// 两个实例各写一个库，面板数据看起来丢了一半。
		lines = append(lines, fmt.Sprintf("[proxy] 端口 %d 上已经有一个本程序的实例在运行", port))
		if inst, ok := me["instance"].(map[string]any); ok {
			if n, _ := inst["name"].(string); n != "" {
				lines = append(lines, "[proxy]   实例名   "+n)
			}
			if d, _ := inst["dir"].(string); d != "" {
				lines = append(lines, "[proxy]   实例目录 "+d)
			}
		}
		if db, _ := me["db"].(string); db != "" {
			lines = append(lines, "[proxy]   数据库   "+db)
		}
		if s, ok := me["sessions"].(float64); ok {
			lines = append(lines, fmt.Sprintf("[proxy]   会话数   %d", int(s)))
		}
	} else if len(pids) > 0 {
		lines = append(lines, fmt.Sprintf("[proxy] 端口 %d 被其他程序占用", port))
	} else {
		lines = append(lines, fmt.Sprintf("[proxy] 端口 %d 已被占用 (无法定位占用进程)", port))
		lines = append(lines, "[proxy]   可能是另一个用户的进程, 或权限不足无法查询")
	}

	for _, pid := range pids {
		d := OwnerDetails(pid)
		lines = append(lines, fmt.Sprintf("[proxy]   PID      %d", pid))
		if d.Name != "" {
			lines = append(lines, "[proxy]   进程     "+d.Name)
		}
		if d.Exe != "" {
			lines = append(lines, "[proxy]   路径     "+d.Exe)
		}
		if d.Started != "" {
			lines = append(lines, "[proxy]   启动于   "+d.Started)
		}
		if d.Cmd != "" {
			cmd := d.Cmd
			if len(cmd) > 300 {
				cmd = cmd[:297] + "..."
			}
			lines = append(lines, "[proxy]   命令行   "+cmd)
		}
		if runtime.GOOS == "windows" {
			lines = append(lines, fmt.Sprintf("[proxy]   结束它   taskkill /PID %d /F", pid))
		} else {
			lines = append(lines, fmt.Sprintf("[proxy]   结束它   kill -9 %d", pid))
		}
	}

	// 处置建议按“信息是否充分”分档，不硬推某一种做法。
	if me != nil {
		lines = append(lines, "[proxy] 处理: 先结束上面那个实例再启动; "+
			"或在另一个目录用另一个端口起一个新实例")
	} else if len(pids) > 0 {
		lines = append(lines, "[proxy] 处理: 确认上面那个程序是否需要保留 —— 不需要就按上面的命令结束它")
		lines = append(lines, fmt.Sprintf("[proxy]       需要保留则换端口: --port %d (或 .env 里改 PORT=%d)", port+1, port+1))
	} else {
		lines = append(lines, fmt.Sprintf("[proxy] 处理: 换端口 --port %d, 或用 --auto-port 让它自己找一个", port+1))
	}
	return lines
}

// ownerDetails 在平台文件里实现（Windows / POSIX 的查询手段完全不同）。

func runCommand(timeout time.Duration, name string, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).Output()
	if err != nil && len(out) == 0 {
		return ""
	}
	return string(out)
}

// FormatWinTime 把 CIM/wmic 的时间戳归一成 "YYYY-MM-DD HH:MM:SS"。
//
// wmic 给 20261210212511.000000+480，CIM 的 JSON 给
// /Date(1765322711000)/。用户要看的是“什么时候启动的”，不是格式本身，
// 所以两种都认，认不出就原样返回（总比丢掉强）。
func FormatWinTime(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if len(raw) >= 14 && isAllDigits(raw[:14]) {
		return fmt.Sprintf("%s-%s-%s %s:%s:%s",
			raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:12], raw[12:14])
	}
	if strings.HasPrefix(raw, "/Date(") || isAllDigits(raw) {
		var digits strings.Builder
		for _, r := range raw {
			if r >= '0' && r <= '9' {
				digits.WriteRune(r)
			}
		}
		d := digits.String()
		if len(d) >= 13 {
			d = d[:13]
		}
		if len(d) == 10 || len(d) == 13 {
			if secs, err := strconv.ParseInt(d[:10], 10, 64); err == nil {
				return time.Unix(secs, 0).Local().Format("2006-01-02 15:04:05")
			}
		}
	}
	return raw
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
