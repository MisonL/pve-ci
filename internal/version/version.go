// Package version 由 Makefile 经 ldflags 注入 Version；ContractVersion 是 skill/CLI 契约自检位。
package version

import (
	"fmt"
	"runtime/debug"
)

var Version = "dev"

// ContractVersion 是 skill/CLI 的兼容位：skill 里写的旗标与动词在旧构建上不存在时，
// `pve-ci skill check` 就该拒绝配对，而不是让 agent 拿着新手册去撞 unknown flag。
// 0.1.0 起为 2（新增 info / watch / project member / whoami / passwd、
// run list --offset、token create --out / token list --all）；
// 其后为 3（新增 config list——runner 取 --config-sha 的入口，0.1.0 的构建里没有）。
const ContractVersion = "3"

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
