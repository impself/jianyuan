// Package yuanjian 把前端构建产物嵌进桌面可执行文件。
//
// Go 的 embed 不能引用上级目录，而桌面壳在 cmd/yuanjian 下，所以嵌入口放在模块根目录。
package yuanjian

import "embed"

// Assets 是 frontend/dist 的全部内容；frontend/dist/.gitkeep 让它在没有前端构建产物时也能编译。
//
//go:embed all:frontend/dist
var Assets embed.FS
