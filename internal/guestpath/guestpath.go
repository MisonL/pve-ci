// Package guestpath 是 guest 文件路径的单一谓词：controller（Go）与宿主 wrapper（bash）
// 使用同一套规则，归一化只在 Go 侧做一次（Normalize），wrapper 只接受规范形式。
//
// 规则：只放行 C:\ci\ 之内的路径；拒绝 Win32 别名（.. 段、段尾 '.'/' '）、
// shell/PowerShell 元字符与通配符（" ' ; $ & | < > ` * ? [ ]）、控制字符。
package guestpath

import (
	"fmt"
	"strings"
)

const canonPrefix = `C:\ci\`
const lowerPrefix = `c:\ci\`

// forbidden 是两侧共同拒绝的字符集合（bash wrapper 逐个 case 列出同一集合）。
func forbidden(r rune) bool {
	if r < 0x20 || r == 0x7f {
		return true
	}
	return strings.ContainsRune("\"';$&|<>`*?[]", r)
}

// Validate 检查路径是否落在 C:\ci\ 内且不含别名/元字符。
func Validate(s string) error {
	if s == "" {
		return fmt.Errorf("guest path: empty")
	}
	n := strings.ToLower(strings.ReplaceAll(s, "/", `\`))
	if !strings.HasPrefix(n, lowerPrefix) {
		return fmt.Errorf("guest path %q outside C:\\ci\\", s)
	}
	segs := strings.Split(n, `\`)
	for _, seg := range segs[2:] { // segs[0]=c:, segs[1]=ci
		if seg == ".." {
			return fmt.Errorf("guest path %q contains ..", s)
		}
		// Win32 会剥掉段尾的 '.'/' '（C:\ci\a.ps1. 与 a.ps1 是同一文件），别名一律拒绝。
		if seg != "" && seg != strings.TrimRight(seg, " .") {
			return fmt.Errorf("guest path %q has trailing dot/space", s)
		}
	}
	for _, r := range s {
		if forbidden(r) {
			return fmt.Errorf("guest path %q has forbidden char %q", s, r)
		}
	}
	return nil
}

// Normalize 校验并返回规范形式：分隔符统一为 \、前缀统一为 C:\ci\。
// 发给 host wrapper 的必须是这个形式（wrapper 不接受前向斜杠或大小写变体）。
func Normalize(s string) (string, error) {
	if err := Validate(s); err != nil {
		return "", err
	}
	p := strings.ReplaceAll(s, "/", `\`)
	return canonPrefix + p[len(canonPrefix):], nil
}
