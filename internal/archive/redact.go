// 脱敏（v3 §16.4：日志脱敏在 worker 读回层做，v1 规则沿用；唯一执行点同时管住归档/stdout/agent 历史）。
// 规则：IP、MAC、域名敏感面、SID、用户目录、AK/LTAI/token/password、代理凭据。
// 断言业务文本（校验通过/失败 N 项等）不在替换范围。
package archive

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"regexp"
	"strconv"
	"strings"

	"github.com/MisonL/pve-ci/internal/credential"
)

// pemRe 跨行匹配私钥块；它在分派到 JSON/逐行/文本路径之前先整段套用，
// 否则含 JSON 行的混合日志按行处理时跨行规则失效。
// 匹配体不允许含引号：真 PEM 的 base64 不含引号，跨过引号的匹配是跨 JSON 字段的伪标记；
// 正则本身排除引号，假 BEGIN 处失败后引擎会继续前进到后面的真 BEGIN。
var pemRe = regexp.MustCompile(`(?s)-----BEGIN (?:[A-Z ]*PRIVATE KEY|PGP PRIVATE KEY BLOCK)-----[^"]*?-----END (?:[A-Z ]*PRIVATE KEY|PGP PRIVATE KEY BLOCK)-----`)

// splitKeyRe 匹配「敏感键的冒号在行尾、值在下一行」的 JSON 排版（pretty-print）。
var splitKeyRe = regexp.MustCompile(`(?i)"[A-Za-z0-9_]*` + credential.SensitiveKeyPattern + `"\s*:\s*$`)

// keyLineRe 匹配「敏感键 + 冒号 + 值在同一行」：这种行本身就是键行（值已由文本规则
// 处理），不能被上一行的 pending 状态当成值替掉。
var keyLineRe = regexp.MustCompile(`(?i)^"[A-Za-z0-9_]*` + credential.SensitiveKeyPattern + `"\s*:`)

// pemBeginRe 只认私钥块的 BEGIN 行：CERTIFICATE 之类不是凭据，不能触发跨行缓冲
// （否则该行及其后续内容会绕过文本脱敏）。
var pemBeginRe = regexp.MustCompile(`-----BEGIN (?:[A-Z ]*PRIVATE KEY|PGP PRIVATE KEY BLOCK)-----`)

// redactPEM 替换真实私钥块；引号判断是双保险（pemRe 已排除含引号的匹配）。
func redactPEM(b []byte) []byte {
	return pemRe.ReplaceAllFunc(b, func(m []byte) []byte {
		if bytes.IndexByte(m, '"') >= 0 {
			return m
		}
		return []byte(`[REDACTED-PRIVATE-KEY]`)
	})
}

