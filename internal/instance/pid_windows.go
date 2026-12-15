//go:build windows

package instance

import (
	"syscall"
	"unsafe"
)

const stillActive = 259

var procGetExitCodeProcess = syscall.NewLazyDLL("kernel32.dll").NewProc("GetExitCodeProcess")

// PidAlive 判断进程是否还在跑。
//
// 不能用 os.FindProcess + Signal(0)：Windows 上 FindProcess 永远成功（它只是
// 查一下进程表快照里的 pid），而 Signal 直接返回“不支持”。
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
	return code == stillActive
}
