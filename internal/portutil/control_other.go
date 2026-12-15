//go:build !windows

package portutil

import "syscall"

// control 在 POSIX 上对齐 Go 默认给监听 socket 设的选项：SO_REUSEADDR。
//
// 它只允许绑到处于 TIME_WAIT 的端口（对端先关导致连接残留），不允许两个
// **活跃**的监听者共存 —— 那需要 SO_REUSEPORT。所以开了它不影响冲突检测，
// 但关掉会让“刚被杀掉的实例”在 TIME_WAIT 期间（可达 60 秒）无法重绑，
// 表现是重启服务失败。
func control(network, address string, c syscall.RawConn) error {
	return c.Control(func(fd uintptr) {
		_ = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
	})
}
