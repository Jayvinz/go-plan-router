//go:build windows

package portutil

import "syscall"

// SO_EXCLUSIVEADDRUSE = ~SO_REUSEADDR。Go 的 syscall 包没有导出它，
// 而 Windows 上这两个选项的语义与 POSIX 相反：
//
//	SO_REUSEADDR       允许**两个进程绑定同一地址端口**，两个都成功，
//	                   连接被随机分给其中一个 —— 这正是“面板时好时坏、
//	                   一个实例跑的是旧代码”那个 bug 的成因。
//	SO_EXCLUSIVEADDRUSE 才是独占语义，能检测出别人已经绑上了。
const soExclusiveAddrUse = ^syscall.SO_REUSEADDR

func control(network, address string, c syscall.RawConn) error {
	return c.Control(func(fd uintptr) {
		_ = syscall.SetsockoptInt(syscall.Handle(fd), syscall.SOL_SOCKET,
			soExclusiveAddrUse, 1)
	})
}