var redactions = []struct {
	re   *regexp.Regexp
	repl string
}{
	{regexp.MustCompile(`(?i)PVEAPIToken=[^\s"'}]+`), `PVEAPIToken=[REDACTED]`}, // PVE API token 形态（止于引号/花括号，保持 JSON 完整）
	{regexp.MustCompile(`(?i)\bbearer\s+[^\s]+`), `Bearer [REDACTED]`},          // Authorization: bearer ...
	{regexp.MustCompile(`(?i)\bauthorization\s*:\s*basic\s+[^\s]+`), `Authorization: Basic [REDACTED]`},
	{regexp.MustCompile(`(?i)\b(set-?cookie|cookie)\s*:\s*[^\r\n]+`), `${1}: [REDACTED]`},             // 会话 cookie 头
	{regexp.MustCompile(`(?i)\b(pve_ci_session|session)\s*=\s*[^\s"'},;\[\]\)]+`), `${1}=[REDACTED]`}, // 裸会话 cookie 赋值
	{regexp.MustCompile(`(?i)\btok\s*=\s*[0-9a-f]{16,}\b`), `tok=[REDACTED-TOKEN]`},                   // reap 所有权凭证
	// 常见 token 前缀（GitHub/GitLab/Slack/Stripe/DO/Google/Anthropic/JWT…）：
	// 前缀本身足以判定是凭据。词表与上传扫描器共用（internal/credential）：
	// 扫描器认的凭据，脱敏不能放过。
	{regexp.MustCompile(`(?i)\b(` + credential.TokenPrefixPattern + `)\b`), `[REDACTED-TOKEN]`},
	{regexp.MustCompile(`\b[A-Za-z0-9._%+-]+:[^@\s]+@`), `[REDACTED-CRED@]`}, // user:pass@host
	{regexp.MustCompile(`(?i)\b(LTAI[0-9A-Za-z]{8,}|AKIA[0-9A-Z]{12,})\b`), `[REDACTED-AK]`},
	// 转义引号值（\"..."，文本里出现 JSON 字符串片段时）：整段替换成裸占位符。
	{regexp.MustCompile(`(?i)\b([A-Za-z0-9_]*` + credential.SensitiveKeyPattern + `)(\s*[=:]\s*)\\"(?:[^"\\\n]|\\.)*\\"`), `${1}${2}[REDACTED]`},
	// = / : 后的引号值（单引号或双引号）：整个值替换，值里的转义与标点都算值的一部分。
	{regexp.MustCompile(`(?i)\b([A-Za-z0-9_]*` + credential.SensitiveKeyPattern + `)(\s*[=:]\s*)(?:"(?:\\.|[^"\\\n])*"|'(?:\\.|[^'\\\n])*')`), `${1}${2}[REDACTED]`},
	// URL 查询串里百分号编码的分隔符：?token%3D<value>%26x%3D1 的 = 被编码成 %3D，
	// 裸值规则（要求字面 = 或 :）不命中，这里整段值替换到下一个分隔符/空白为止。
	{regexp.MustCompile(`(?i)\b([A-Za-z0-9_]*` + credential.SensitiveKeyPattern + `)%3[Dd][^&"'\s,]+`), `${1}%3D[REDACTED]`},
	// 裸值：止于空白和 CSV/JSON 分隔符；] 不算分隔符，重复脱敏才幂等。
	{regexp.MustCompile(`(?i)\b([A-Za-z0-9_]*` + credential.SensitiveKeyPattern + `)(\s*[=:]\s*)[^\s"',}]+`), `${1}${2}[REDACTED]`},
	// 文本里出现的 JSON 键值形态（键带引号）：只替换值，保留引号结构；转义引号不算结束。
	// 放在引号值规则之后：它替换出的 "..." 不会再被引号值规则当成裸引号值。
	{regexp.MustCompile(`(?i)\b([A-Za-z0-9_]*` + credential.SensitiveKeyPattern + `)("\s*[=:]\s*)"(?:\\.|[^"\\\n])*"`), `$1$2"[REDACTED]"`},
	{regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}\b`), `[REDACTED-IP]`},
	{regexp.MustCompile(`(?i)\b[0-9a-f]{2}(?::[0-9a-f]{2}){5}\b`), `[REDACTED-MAC]`},
	{regexp.MustCompile(`\bS-1-5-21(?:-\d+){2,4}\b`), `[REDACTED-SID]`},
	{regexp.MustCompile(`(?i)\b[A-Z]:\\Users\\[^\\\s]+`), `[REDACTED-USERDIR]`},
	{regexp.MustCompile(`(?i)/(?:Users|home)/[^\s"'},;\]\)]+`), `[REDACTED-USERDIR]`},
	{regexp.MustCompile(`(?i)\b(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+(?:internal|local|lan|corp|home|test|intranet|private|invalid)\b`), `[REDACTED-HOST]`},
}

var ipv6CandidateRe = regexp.MustCompile(`[0-9A-Fa-f:.]{2,}`)

// sensitiveKeyRe 命中以敏感词结尾的 JSON 键名（token/password/passwd/secret，含 access_token、apiToken、client_secret），
// 不误伤 tokens/token_count/secretary 这类非密钥字段。
var sensitiveKeyRe = regexp.MustCompile(`(?i)` + credential.SensitiveKeyPattern + `$`)

// Redact 返回脱敏后的内容（不修改输入）。
//   - 整份是合法 JSON（对象/数组/字符串）：结构化重写，只改字符串值/键，原始排版保留；
//   - 多行内容：逐行处理，单行是合法 JSON 就结构化重写，其余行走文本规则（JSONL 不会跨行误伤）；
//   - 其余：文本规则。
func Redact(b []byte) []byte {
	b = redactPEM(b)
	if out, ok := redactWholeJSON(b); ok {
		return out
	}
	if bytes.IndexByte(b, '\n') >= 0 && hasJSONLine(b) {
		return redactLines(b)
	}
	return redactText(b)
}

// hasJSONLine 判断多行内容里是否有单行就是合法 JSON（JSONL/混合日志）。
// 没有的话（普通文本、多行 PEM 等）整段走文本规则，跨行规则才能生效。
func hasJSONLine(b []byte) bool {
	for _, line := range bytes.Split(b, []byte("\n")) {
		trim := bytes.TrimSpace(line)
		if len(trim) > 0 && (trim[0] == '{' || trim[0] == '[' || trim[0] == '"') && json.Valid(trim) {
			return true
		}
	}
	return false
}

// reUPID 与 pvetransport 的 UPID 形态同口径（节点:任务号:私有ID:起始时间:类型:PID:用户@realm）。
// UPID 尾部的 `root@pam` 是 PVE 固定的认证 realm 写法，不是凭据；先摘出来占位，
// 免得被 user:pass@host 规则吃掉——`taskSettled` 证明与销毁收敛都按 UPID 对账。
var reUPID = regexp.MustCompile(`UPID:[A-Za-z0-9._@%+-]+(?::[A-Za-z0-9._@%+-]*){3,8}:?`)

// upidPlaceholder 用控制字符包住序号：其余规则的字符类都不会匹配 /，
// 占位符本身也不会被当成 IP/MAC/token 命中。
func protectUPIDs(b []byte) ([]byte, []string) {
	var saved []string
	return reUPID.ReplaceAllFunc(b, func(m []byte) []byte {
		saved = append(saved, string(m))
		return []byte("\x01pve-ci-upid-" + strconv.Itoa(len(saved)-1) + "\x02")
	}), saved
}

func restoreUPIDs(b []byte, saved []string) []byte {
	if len(saved) == 0 {
		return b
	}
	return regexp.MustCompile(`\x01pve-ci-upid-(\d+)\x02`).ReplaceAllFunc(b, func(m []byte) []byte {
		digits := m[len("\x01pve-ci-upid-") : len(m)-1]
		i, err := strconv.Atoi(string(digits))
		if err != nil || i < 0 || i >= len(saved) {
			return m
		}
		return []byte(saved[i])
	})
}

func redactText(b []byte) []byte {
	out := redactPEM(append([]byte{}, b...))
	out, saved := protectUPIDs(out)
	for _, r := range redactions {
		out = r.re.ReplaceAll(out, []byte(r.repl))
	}
	out = redactIPv6(out)
	return restoreUPIDs(out, saved)
}

func redactIPv6(b []byte) []byte {
	return ipv6CandidateRe.ReplaceAllFunc(b, func(candidate []byte) []byte {
		if bytes.Count(candidate, []byte(":")) < 2 {
			return candidate
		}
		ip := net.ParseIP(string(candidate))
		if ip == nil {
			return candidate
		}
		return []byte(`[REDACTED-IPV6]`)
	})
}

func isJSONSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

// redactWholeJSON 整份是合法 JSON 时结构化脱敏，保留外层空白。
func redactWholeJSON(b []byte) ([]byte, bool) {
	lead := 0
	for lead < len(b) && isJSONSpace(b[lead]) {
		lead++
	}
	trail := len(b)
	for trail > lead && isJSONSpace(b[trail-1]) {
		trail--
	}
	trim := b[lead:trail]
	if len(trim) == 0 || (trim[0] != '{' && trim[0] != '[' && trim[0] != '"') || !json.Valid(trim) {
		return nil, false
	}
	out := redactJSONValue(trim)
	if out == nil {
		return nil, false
	}
	if lead == 0 && trail == len(b) {
		return out, true
	}
	res := make([]byte, 0, lead+len(out)+len(b)-trail)
	res = append(res, b[:lead]...)
	res = append(res, out...)
	res = append(res, b[trail:]...)
	return res, true
}

// redactLines 逐行脱敏：单行是合法 JSON 就结构化重写，其余行走文本规则。
func redactLines(b []byte) []byte {
	var out bytes.Buffer
	start := 0
	for start < len(b) {
		nl := bytes.IndexByte(b[start:], '\n')
		end := len(b)
		if nl >= 0 {
			end = start + nl
		}
		out.Write(redactLine(b[start:end]))
		if nl >= 0 {
			out.WriteByte('\n')
		}
		start = end + 1
	}
	return out.Bytes()
}

func redactLine(line []byte) []byte {
	lead := 0
	for lead < len(line) && (line[lead] == ' ' || line[lead] == '\t' || line[lead] == '\r') {
		lead++
	}
	trail := len(line)
	for trail > lead && (line[trail-1] == ' ' || line[trail-1] == '\t' || line[trail-1] == '\r') {
		trail--
	}
	trim := line[lead:trail]
	if len(trim) > 0 && (trim[0] == '{' || trim[0] == '[' || trim[0] == '"') && json.Valid(trim) {
		if out := redactJSONValue(trim); out != nil {
			res := make([]byte, 0, len(line))
			res = append(res, line[:lead]...)
			res = append(res, out...)
			res = append(res, line[trail:]...)
			return res
		}
	}
	return redactText(line)
}

// ---------- 结构化 JSON 重写 ----------

type jsonRewriter struct {
	b     []byte
	i     int
	depth int
	out   bytes.Buffer
}

const maxJSONDepth = 8

// redactJSONValue 对一段合法 JSON 值做结构化脱敏；失败返回 nil。
func redactJSONValue(b []byte) []byte {
	return redactJSONValueDepth(b, 0)
}

func redactJSONValueDepth(b []byte, depth int) []byte {
	r := &jsonRewriter{b: b, depth: depth}
	r.copyWS()
	if !r.value(false) {
		return nil
	}
	r.copyWS()
	if r.i != len(r.b) {
		return nil
	}
	return r.out.Bytes()
}

func (r *jsonRewriter) copyWS() {
	for r.i < len(r.b) && isJSONSpace(r.b[r.i]) {
		r.out.WriteByte(r.b[r.i])
		r.i++
	}
}

func (r *jsonRewriter) skipWS() {
	for r.i < len(r.b) && isJSONSpace(r.b[r.i]) {
		r.i++
	}
}

// stringToken 读取一个 JSON 字符串 token（含引号），返回原始字节；失败返回 nil。
func (r *jsonRewriter) stringToken() []byte {
	if r.i >= len(r.b) || r.b[r.i] != '"' {
		return nil
	}
	start := r.i
	r.i++
	for r.i < len(r.b) {
		switch r.b[r.i] {
		case '\\':
			r.i += 2
		case '"':
			r.i++
			return r.b[start:r.i]
		default:
			r.i++
		}
	}
	return nil
}

// skipValue 跳过一个 JSON 值（不输出），用于敏感键整段替换。
func (r *jsonRewriter) skipValue() bool {
	r.skipWS()
	if r.i >= len(r.b) {
		return false
	}
	switch r.b[r.i] {
	case '"':
		return r.stringToken() != nil
	case '{':
		r.i++
		r.skipWS()
		if r.i < len(r.b) && r.b[r.i] == '}' {
			r.i++
			return true
		}
		for {
			r.skipWS()
			if r.stringToken() == nil {
				return false
			}
			r.skipWS()
			if r.i >= len(r.b) || r.b[r.i] != ':' {
				return false
			}
			r.i++
			if !r.skipValue() {
				return false
			}
			r.skipWS()
			if r.i >= len(r.b) {
				return false
			}
			if r.b[r.i] == ',' {
				r.i++
				continue
			}
			if r.b[r.i] == '}' {
				r.i++
				return true
			}
			return false
		}
	case '[':
		r.i++
		r.skipWS()
		if r.i < len(r.b) && r.b[r.i] == ']' {
			r.i++
			return true
		}
		for {
			if !r.skipValue() {
				return false
			}
			r.skipWS()
			if r.i >= len(r.b) {
				return false
			}
			if r.b[r.i] == ',' {
				r.i++
				continue
			}
			if r.b[r.i] == ']' {
				r.i++
				return true
			}
			return false
		}
	default:
		start := r.i
		for r.i < len(r.b) {
			c := r.b[r.i]
			if c == ',' || c == '}' || c == ']' || isJSONSpace(c) {
				break
			}
			r.i++
		}
		return r.i > start
	}
}

// value 解析并输出一个 JSON 值；sensitive 为 true 时整个值（字符串/数组/对象）替换为 "[REDACTED]"。
func (r *jsonRewriter) value(sensitive bool) bool {
	r.copyWS()
	if r.i >= len(r.b) {
		return false
	}
	if sensitive {
		if !r.skipValue() {
			return false
		}
		r.out.WriteString(`"[REDACTED]"`)
		return true
	}
	switch r.b[r.i] {
	case '{':
		r.i++
		r.out.WriteByte('{')
		r.copyWS()
		if r.i < len(r.b) && r.b[r.i] == '}' {
			r.i++
			r.out.WriteByte('}')
			return true
		}
		for {
			r.copyWS()
			raw := r.stringToken()
			if raw == nil {
				return false
			}
			var key string
			if err := json.Unmarshal(raw, &key); err != nil {
				return false
			}
			// 键本身也走文本规则（IP/MAC/SID/用户目录等）。
			redKey := redactText([]byte(key))
			if !bytes.Equal(redKey, []byte(key)) {
				enc, _ := json.Marshal(string(redKey))
				r.out.Write(enc)
			} else {
				r.out.Write(raw)
			}
			r.copyWS()
			if r.i >= len(r.b) || r.b[r.i] != ':' {
				return false
			}
			r.out.WriteByte(':')
			r.i++
			if !r.value(sensitiveKeyRe.MatchString(key)) {
				return false
			}
			r.copyWS()
			if r.i >= len(r.b) {
				return false
			}
			if r.b[r.i] == ',' {
				r.out.WriteByte(',')
				r.i++
				continue
			}
			if r.b[r.i] == '}' {
				r.i++
				r.out.WriteByte('}')
				return true
			}
			return false
		}
	case '[':
		r.i++
		r.out.WriteByte('[')
		r.copyWS()
		if r.i < len(r.b) && r.b[r.i] == ']' {
			r.i++
			r.out.WriteByte(']')
			return true
		}
		for {
			if !r.value(false) {
				return false
			}
			r.copyWS()
			if r.i >= len(r.b) {
				return false
			}
			if r.b[r.i] == ',' {
				r.out.WriteByte(',')
				r.i++
				continue
			}
			if r.b[r.i] == ']' {
				r.i++
				r.out.WriteByte(']')
				return true
			}
			return false
		}
	case '"':
		raw := r.stringToken()
		if raw == nil {
			return false
		}
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return false
		}
		red := r.redactStringValue(s)
		if red == s {
			r.out.Write(raw)
		} else {
			enc, _ := json.Marshal(red)
			r.out.Write(enc)
		}
		return true
	default:
		start := r.i
		for r.i < len(r.b) {
			c := r.b[r.i]
			if c == ',' || c == '}' || c == ']' || isJSONSpace(c) {
				break
			}
			r.i++
		}
		if r.i == start {
			return false
		}
		r.out.Write(r.b[start:r.i])
		return true
	}
}

