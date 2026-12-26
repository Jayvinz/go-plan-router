//go:build windows

package instance

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

const stillActive = 259

const processQueryLimitedInformation = 0x1000

var (
	procGetExitCodeProcess   = syscall.NewLazyDLL("kernel32.dll").NewProc("GetExitCodeProcess")
	procQueryFullProcessName = syscall.NewLazyDLL("kernel32.dll").NewProc("QueryFullProcessImageNameW")
)

// PidAlive 判断登记里的 pid 是否还是本程序的进程在跑。
//
// 不能用 os.FindProcess + Signal(0)：Windows 上 FindProcess 永远成功（它只是
// 查一下进程表快照里的 pid），而 Signal 直接返回“不支持”。也不能只看
// GetExitCodeProcess == STILL_ACTIVE：重启/崩溃后 PID 被别的程序复用时会误判
// 成旧实例还活着，这里同时核对进程映像名是否就是当前二进制。
func PidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := syscall.OpenProcess(syscall.PROCESS_QUERY_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer func() { _ = syscall.CloseHandle(h) }()
	if err := procGetExitCodeProcess.Find(); err != nil {
		// 拿不到接口就按“活着”处理：宁可多拦一次，也不要误删别人的登记。
		return true
	}
	var code uint32
	r, _, _ := procGetExitCodeProcess.Call(uintptr(h), uintptr(unsafe.Pointer(&code)))
	if r == 0 {
		return true
	}
	if code != stillActive {
		return false
	}
	return sameExecutable(pid)
}

// sameExecutable 核对 pid 对应的进程映像名是不是当前这个二进制。
// 查询接口或路径不可用时保守按“活着”处理（宁可多拦一次）。
func sameExecutable(pid int) bool {
	self, err := os.Executable()
	if err != nil || self == "" {
		return true
	}
	h, err := syscall.OpenProcess(processQueryLimitedInformation, false, uint32(pid))
	if err != nil {
		// 打不开句柄（进程已退出、权限受限/别的用户进程）→ 不能确认是本程序。
		return false
	}
	defer func() { _ = syscall.CloseHandle(h) }()
	if err := procQueryFullProcessName.Find(); err != nil {
		return true
	}
	buf := make([]uint16, 260)
	size := uint32(len(buf))
	r, _, _ := procQueryFullProcessName.Call(uintptr(h), 0,
		uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)))
	if r == 0 || size == 0 {
		return true
	}
	other := syscall.UTF16ToString(buf[:size])
	return strings.EqualFold(filepath.Base(other), filepath.Base(self))
}
