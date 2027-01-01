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

// prefixShapeRe 抓「已知前缀 + 至少 16 个 token 字符」这一形态，且**不要求词尾边界**：
// `TokenPrefixRe` 末尾的 `\b` 挡不住 `ghp_AbC…_rotating`、尾部下划线、变体后缀这类形态
// （评审与机器评审都独立指出这点），而这类值恰恰是真的凭据被粘进了带占位符字样的文件。
// 命中的值还要再过一次 hasUpperOrDigit：`ghp_placeholder_token_value_goes_here` 这种
// 全小写的文档占位符不算凭据，避免把说明文字判成泄漏。
var prefixShapeRe = regexp.MustCompile(`(?:^|[^A-Za-z0-9])(ghp_|github_pat_|glpat-|npm_|dop_v1_|xox[abpr]-|sk_live_|rk_live_|sk-ant-|sk-proj-|AIza|eyJ)[A-Za-z0-9_-]{16,}`)

func prefixShaped(v string) bool {
	for _, m := range prefixShapeRe.FindAllString(v, -1) {
		// 剥掉前缀本身再判体部：前缀里可能带大小写（AIza/eyJ），不能作为「高熵」证据。
		body := m
		for _, p := range []string{"ghp_", "github_pat_", "glpat-", "npm_", "dop_v1_",
			"xoxa-", "xoxb-", "xoxp-", "sk_live_", "rk_live_", "sk-ant-", "sk-proj-", "AIza", "eyJ"} {
			if i := strings.Index(body, p); i >= 0 {
				body = body[i+len(p):]
				break
			}
		}
		if hasUpperOrDigit(body) {
			return true
		}
	}
	return false
}

func hasUpperOrDigit(s string) bool {
	for _, r := range s {
		if (r >= '0' && r <= '9') || (r >= 'A' && r <= 'Z') {
			return true
		}
	}
	return false
}

// LooksLikeCredential 判断一段值是否像真凭据：
// 长度够（≥16）、含大写字母或数字（真凭据几乎都这样）、且不是明显的占位符。
//
// 用途：上传扫描器对「赋值型」规则做二次判定。散文（"bearer tokens for
// authentication"）与普通标识符（"access_token = get_token()"）不算凭据，
// 否则合法源码会被整包拒收。
//
// 例外（优先级最高的下限）：**带已知 token 前缀 + 高熵体的值一律算凭据**，不看占位符词。
// 占位符黑名单里有 sample/todo/dummy/example 这类常见词，「真凭据被粘进带示例字样的文件」
// 正是最常见的泄漏形态，按词判会让本函数放行。
// 边界要说清，而且要按前缀分开说（上一版这里写成「一律是纵深防御」，终审拿规则表推翻了一半）：
// 上传扫描器对已知前缀另有无条件命中的直规则（internal/source/secretscan.go），但**直规则的
// 体部字符类各不相同**——`glpat-` 是 `[a-z0-9_-]{20,}`（允许下划线），而 `ghp_`/`github_pat_`/
// `npm_`/`sk_live_`/`dop_v1_` 是 `[a-z0-9]{20,}`（不允许）。于是：
//
//	体部不含下划线 → 直规则本来就能拦，本函数的收口属纵深防御（不改变端到端结果）；
//	体部含下划线（如 `ghp_sample_1234567890AbCdEf`）→ 连续段被截断，**直规则不命中**，
//	  端到端只剩本函数这一层；收紧前这类值会被放行，收紧后才拒收——这一部分是端到端修复，
//	  不是纵深防御。
//
// 两层都有测试钉住：`internal/source/secret_prefix_e2e_test.go`（真防线，摘掉 prefixShaped
// 即红）与本包 `TestPrefixShapeIsTheOnlyLayerForUnderscoredBodies`。
func LooksLikeCredential(v string) bool {
	v = strings.Trim(v, "\"'`")
	if len(v) < 16 {
		return false
	}
	if TokenPrefixRe.MatchString(v) || prefixShaped(v) {
		return true
	}
	mixed := hasUpperOrDigit(v)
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
