// 脱敏（spec §5.6-J）：唯一执行点是 controller 读回层，同时管住归档/stdout/agent 历史。
// 规则：IP、MAC、域名敏感面、SID、用户目录、AK/LTAI/token/password、代理凭据。
// 断言业务文本（校验通过/失败 N 项等）不在替换范围。
package archive

import (
	"bytes"
	"encoding/json"
	"regexp"
)

var redactions = []struct {
	re   *regexp.Regexp
	repl string
}{
	{regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?-----END [A-Z ]*PRIVATE KEY-----`), `[REDACTED-PRIVATE-KEY]`},
	{regexp.MustCompile(`(?i)PVEAPIToken=[^\s"'}]+`), `PVEAPIToken=[REDACTED]`}, // PVE API token 形态（止于引号/花括号，保持 JSON 完整）
	{regexp.MustCompile(`(?i)\bbearer\s+[^\s]+`), `Bearer [REDACTED]`},          // Authorization: bearer ...
	{regexp.MustCompile(`\b[A-Za-z0-9._%+-]+:[^@\s]+@`), `[REDACTED-CRED@]`},    // user:pass@host
	{regexp.MustCompile(`(?i)\b(LTAI[0-9A-Za-z]{8,}|AKIA[0-9A-Z]{12,})\b`), `[REDACTED-AK]`},
	// JSON 字符串里的转义引号值（\"..."）：整段替换成裸占位符（JSON 字符串内合法）。
	{regexp.MustCompile(`(?i)\b(token|password|passwd|secret)(\s*[=:]\s*)\\"(?:[^"\\\n]|\\.)*\\"`), `${1}${2}[REDACTED]`},
	// = / : 后的引号值（单引号或双引号）：整个值替换；首字符排除结构性标点，
	// 避免在 JSON 片段里把相邻字段的引号当成值的引号。
	{regexp.MustCompile(`(?i)\b(token|password|passwd|secret)(\s*[=:]\s*)(?:"(?:[^"\\\n,}\]:]|\\.)[^"\\\n]*"|'(?:[^'\\"\n,}\]:]|\\.)[^'\\"\n]*')`), `${1}${2}[REDACTED]`},
	// 裸值：止于空白和 CSV/JSON 分隔符；] 不算分隔符，重复脱敏才幂等。
	{regexp.MustCompile(`(?i)\b(token|password|passwd|secret)(\s*[=:]\s*)[^\s"',}]+`), `${1}${2}[REDACTED]`},
	// 文本里出现的 JSON 键值形态（键带引号）：只替换值，保留引号结构；转义引号不算结束。
	// 放在引号值规则之后：它替换出的 "..." 不会再被引号值规则当成裸引号值。
	{regexp.MustCompile(`(?i)\b(token|password|passwd|secret)("\s*[=:]\s*)"(?:\\.|[^"\\\n])*"`), `$1$2"[REDACTED]"`},
	{regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}\b`), `[REDACTED-IP]`},
	{regexp.MustCompile(`(?i)\b[0-9a-f]{2}(?::[0-9a-f]{2}){5}\b`), `[REDACTED-MAC]`},
	{regexp.MustCompile(`\bS-1-5-21(?:-\d+){2,4}\b`), `[REDACTED-SID]`},
	{regexp.MustCompile(`(?i)\b[A-Z]:\\Users\\[^\\\s]+`), `[REDACTED-USERDIR]`},
}

// sensitiveKeyRe 命中 JSON 键名里的敏感词（token/password/passwd/secret）。
var sensitiveKeyRe = regexp.MustCompile(`(?i)\b(token|password|passwd|secret)\b`)

// Redact 返回脱敏后的内容（不修改输入）。
// 合法 JSON 走结构化路径：只改字符串值（敏感键整段替换，其余值解码后按文本规则处理再编码），
// 原始排版与 JSON 结构不受影响；其他内容走文本规则。
func Redact(b []byte) []byte {
	trim := bytes.TrimSpace(b)
	if len(trim) > 0 && (trim[0] == '{' || trim[0] == '[') && json.Valid(trim) {
		if out := redactJSON(b); out != nil {
			return out
		}
	}
	return redactText(b)
}

func redactText(b []byte) []byte {
	out := append([]byte{}, b...)
	for _, r := range redactions {
		out = r.re.ReplaceAll(out, []byte(r.repl))
	}
	return out
}

// redactJSON 逐字符串 token 重写 JSON：键不动；敏感键的值整段替换；其他字符串值解码后
// 过文本规则，有变化再重新编码。JSON 不合法时返回 nil，由调用方回退文本规则。
func redactJSON(b []byte) []byte {
	if !json.Valid(b) {
		return nil
	}
	var out bytes.Buffer
	lastKey := ""
	i := 0
	for i < len(b) {
		if b[i] != '"' {
			out.WriteByte(b[i])
			i++
			continue
		}
		// 找字符串 token 的结尾（跳过转义字符）。
		j := i + 1
		for j < len(b) {
			if b[j] == '\\' {
				j += 2
				continue
			}
			if b[j] == '"' {
				break
			}
			j++
		}
		if j >= len(b) {
			return nil
		}
		raw := b[i : j+1]
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil
		}
		k := j + 1
		for k < len(b) && (b[k] == ' ' || b[k] == '\t' || b[k] == '\n' || b[k] == '\r') {
			k++
		}
		if k < len(b) && b[k] == ':' {
			lastKey = s
			out.Write(raw)
		} else if lastKey != "" && sensitiveKeyRe.MatchString(lastKey) {
			out.WriteString(`"[REDACTED]"`)
			lastKey = ""
		} else {
			lastKey = ""
			red := redactText([]byte(s))
			if bytes.Equal(red, []byte(s)) {
				out.Write(raw)
			} else {
				enc, err := json.Marshal(string(red))
				if err != nil {
					return nil
				}
				out.Write(enc)
			}
		}
		i = j + 1
	}
	return out.Bytes()
}
