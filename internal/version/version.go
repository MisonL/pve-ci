// Package version 暴露 CLI/skill 的契约位与展示版本号。Version 由 Makefile 经 ldflags 注入；
// 没注入时（如 go install）回退到 Go 构建信息里的主模块版本，见 displayVersion。
package version

import (
	"fmt"
	"runtime/debug"
	"strings"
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

// displayVersion 解析展示用的版本号，顺序固定：
//  1. Makefile 经 ldflags 注入的 Version（发布产物走这条）；
//  2. Go 构建信息里的主模块版本——`go install <mod>/cmd/pve-ci@v0.1.1` 不经过 Makefile，
//     版本只能从这里取，否则装上发布版也被印成 "dev"，排查时判断不了手上是哪一版；
//     tag 的 v 前缀在这里剥掉，与注入值同形；
//  3. "dev"：仓库里直接 go build 的 "(devel)"、无版本依赖、或读不到构建信息。
func displayVersion(injected string, info *debug.BuildInfo) string {
	if v := strings.TrimSpace(injected); v != "" && v != "dev" {
		return v
	}
	if info == nil {
		return "dev"
	}
	mv := strings.TrimSpace(info.Main.Version)
	if mv == "" || mv == "(devel)" || mv == "none" {
		return "dev"
	}
	return strings.TrimPrefix(mv, "v")
}

func displayLine(version string, commit string) string {
	if commit != "" {
		return fmt.Sprintf("%s (contract %s, commit %s)", version, ContractVersion, commit)
	}
	return fmt.Sprintf("%s (contract %s)", version, ContractVersion)
}

// DisplayLine 是 `pve-ci --version` 的唯一输出格式：有 commit 时附 7 位 commit，
// 无 vcs 信息（外部源码 go run、从 module proxy 装的 go install）则只到 contract。
func DisplayLine(commit string) string {
	bi, _ := debug.ReadBuildInfo()
	return displayLine(displayVersion(Version, bi), commit)
}
