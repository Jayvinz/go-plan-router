//go:build !windows

package instance

import (
	"errors"
	"syscall"
)

// PidAlive 判断进程是否还在跑。
//
// signal 0 只做权限与存在性检查，不真的发信号；EPERM 说明进程存在但属于
// 别的用户，仍然算活着。
func PidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	if err == nil {
		return true
	}
	return errors.Is(err, syscall.EPERM)
}
