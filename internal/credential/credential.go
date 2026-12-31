// Package credential 收口「什么算凭据」的判定口径。
//
// 上传侧（源码快照扫描）与读回侧（脱敏）此前各写各的规则表：扫描器认的凭据
// 脱敏不认（凭据原样进归档、SQLite 与 /logs、/artifacts 出口），扫描器又把散文
// 当凭据（合法源码上传被 400 拒掉）。词表放在一处，两边各自按用途收紧。
package credential

import (
	"regexp"
	"strings"
)

// TokenPrefixPattern 是「前缀本身足以判定是凭据」的各家 token 前缀。
// 上传扫描器按它拦（命中即拒收），脱敏器按它替换。
const TokenPrefixPattern = `(?:ghp_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|xox[abpr]-[A-Za-z0-9-]{10,}` +
	`|(?:sk|rk)_live_[A-Za-z0-9]{16,}|glpat-[A-Za-z0-9_-]{20,}|npm_[A-Za-z0-9]{20,}|dop_v1_[A-Za-z0-9]{20,}` +
	`|AIza[A-Za-z0-9_-]{35,}|sk-(?:ant|proj)-[A-Za-z0-9_-]{8,}` +
	`|eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,})`

// SensitiveKeyPattern 是「键名像凭据」的键名后缀集合（键名以这些词结尾）。
// 覆盖以 token/password/passwd/secret/api_key 结尾的老口径，外加各类 *_key 形态
// （aws_secret_access_key、private_key、encryption_key、signing_key…）。
// 不含 preKey/fullKey/idempotency_key：它们是身份键，不是凭据。
const SensitiveKeyPattern = `(?:token|password|passwd|secret|api_?key|secret_?key|private_?key|access_?key` +
	`|encryption_?key|signing_?key|master_?key|stripe_?key|passphrase|credentials?|pwd|auth|session_?key)`

// placeholderMarkers 是明显的占位符片段：命中即认为不是真凭据。
var placeholderMarkers = []string{
	"<", ">", "your_", "your-", "xxxx", "placeholder", "example", "changeme",
	"redacted", "dummy", "sample", "insert_", "todo", "notreal", "notareal",
}

// LooksLikeCredential 判断一段值是否像真凭据：
// 长度够（≥16）、含大写字母或数字（真凭据几乎都这样）、且不是明显的占位符。
//
// 用途：上传扫描器对「赋值型」规则做二次判定。散文（"bearer tokens for
// authentication"）与普通标识符（"access_token = get_token()"）不算凭据，
// 否则合法源码会被整包拒收。
//
// 例外（优先级最高的下限）：**带已知 token 前缀的值一律算凭据**，不看占位符词。
// 占位符黑名单里有 sample/todo/dummy/example 这类常见词，而真实凭据被粘进
// 「带示例字样的文件」正是最常见的泄漏形态——按词判会让 `ghp_sampleValue…`
// 直接放行，那是漏判而不是误报。
func LooksLikeCredential(v string) bool {
	v = strings.Trim(v, "\"'`")
	if len(v) < 16 {
		return false
	}
	if TokenPrefixRe.MatchString(v) {
		return true
	}
	mixed := false
	for _, r := range v {
		if (r >= '0' && r <= '9') || (r >= 'A' && r <= 'Z') {
			mixed = true
			break
		}
	}
	if !mixed {
		return false
	}
	low := strings.ToLower(v)
	for _, p := range placeholderMarkers {
		if strings.Contains(low, p) {
			return false
		}
	}
	return true
}

// TokenPrefixRe 是 TokenPrefixPattern 的编译结果。
var TokenPrefixRe = regexp.MustCompile(`(?i)\b(?:` + TokenPrefixPattern + `)\b`)
