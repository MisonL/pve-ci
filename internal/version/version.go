// Package version 由 Makefile 经 ldflags 注入 Version；ContractVersion 是 skill/CLI 契约自检位。
package version

import (
	"fmt"
	"runtime/debug"
)

var Version = "dev"

const ContractVersion = "1"

// Commit 返回 Go 构建信息里的 vcs.revision 前 7 位；无 vcs 信息（如 go run 外部源码）时返回空串。
// 用于 `pve-ci --version` 区分同一 Version 下的不同构建（Round-4：线上二进制曾无法从版本号判断来源）。
func Commit() string {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	for _, s := range bi.Settings {
		if s.Key == "vcs.revision" && len(s.Value) >= 7 {
			return s.Value[:7]
		}
	}
	return ""
}

// DisplayLine 是 `pve-ci --version` 的唯一输出格式：有 commit 时附 7 位 commit，
// 无 vcs 信息（外部源码 go run 等）则只到 contract。
func DisplayLine(commit string) string {
	if commit != "" {
		return fmt.Sprintf("%s (contract %s, commit %s)", Version, ContractVersion, commit)
	}
	return fmt.Sprintf("%s (contract %s)", Version, ContractVersion)
}