// redactStringValue 处理 JSON 字符串值：内容本身是合法 JSON（对象/数组/字符串）时递归结构化脱敏，
// 否则走文本规则。深度有上限，避免病态嵌套。
func (r *jsonRewriter) redactStringValue(s string) string {
	// 解码后的字符串里才看得到真实的换行，PEM 块在这里脱敏（同样带引号守卫）。
	s = string(redactPEM([]byte(s)))
	trim := strings.TrimSpace(s)
	if r.depth < maxJSONDepth && len(trim) > 0 && (trim[0] == '{' || trim[0] == '[' || trim[0] == '"') && json.Valid([]byte(trim)) {
		if out := redactJSONValueDepth([]byte(s), r.depth+1); out != nil {
			return string(out)
		}
	}
	return string(redactText([]byte(s)))
}

// RedactingWriter 把每次 Write 的内容先脱敏再转发给 w：给无法自行脱敏的出口用
// （net/http 的 ErrorLog、runner 的 verdict 输出、gc 循环日志等）。
type RedactingWriter struct{ w io.Writer }

// NewRedactingWriter 包装 w 为统一脱敏出口；w 为 nil 时丢弃输出。
func NewRedactingWriter(w io.Writer) *RedactingWriter { return &RedactingWriter{w: w} }

