//go:build windows

package portutil

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// OwnerDetails 补齐一个 PID 的身份信息：进程名、exe 路径、启动时间、命令行。
//
// 为什么不用 Go 的 text 模式读命令输出：中文 Windows 的 tasklist / wmic 输出
// 是 GBK，直接当 UTF-8 会得到乱码。这里只取命令行里能对齐的字段，并且
// 全部走“失败即降级”的路径 —— 拿不到就留空，绝不编造。报错里写错 PID
// 比不写更害人。
func OwnerDetails(pid int) procInfo {
	info := procInfo{PID: pid}
	if pid > 0 {
		ownerDetailsWindows(pid, &info)
	}
	return info
}

// ListenerPIDs 返回这个端口上处于 LISTENING 的 PID 列表。
func ListenerPIDs(port int) []int { return listenerPIDsWindows(port) }

// ownerDetailsWindows 按“信息量优先、失败即降级”的顺序问三种来源。
//
// 没有一条在所有 Windows 版本上都靠得住：wmic 在新版被移除，PowerShell
// 启动要几百毫秒且可能被策略拦截，tasklist 又只有名字。所以三条都试，
// 每条都是可选的。
func ownerDetailsWindows(pid int, info *procInfo) {
	// --- 进程名：tasklist 每个 Windows 都有 ---
	text := runCommand(6*time.Second, "tasklist", "/FI",
		fmt.Sprintf("PID eq %d", pid), "/FO", "CSV", "/NH")
	if r := csv.NewReader(strings.NewReader(text)); r != nil {
		if rows, err := r.ReadAll(); err == nil {
			for _, row := range rows {
				if len(row) >= 2 && strings.TrimSpace(row[1]) == strconv.Itoa(pid) {
					info.Name = strings.TrimSpace(row[0])
					break
				}
			}
		}
	}

	// --- exe 路径 + 命令行 + 启动时间：CIM 最全 ---
	// ConvertTo-Json 保证字段边界可靠；-NoProfile 避免加载用户配置变慢。
	script := fmt.Sprintf(
		"$p = Get-CimInstance Win32_Process -Filter 'ProcessId=%d' "+
			"-ErrorAction SilentlyContinue;"+
			"if ($p) { $o = @{exe=$p.ExecutablePath; cmd=$p.CommandLine;"+
			" started=$p.CreationDate; name=$p.Name};"+
			"$o | ConvertTo-Json -Compress }", pid)
	text = strings.TrimSpace(runCommand(12*time.Second, "powershell",
		"-NoProfile", "-NonInteractive", "-Command", script))
	if strings.HasPrefix(text, "{") {
		var d struct {
			Exe     string `json:"exe"`
			Cmd     string `json:"cmd"`
			Started string `json:"started"`
			Name    string `json:"name"`
		}
		if err := json.Unmarshal([]byte(text), &d); err == nil {
			info.Exe = strings.TrimSpace(d.Exe)
			info.Cmd = strings.TrimSpace(d.Cmd)
			if info.Name == "" {
				info.Name = strings.TrimSpace(d.Name)
			}
			// CIM 给的是 /Date(1700000000000)/ 或 ISO，两种都归一成
			// "YYYY-MM-DD HH:MM:SS"，否则用户看不出“挂了多久”。
			info.Started = FormatWinTime(d.Started)
		}
	}

	// --- 退路：wmic（老系统上比 CIM 快，新版可能已移除）---
	if info.Exe == "" || info.Started == "" {
		text = runCommand(8*time.Second, "wmic", "process", "where",
			fmt.Sprintf("ProcessId=%d", pid), "get",
			"ExecutablePath,CreationDate,CommandLine", "/format:csv")
		if r := csv.NewReader(strings.NewReader(text)); r != nil {
			if rows, err := r.ReadAll(); err == nil {
				for _, row := range rows {
					// CSV 形如 Node,CreationDate,ExecutablePath,CommandLine
					if len(row) < 4 {
						continue
					}
					cells := make([]string, len(row))
					for i, c := range row {
						cells[i] = strings.TrimSpace(c)
					}
					if len(cells[1]) < 4 || !isDigits(cells[1][:4]) {
						continue
					}
					if info.Started == "" {
						info.Started = FormatWinTime(cells[1])
					}
					if info.Exe == "" {
						info.Exe = cells[2]
					}
					if info.Cmd == "" {
						info.Cmd = cells[3]
					}
					break
				}
			}
		}
	}
}

func isDigits(s string) bool {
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

// listenerPIDsWindows 从 netstat 里找出监听该端口的 PID。
//
// 不能只看有没有 ':45104' —— 那会把 127.0.0.1:45104->1.2.3.4:443 这种
// **出站**连接也匹配进来，PID 就是我们自己。必须要求本地地址列真的以这个
// 端口结尾，且状态是 LISTENING。
func listenerPIDsWindows(port int) []int {
	text := runCommand(8*time.Second, "netstat", "-ano", "-p", "TCP")
	var pids []int
	seen := map[int]bool{}
	want := strconv.Itoa(port)
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		proto := strings.ToUpper(fields[0])
		if proto != "TCP" && proto != "TCPV6" {
			continue
		}
		local, state, pidStr := fields[1], strings.ToUpper(fields[3]), fields[4]
		// 本地地址形如 0.0.0.0:45104 或 [::]:45104 —— 端口永远是最后一个冒号
		// 之后的部分。反向匹配整个 ":45104" 会把出站连接也算进来。
		colon := strings.LastIndex(local, ":")
		if colon < 0 || local[colon+1:] != want || state != "LISTENING" {
			continue
		}
		pid, err := strconv.Atoi(pidStr)
		if err != nil || seen[pid] {
			continue
		}
		seen[pid] = true
		pids = append(pids, pid)
	}
	return pids
}
