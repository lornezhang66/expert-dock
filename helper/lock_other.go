//go:build !windows

package main

// GMSCP-8075 的目录占用是 Windows 语义（打开的句柄/cwd 阻止 rename）；macOS 上
// mv/rename 不会因此失败，无需扫描，返回空即可。renameTreeForInstall 在此平台
// 退化为更长的重试窗口。
func releaseSubtreeLocks(string) []string { return nil }
