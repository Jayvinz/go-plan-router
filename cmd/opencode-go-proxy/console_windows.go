//go:build windows

package main

import "syscall"

// setupConsole 把控制台代码页切到 UTF-8。
//
// Windows 中文版的默认代码页是 936（GBK），而日志里必然出现 GBK 表示不了的
// 字符（emoji、其它语种、模型返回的任意文本）。Go 不像 Python 那样会因为
// 编码抛异常，但终端会把 UTF-8 字节按 GBK 解释成一堆乱码 —— 日志等于没法看。
// 切一次代码页就够了，失败也不影响任何功能。
func setupConsole() {
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	setOut := kernel32.NewProc("SetConsoleOutputCP")
	setIn := kernel32.NewProc("SetConsoleCP")
	if setOut.Find() == nil {
		_, _, _ = setOut.Call(65001)
	}
	if setIn.Find() == nil {
		_, _, _ = setIn.Call(65001)
	}
}
