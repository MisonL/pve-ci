// Package prodpath 持有「仓库相对产物名 / stage.from」的规范谓词。
//
// 这个谓词被三处使用：配置层 ciproj（ci.json 加载/发布时就拒掉后端无法满足的写法）、
// ISO 组装层 staging（AssembleTree）、远端构建后端 buildbackend（产物名检查）。三处
// 此前各写一遍，宽窄不一：配置期放行的写法一路走到远端才失败，并被归成可重试的
// infra_failed，一个确定性配置错误被按预算反复重试，verdict 也指不到 ci.json。
//
// 本包必须是叶子包（只依赖标准库）：buildbackend -> staging -> pvetransport -> config ->
// buildbackend 已经成环，谓词放进任何一侧都会把环带上。
package prodpath

import (
	"fmt"
	"strings"
)

// stageSegBad 判断段内是否含不可用字符：PowerShell/cmd 的元字符与通配（`" | < > ? *`）、
// 反斜杠（跨平台分隔符歧义）、冒号（盘符与 NTFS ADS）、控制字符与 NUL，以及 `%`
// （cmd 在把 argv 交给 tar 之前会展开 %VAR%，等于让 ci.json 里的一个文件名去读构建机
// 的环境变量）。
func stageSegBad(seg string) bool {
	for _, r := range seg {
		switch {
		case r < 0x20 || r == 0x7f:
			return true
		case r == '"' || r == '|' || r == '<' || r == '>' || r == '?' || r == '*':
			return true
		case r == '\\' || r == ':' || r == '%':
			return true
		}
	}
	return false
}

// segShapeBad 拒绝尾随的点与空格：Win32 会把 `app.exe.`、`app.exe ` 归一成 `app.exe`，
// 两个「不同」的名字在构建机上是同一个文件，manifest 里却按原文各写一行。
func segShapeBad(seg string) bool {
	return seg != strings.TrimRight(seg, ". ")
}

// ValidStageSourceShape 是 stage.from 的规范谓词：配置层（ciproj）、ISO 组装层
// （AssembleTree）与远端构建后端（buildbackend 的产物名检查）必须共用它。
// 三份口径不一致时，配置期放行的写法会一路走到远端才失败，并被归成可重试的
// infra_failed —— 确定性配置错误被按预算反复重试，verdict 也指不到 ci.json。
//
// 允许：仓库相对路径；段内可含空格、$ 、反引号、前导点（`..foo.dll` 在 Windows 上合法）。
func ValidRepoRel(from string) bool {
	if from == "" || strings.HasPrefix(from, "/") {
		return false
	}
	segs := strings.Split(from, "/")
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
		if stageSegBad(seg) || segShapeBad(seg) {
			return false
		}
	}
	return true
}

// ValidStageSource 是配置期校验入口。
func ValidateRepoRel(from string) error {
	if !ValidRepoRel(from) {
		return fmt.Errorf("stage source %q rejected: must be a repo-relative path to a file, without .., absolute prefixes, drive letters, or shell metacharacters", from)
	}
	return nil
}