func (r *RedactingWriter) Write(p []byte) (int, error) {
	if r == nil || r.w == nil {
		return len(p), nil
	}
	if _, err := r.w.Write(Redact(p)); err != nil {
		return 0, err
	}
	return len(p), nil
}

// StreamRedact 把 r 的内容按行脱敏后写到 w，内存占用与行长度成正比：
// 供日志/归档出口服务大文件（最大 500MiB）时用，避免整份读进内存。
// 语义与 redactLines 对齐（单行合法 JSON 结构化重写、其余走文本规则），
// 跨行 PEM 私钥块整体缓冲替换；BEGIN 后找不到 END 的缓冲上限为 pemBlockCap。
func StreamRedact(w io.Writer, r io.Reader) error {
	const pemBlockCap = 1 << 20
	br := bufio.NewReaderSize(r, 64<<10)
	var pend []byte // 未闭合的 PEM 块缓冲
	inPEM := false
	pendingSensitiveValue := false // 上一行是「敏感键 + 冒号」，本行的字符串值要整段替换
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			hasNL := line[len(line)-1] == '\n'
			body := line
			if hasNL {
				body = line[:len(line)-1]
			}
			if inPEM || pemBeginRe.Match(body) {
				// PEM 缓冲与 split-key 状态互斥：块内行不是普通值。
				pendingSensitiveValue = false
				pend = append(pend, body...)
				if hasNL {
					pend = append(pend, '\n')
				}
				if bytes.Contains(pend, []byte("-----END ")) || len(pend) > pemBlockCap {
					// 走完整文本规则（PEM 替换 + IP/token/键值等）：未闭合的 BEGIN
					// 不能把它后面的内容一起豁免掉。
					if _, werr := w.Write(redactText(pend)); werr != nil {
						return werr
					}
					pend = pend[:0]
					inPEM = false
				} else {
					inPEM = true
				}
			} else {
				out := redactLine(body)
				if pendingSensitiveValue {
					// 结构化 Redact 会替换这里的值；逐行路径没有 JSON 结构，靠上一行的
					// 「敏感键:」提示把下一行的值整段替换。键行（另一个敏感键）不消费该状态。
					var consumed bool
					out, consumed = redactSplitValue(out)
					pendingSensitiveValue = !consumed
				}
				if splitKeyRe.Match(bytes.TrimRight(out, " \t\r")) {
					pendingSensitiveValue = true
				}
				if _, werr := w.Write(out); werr != nil {
					return werr
				}
				if hasNL {
					if _, werr := w.Write([]byte{'\n'}); werr != nil {
						return werr
					}
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return err
		}
	}
	if len(pend) > 0 {
		if _, werr := w.Write(redactText(pend)); werr != nil {
			return werr
		}
	}
	return nil
}

