//go:build acceptance

package main

import (
	"fmt"
	"os"
	"strconv"
)

// debugPortArgs 只编进带 acceptance 标签的验收构建：按 YUANJIAN_DEBUG_PORT 让 WebView2 打开本机回环上的
// 调试端口，验收脚本借此像用户一样驱动真实窗口。正式构建不选这个文件，没有这条通道。
func debugPortArgs() []string {
	port, err := strconv.Atoi(os.Getenv("YUANJIAN_DEBUG_PORT"))
	if err != nil || port < 1024 || port > 65535 {
		return nil
	}
	return []string{fmt.Sprintf("--remote-debugging-port=%d", port)}
}
