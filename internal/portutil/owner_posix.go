//go:build !windows

package portutil

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// OwnerDetails 补齐一个 PID 的身份信息。
func OwnerDetails(pid int) procInfo {
	info := procInfo{PID: pid}
	if pid > 0 {
		ownerDetailsPosix(pid, &info)
	}
	return info
}

// ListenerPIDs 返回这个端口上处于 LISTENING 的 PID 列表。
//
// /proc 优先（不依赖任何外部命令，精简镜像里也有），没有 /proc 才退到 lsof。
func ListenerPIDs(port int) []int {
	if pids := listenerPIDsProc(port); len(pids) > 0 {
		return pids
	}
	return listenerPIDsLsof(port)
}

// ownerDetailsPosix 用 /proc 优先、ps 兜底。
//
// /proc 比 ps 更值得依赖：精简镜像里 ps 可能是 busybox 版本、字段名支持不全，
// 而 /proc 是内核接口，格式稳定。
func ownerDetailsPosix(pid int, info *procInfo) {
	if raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid)); err == nil {
		info.Name = strings.TrimSpace(string(raw))
	}
	if raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid)); err == nil {
		var args []string
		for _, part := range strings.Split(string(raw), "\x00") {
			if part != "" {
				args = append(args, part)
			}
		}
		if len(args) > 0 {
			info.Cmd = strings.Join(args, " ")
			if info.Name == "" {
				parts := strings.Split(args[0], "/")
				info.Name = parts[len(parts)-1]
			}
		}
	}
	if target, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid)); err == nil {
		info.Exe = target
	}
	// 启动时间：读 /proc/<pid>/stat 第 22 字段（starttime，单位 tick），
	// 再配合 btime 换算成墙钟。这比解析 ps 的 lstart 可靠 —— 后者受 locale
	// 影响，而且字段里有空格，切分很容易错位。
	info.Started = procStartTime(pid)
	// 全都拿不到（比如没有 /proc）才退到 ps。
	if info.Name == "" && info.Cmd == "" {
		text := strings.TrimSpace(runCommand(5*time.Second, "ps", "-o",
			"comm=,args=", "-p", strconv.Itoa(pid)))
		if text != "" {
			fields := strings.Fields(text)
			info.Name = fields[0]
			info.Cmd = text
		}
	}
}

// procStartTime 从 /proc/<pid>/stat 算出进程启动的墙钟时间。
//
// stat 里第 22 个字段是进程启动后经过的时钟 tick 数，需要 btime（系统启动
// 时刻）+ starttime/HZ 才算得出绝对时间。HZ 在用户态拿不到标准接口，按 100
// 试（Linux 上绝大多数发行版都是 100）。算错也没关系：这个值只用于给人
// 参考，不该让它把整条报错搞崩。
func procStartTime(pid int) string {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return ""
	}
	text := string(raw)
	// comm 字段可能含空格和右括号，所以从最后一个 ')' 之后开始切，否则字段
	// 会错位 —— 这是解析 stat 的经典坑。
	idx := strings.LastIndex(text, ")")
	if idx < 0 {
		return ""
	}
	fields := strings.Fields(text[idx+1:])
	if len(fields) < 20 {
		return ""
	}
	startTicks, err := strconv.ParseInt(fields[19], 10, 64)
	if err != nil {
		return ""
	}
	statRaw, err := os.ReadFile("/proc/stat")
	if err != nil {
		return ""
	}
	var btime int64
	for _, line := range strings.Split(string(statRaw), "\n") {
		if strings.HasPrefix(line, "btime ") {
			btime, _ = strconv.ParseInt(strings.TrimSpace(line[6:]), 10, 64)
			break
		}
	}
	if btime == 0 {
		return ""
	}
	when := btime + startTicks/100
	return time.Unix(when, 0).Local().Format("2006-01-02 15:04:05")
}

// listenerPIDsProc 从 /proc 里找出监听该端口的 PID。没有 /proc 就返回 nil。
//
// 为什么不只靠 lsof：很多精简发行版和容器镜像（python:slim / alpine /
// distroless）根本没装 lsof，报错会退化成“无法定位占用进程”——而那是
// 最该给出信息的时候。/proc 是内核自己提供的，只要有 /proc 就能用。
//
// /proc/net/tcp 里本地地址是 "0100007F:AF10" 这种形式：大写十六进制的
// 地址:端口，端口要按十六进制解析。
func listenerPIDsProc(port int) []int {
	var pids []int
	seen := map[int]bool{}
	for _, name := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		raw, err := os.ReadFile(name)
		if err != nil {
			continue
		}
		lines := strings.Split(string(raw), "\n")
		for i, line := range lines {
			if i == 0 {
				continue // 表头
			}
			f := strings.Fields(line)
			if len(f) < 10 {
				continue
			}
			// f[1]=local, f[3]=state, f[9]=inode；state 0A = TCP_LISTEN
			if f[3] != "0A" {
				continue
			}
			colon := strings.LastIndex(f[1], ":")
			if colon < 0 {
				continue
			}
			lport, err := strconv.ParseInt(f[1][colon+1:], 16, 32)
			if err != nil || int(lport) != port {
				continue
			}
			pid := pidOfSocketInode(f[9])
			if pid > 0 && !seen[pid] {
				seen[pid] = true
				pids = append(pids, pid)
			}
		}
	}
	return pids
}

// pidOfSocketInode 反查哪个进程持有这个 socket inode。
//
// /proc/<pid>/fd/* 是指向 "socket:[<inode>]" 的符号链接，逐个比对即可。
// 遍历所有进程听起来重，但只在启动失败时走一次，而且读目录比启动 lsof 便宜。
func pidOfSocketInode(inode string) int {
	if inode == "" || inode == "0" {
		return 0
	}
	target := "socket:[" + inode + "]"
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	for _, ent := range entries {
		pid, err := strconv.Atoi(ent.Name())
		if err != nil {
			continue
		}
		fdDir := "/proc/" + ent.Name() + "/fd"
		fds, err := os.ReadDir(fdDir)
		if err != nil {
			continue
		}
		for _, fd := range fds {
			if link, err := os.Readlink(fdDir + "/" + fd.Name()); err == nil && link == target {
				return pid
			}
		}
	}
	return 0
}

// listenerPIDsLsof 是最后一条退路（macOS / 没有 /proc 的系统）。
func listenerPIDsLsof(port int) []int {
	text := runCommand(8*time.Second, "lsof", "-nP",
		fmt.Sprintf("-iTCP:%d", port), "-sTCP:LISTEN", "-t")
	var pids []int
	for _, tok := range strings.Fields(text) {
		if pid, err := strconv.Atoi(tok); err == nil {
			pids = append(pids, pid)
		}
	}
	return pids
}