// isPunctOnly 判断一行是否只有结构标点（} ] , : 与空白）。
func isPunctOnly(b []byte) bool {
	for _, c := range b {
		switch c {
		case '}', ']', ',', ':', ' ', '\t', '\r':
		default:
			return false
		}
	}
	return true
}

// redactSplitValue 把一行作为「上一行敏感键的值」处理：
//   - 整行是另一个键行（敏感键 + 冒号）→ 不消费，留给它的下一行；
//   - 行首（跳过缩进）是字符串 → 只替换这一个字符串字面量（处理转义引号），
//     同一行后面的其他字段原样保留；
//   - 其余（数字/对象/true 等）→ 把该值段整体替换成 "[REDACTED]"。
//
// 返回 consumed=false 表示这一行不是值（调用方保留 pending 状态）。
func redactSplitValue(line []byte) ([]byte, bool) {
	trimmed := bytes.TrimSpace(line)
	// 空行/纯括号：不是值（键下面没有值的残缺 JSON），原样保留并结束 pending，
	// 否则会把结构行替换成 "[REDACTED]" 打坏输出。
	if len(trimmed) == 0 || isPunctOnly(trimmed) {
		return line, true
	}
	if keyLineRe.Match(trimmed) {
		return line, false
	}
	lead := 0
	for lead < len(line) && (line[lead] == ' ' || line[lead] == '\t' || line[lead] == '\r') {
		lead++
	}
	rest := line[lead:]
	if len(rest) > 0 && rest[0] == '"' {
		end := -1
		escaped := false
		for i := 1; i < len(rest); i++ {
			c := rest[i]
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				end = i
				break
			}
		}
		if end < 0 {
			// 引号未闭合（日志被截断）：从行首引号到行尾整体替换，别把残值原样透出。
			out := make([]byte, 0, lead+len(`"[REDACTED]"`))
			out = append(out, line[:lead]...)
			out = append(out, []byte(`"[REDACTED]"`)...)
			return out, true
		}
		out := make([]byte, 0, len(line))
		out = append(out, line[:lead]...)
		out = append(out, []byte(`"[REDACTED]"`)...)
		out = append(out, rest[end+1:]...)
		return out, true
	}
	// 非字符串值：保留行尾逗号/空白，其余值段替换。
	valueEnd := len(rest)
	for valueEnd > 0 && (rest[valueEnd-1] == ' ' || rest[valueEnd-1] == '\t' || rest[valueEnd-1] == '\r') {
		valueEnd--
	}
	if valueEnd > 0 && rest[valueEnd-1] == ',' {
		valueEnd--
	}
	tail := rest[valueEnd:]
	out := make([]byte, 0, len(line))
	out = append(out, line[:lead]...)
	out = append(out, []byte(`"[REDACTED]"`)...)
	out = append(out, tail...)
	return out, true
}
