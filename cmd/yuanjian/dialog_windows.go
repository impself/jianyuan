package main

import (
	"strings"
	"syscall"
	"unsafe"
)

// 系统对话框的图标标志（MB_ICON*）。
const (
	iconError       = 0x10
	iconInformation = 0x40
)

var messageBox = syscall.NewLazyDLL("user32.dll").NewProc("MessageBoxW")

// showDialog 弹出系统对话框，等用户点掉才返回。启动阶段的说明发生在 Wails 窗口创建之前，用不上它的
// 对话框；而 GUI 程序没有控制台，不弹窗用户就看不到任何原因。
func showDialog(title, message string, icon uintptr) {
	// UTF16PtrFromString 只在字符串里有 NUL 时出错：标题是常量，正文先去掉 NUL，所以两者都不会出错。
	t, _ := syscall.UTF16PtrFromString(title)
	text, _ := syscall.UTF16PtrFromString(strings.ReplaceAll(message, "\x00", ""))
	messageBox.Call(0, uintptr(unsafe.Pointer(text)), uintptr(unsafe.Pointer(t)), icon)
}
