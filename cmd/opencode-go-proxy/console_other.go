//go:build !windows

package main

// setupConsole 在 POSIX 上是空操作：终端本来就是 UTF-8。
func setupConsole() {}
