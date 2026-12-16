// 脱敏（spec §5.6-J）：唯一执行点是 controller 读回层，同时管住归档/stdout/agent 历史。
// 规则：IP、MAC、域名敏感面、SID、用户目录、AK/LTAI/token/password、代理凭据。
// 断言业务文本（校验通过/失败 N 项等）不在替换范围。
package archive

import "regexp"

var redactions = []struct {
	re   *regexp.Regexp
	repl string
}{
	{regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?-----END [A-Z ]*PRIVATE KEY-----`), `[REDACTED-PRIVATE-KEY]`},
	{regexp.MustCompile(`(?i)PVEAPIToken=[^\s"'}]+`), `PVEAPIToken=[REDACTED]`}, // PVE API token 形态（止于引号/花括号，保持 JSON 完整）
	{regexp.MustCompile(`(?i)\bbearer\s+[^\s]+`), `Bearer [REDACTED]`},          // Authorization: bearer ...
	{regexp.MustCompile(`\b[A-Za-z0-9._%+-]+:[^@\s]+@`), `[REDACTED-CRED@]`},    // user:pass@host
	{regexp.MustCompile(`(?i)\b(LTAI[0-9A-Za-z]{8,}|AKIA[0-9A-Z]{12,})\b`), `[REDACTED-AK]`},
	// JSON 键值形态（键带引号）：只替换值，保留引号结构；值里的转义引号不算结束。
	{regexp.MustCompile(`(?i)\b(token|password|passwd|secret)("\s*[=:]\s*)"(?:\\.|[^"\\\n])*"`), `$1$2"[REDACTED]"`},
	// JSON 字符串里的转义引号值（\"..."）：整段替换成裸占位符（JSON 字符串内合法）。
	{regexp.MustCompile(`(?i)\b(token|password|passwd|secret)(\s*[=:]\s*)\\"(?:[^"\\\n]|\\.)*\\"`), `${1}${2}[REDACTED]`},
	// = / : 后的引号值（单引号或双引号）：整个值替换。
	{regexp.MustCompile(`(?i)\b(token|password|passwd|secret)(\s*[=:]\s*)(?:"(?:\\.|[^"\\\n])*"|'(?:\\.|[^'\\\n])*')`), `${1}${2}[REDACTED]`},
	// 裸值：止于空白和 JSON/CSV 分隔符，避免吃掉后面的字段。
	{regexp.MustCompile(`(?i)\b(token|password|passwd|secret)(\s*[=:]\s*)[^\s"',}\]]+`), `${1}${2}[REDACTED]`},
	{regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}\b`), `[REDACTED-IP]`},
	{regexp.MustCompile(`(?i)\b[0-9a-f]{2}(?::[0-9a-f]{2}){5}\b`), `[REDACTED-MAC]`},
	{regexp.MustCompile(`\bS-1-5-21(?:-\d+){2,4}\b`), `[REDACTED-SID]`},
	{regexp.MustCompile(`(?i)\b[A-Z]:\\Users\\[^\\\s]+`), `[REDACTED-USERDIR]`},
}

// Redact 返回脱敏后的内容（不修改输入）。
func Redact(b []byte) []byte {
	out := append([]byte{}, b...)
	for _, r := range redactions {
		out = r.re.ReplaceAll(out, []byte(r.repl))
	}
	return out
}
