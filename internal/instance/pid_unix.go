//go:build !windows

package instance

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
)

// PidAlive 判断登记里的 pid 是否还是本程序的进程在跑。
//
// 只看 kill(pid, 0) 不够：主机重启/崩溃后 PID 会被系统复用，甚至落到别的
// 用户进程上（kill 返回 EPERM，旧实现把它当成“活着”），陈旧的 .instance.json
// 就会一直挡住新实例启动。所以确认 PID 存在后，再核对 /proc/<pid> 里的
// exe / cmdline 是否指向当前程序。
func PidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	if err != nil && !errors.Is(err, syscall.EPERM) {
		return false
	}
	return sameExecutable(pid)
}

// sameExecutable 核对 pid 对应的进程是不是当前这个二进制。
//
// 非 Linux 的 Unix 没有 /proc 可读，保留旧的“PID 存在即活着”判断；
// 拿不到自己路径或查询接口不可用时也保守按活着处理（宁可多拦一次）。
func sameExecutable(pid int) bool {
	if runtime.GOOS != "linux" {
		return true
	}
	self, err := os.Executable()
	if err != nil || self == "" {
		return true
	}
	selfBase := filepath.Base(self)

	link, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	if err == nil {
		// 进程运行期间二进制被替换时 exe 链接会带 " (deleted)" 后缀。
		link = strings.TrimSuffix(link, " (deleted)")
		return filepath.Base(link) == selfBase
	}
	if os.IsNotExist(err) {
		return false // 进程已退出（或只剩空的 /proc 项，例如僵尸）
	}
	if cmd, cerr := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid)); cerr == nil && len(cmd) > 0 {
		argv0 := string(cmd)
		if i := strings.IndexByte(argv0, 0); i >= 0 {
			argv0 = argv0[:i]
		}
		if argv0 != "" {
			return filepath.Base(argv0) == selfBase
		}
	}
	// 读不到进程信息（例如别的用户进程、权限受限）→ 无法确认是本程序，
	// 按陈旧登记处理，避免重启后再次被 PID 复用卡住启动。
	return false
}
