package main

import (
	"strings"
	"syscall"
	"unsafe"
)

var messageBox = syscall.NewLazyDLL("user32.dll").NewProc("MessageBoxW")

// showFatalDialog 弹出系统错误对话框，等用户点掉才返回。启动阶段的失败发生在 Wails 窗口创建之前，
// 用不上它的对话框；而 GUI 程序没有控制台，不弹窗用户就看不到任何原因。
func showFatalDialog(message string) {
	// UTF16PtrFromString 只在字符串里有 NUL 时出错：标题是常量，正文先去掉 NUL，所以两者都不会出错。
	title, _ := syscall.UTF16PtrFromString("源鉴 Yuanjian 启动失败")
	text, _ := syscall.UTF16PtrFromString(strings.ReplaceAll(message, "\x00", ""))
	messageBox.Call(0, uintptr(unsafe.Pointer(text)), uintptr(unsafe.Pointer(title)), 0x10) // MB_ICONERROR | MB_OK
}
