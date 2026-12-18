// Package guestpath 是 guest 文件路径的单一谓词：controller（Go）与宿主 wrapper（bash）
// 使用同一套规则，归一化只在 Go 侧做一次（Normalize），wrapper 只接受规范形式。
//
// 规则：只放行 C:\ci\ 之内的路径；每段只允许严格 ASCII 白名单 [A-Za-z0-9._+-]。
// 拒绝 Win32 别名（.. 段、段尾 '.'/' '、空段、冒号备用数据流）、空白、非 ASCII、
// 控制字符以及 shell/PowerShell 元字符与通配符。白名单是 reGuestArg 的子集：
// Validate 放行的路径必然能作为 qm guest-exec 的 argv 元素原样发送。
package guestpath

import (
	"fmt"
	"strings"
)

// maxPathLen 与传输层单行上限一致（pvetransport.maxPayloadLine）：超过就发不出去，
// 与其在 readLines 变成另一种错误，不如在谓词里直接拒绝，两侧（含 wrapper）同口径。
const maxPathLen = 4096

const canonPrefix = `C:\ci\`
const lowerPrefix = `c:\ci\`

// allowedSegmentByte 是段内允许的字符：字母数字与 . _ + -。
// 与 wrapper check_guest_ci_path 的显式字符清单逐字节一致（不用区域相关的范围匹配）。
func allowedSegmentByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' ||
		b == '.' || b == '_' || b == '+' || b == '-'
}

// asciiLower 只折叠 ASCII A-Z。不能用 strings.ToLower：Unicode 简单折叠会把非 ASCII
// 字符折成 ASCII（İ U+0130 → i、K U+212A → k），白名单就会漏过非 ASCII 字节，而
// wrapper 与 reGuestArg 按原字节检查会拒绝——两侧结论分叉。
func asciiLower(s string) string {
	var b []byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			if b == nil {
				b = []byte(s)
			}
			b[i] = c + ('a' - 'A')
		}
	}
	if b == nil {
		return s
	}
	return string(b)
}

// Validate 检查路径是否落在 C:\ci\ 内且只含白名单字符。
func Validate(s string) error {
	if s == "" {
		return fmt.Errorf("guest path: empty")
	}
	if len(s) > maxPathLen {
		return fmt.Errorf("guest path length %d exceeds %d", len(s), maxPathLen)
	}
	n := asciiLower(strings.ReplaceAll(s, "/", `\`))
	if !strings.HasPrefix(n, lowerPrefix) {
		return fmt.Errorf("guest path %q outside C:\\ci\\", s)
	}
	body := n[len(lowerPrefix):]
	if body == "" {
		return nil // C:\ci\ 根目录
	}
	for _, seg := range strings.Split(body, `\`) {
		if seg == "" {
			return fmt.Errorf("guest path %q has empty segment", s)
		}
		if seg == ".." {
			return fmt.Errorf("guest path %q contains ..", s)
		}
		// Win32 会剥掉段尾的 '.'/' '（C:\ci\a.ps1. 与 a.ps1 是同一文件），别名一律拒绝。
		if strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, " ") {
			return fmt.Errorf("guest path %q has trailing dot/space", s)
		}
		for i := 0; i < len(seg); i++ {
			if !allowedSegmentByte(seg[i]) {
				return fmt.Errorf("guest path %q has forbidden char %q", s, seg[i])
			}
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
