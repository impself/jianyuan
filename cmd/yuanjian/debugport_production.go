//go:build !acceptance

package main

// debugPortArgs 在正式构建里不追加任何浏览器参数；验收构建的对应实现见 debugport_acceptance.go。
func debugPortArgs() []string { return nil }
