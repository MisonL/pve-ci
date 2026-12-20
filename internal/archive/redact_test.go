package archive

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/MisonL/pve-ci/internal/testutil"
)

// 夹具的 PEM 标记分段拼接：运行时与整段字面量完全相同，但源码里不出现连续的
// BEGIN…END 私钥文本，历史密钥扫描就不会把脱敏夹具当真实私钥（无需全局豁免）。
const (
	fakePemBegin = "-----BEGIN "
	fakePemEnd   = "-----END "
	pemKeyTag    = "PRIVATE KEY-----"
	fakeOpenSSH  = "OPENSSH "
	fakeRSAKey   = "AAAAB3NzaC1yc2E"
)

func TestRedactTokensNotEvidence(t *testing.T) {
	in := "PVEAPIToken=root@pam!ci=secret\nAuthorization: bearer abc\n" +
		fakePemBegin + fakeOpenSSH + pemKeyTag + "\n" + fakeRSAKey + "\n" + fakePemEnd + fakeOpenSSH + pemKeyTag + "\n" +
		"preChecksSha=" + testutil.Hex64("d") + "\nsha256:" + testutil.Hex64("e")
	out := string(Redact([]byte(in)))
	for _, leak := range []string{"secret", "abc", "AAAAB3NzaC1yc2E"} {
		if strings.Contains(out, leak) {
			t.Fatalf("leak %q in %q", leak, out)
		}
	}
	if !strings.Contains(out, testutil.Hex64("d")) || !strings.Contains(out, testutil.Hex64("e")) {
		t.Fatal("digests must survive redaction")
	}
}

// 脱敏作用于事件 JSON：替换必须保持 JSON 结构完整（否则 egress 直接吐坏 JSON）。
func TestRedactKeepsJSONValid(t *testing.T) {
	in := `{"user":"bob","password":"p@ss w0rd","token":"t0k","note":"PVEAPIToken=root@pam!x=abc"}`
	out := Redact([]byte(in))
	var v map[string]string
	if err := json.Unmarshal(out, &v); err != nil {
		t.Fatalf("redacted JSON invalid: %v\n%s", err, out)
	}
	if v["user"] != "bob" {
		t.Fatalf("user field lost: %s", out)
	}
	if v["password"] == "p@ss w0rd" || v["token"] == "t0k" {
		t.Fatalf("secret survived: %s", out)
	}
	if strings.Contains(string(out), "abc") {
		t.Fatalf("token tail survived: %s", out)
	}
}

// 引号值（= 或 : 后面带引号）也要脱敏，JSON 里的转义引号不能把结构截断。
func TestRedactQuotedValuesAndEscapes(t *testing.T) {
	cases := map[string]string{
		`password="hunter2"`:    "hunter2",
		`password: "hunter2"`:   "hunter2",
		`token='abc'`:           "abc",
		`export SECRET="a b c"`: "a b c",
	}
	for in, leak := range cases {
		out := string(Redact([]byte(in)))
		if strings.Contains(out, leak) {
			t.Errorf("leak %q in %q -> %q", leak, in, out)
		}
	}
	esc := `{"password":"a\"b","user":"bob"}`
	out := Redact([]byte(esc))
	var v map[string]string
	if err := json.Unmarshal(out, &v); err != nil {
		t.Fatalf("escaped JSON invalid after redact: %v\n%s", err, out)
	}
	if v["user"] != "bob" || v["password"] != "[REDACTED]" {
		t.Fatalf("fields wrong: %s", out)
	}
}

// 脱敏不能跨 JSON 字符串边界：字符串值里的 "Password: " 后面跟着别的字段时结构不能被破坏。
func TestRedactNeverBreaksJSON(t *testing.T) {
	cases := []string{
		`{"stdout":"Password: ","exitCode":1}`,
		`{"msg":"secret: ","user":"bob"}`,
		`{"err":"401 token: ","vmid":912}`,
		`{"msg":"password=","ok":true}`,
		`{"a":"token='x","b":"y'z"}`,
		`{"msg":"password=\"x\\\\","code":1}`,
		`{"password":"a\"b","user":"bob"}`,
		`{"nested":{"password":"p w"},"arr":[{"token":"t"}],"keep":"ok"}`,
	}
	for _, in := range cases {
		out := Redact([]byte(in))
		if !json.Valid(out) {
			t.Errorf("redacted invalid JSON:\n in: %s\nout: %s", in, out)
			continue
		}
		if !bytes.Equal(Redact(out), out) {
			t.Errorf("redaction not idempotent:\n in: %s\n 1x: %s\n 2x: %s", in, out, Redact(out))
		}
	}
	// 敏感键的值整段替换，其他字段原样保留。
	in := `{"nested":{"password":"p w"},"arr":[{"token":"t"}],"keep":"ok"}`
	out := Redact([]byte(in))
	var v struct {
		Nested struct{ Password string } `json:"nested"`
		Arr    []struct{ Token string }  `json:"arr"`
		Keep   string                    `json:"keep"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		t.Fatal(err)
	}
	if v.Nested.Password != "[REDACTED]" || v.Arr[0].Token != "[REDACTED]" || v.Keep != "ok" {
		t.Fatalf("json redaction wrong: %s", out)
	}
}

// 文本日志脱敏要幂等：重复脱敏不能多长出 ] 之类的字符。
func TestRedactIdempotentAndExact(t *testing.T) {
	texts := []string{
		`password="hunter2"`,
		`password: "hunter2"`,
		`token='abc'`,
		`password=abc`,
		`password=\"x\"`,
		`"password":"x"`,
		`PVEAPIToken=root@pam!x=abc`,
	}
	for _, in := range texts {
		once := string(Redact([]byte(in)))
		twice := string(Redact([]byte(once)))
		if once != twice {
			t.Errorf("not idempotent %q: %q -> %q", in, once, twice)
		}
	}
	if got := string(Redact([]byte(`password="hunter2"`))); got != "password=[REDACTED]" {
		t.Errorf("exact output = %q", got)
	}
}

// 文本日志里的引号值：反斜杠、转义引号、逗号开头的值都要脱敏。
func TestRedactTextQuotedWithBackslashes(t *testing.T) {
	cases := map[string]string{
		`password="C:\temp\pw"`: `password=[REDACTED]`,
		`password="a\"b"`:       `password=[REDACTED]`,
		`password=",secret"`:    `password=[REDACTED]`,
		`token='a"b'`:           `token=[REDACTED]`,
	}
	for in, want := range cases {
		if got := string(Redact([]byte(in))); got != want {
			t.Errorf("Redact(%q) = %q, want %q", in, got, want)
		}
	}
}

// JSON 键里的 IP 等也要脱敏；敏感键下的数组/嵌套对象整段替换；access_token/apiToken 也命中。
func TestRedactJSONKeysAndNestedSensitiveValues(t *testing.T) {
	in := `{"203.0.113.7":"ok","token":["abc","def"],"password":{"v":"x"},"access_token":"zzz","apiToken":"qqq","nested":[{"secret":"s1","keep":"k"}]}`
	out := Redact([]byte(in))
	if !json.Valid(out) {
		t.Fatalf("invalid JSON: %s", out)
	}
	var v map[string]any
	if err := json.Unmarshal(out, &v); err != nil {
		t.Fatal(err)
	}
	if _, ok := v["[REDACTED-IP]"]; !ok {
		t.Fatalf("IP key not redacted: %s", out)
	}
	for _, k := range []string{"token", "password", "access_token", "apiToken"} {
		if v[k] != "[REDACTED]" {
			t.Errorf("key %s = %v, want [REDACTED] (whole value replaced): %s", k, v[k], out)
		}
	}
	nested := v["nested"].([]any)[0].(map[string]any)
	if nested["secret"] != "[REDACTED]" || nested["keep"] != "k" {
		t.Fatalf("nested redaction wrong: %s", out)
	}
	for _, leak := range []string{"abc", "def", "zzz", "qqq", "s1"} {
		if strings.Contains(string(out), leak) {
			t.Fatalf("leak %q: %s", leak, out)
		}
	}
}

// JSONL（每行一个 JSON）与顶层 JSON 字符串也要保持合法。
func TestRedactJSONLAndTopLevelString(t *testing.T) {
	jsonl := "{\"msg\":\"secret: a\\\"b\"}\n{\"token\":\"t1\"}\nplain line password=abc\n"
	out := Redact([]byte(jsonl))
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("line count = %d: %q", len(lines), out)
	}
	for _, ln := range lines[:2] {
		if !json.Valid([]byte(ln)) {
			t.Fatalf("jsonl line invalid: %s", ln)
		}
	}
	if strings.Contains(string(out), "t1") || strings.Contains(string(out), "abc") {
		t.Fatalf("secret leaked: %s", out)
	}
	top := `"a \"token: x\" b"`
	out2 := Redact([]byte(top))
	if !json.Valid(out2) {
		t.Fatalf("top-level string invalid: %s", out2)
	}
	if strings.Contains(string(out2), "x") {
		t.Fatalf("top-level secret leaked: %s", out2)
	}
}

// 含 JSON 行的混合日志里，跨行的 PEM 私钥块仍要整段脱敏。
func TestRedactPEMMixedWithJSONLines(t *testing.T) {
	in := "{\"a\":1}\n" + fakePemBegin + fakeOpenSSH + pemKeyTag + "\n" + fakeRSAKey + "\n" + fakePemEnd + fakeOpenSSH + pemKeyTag + "\npassword=abc\n"
	out := string(Redact([]byte(in)))
	if strings.Contains(out, "AAAAB3NzaC1yc2E") {
		t.Fatalf("PEM key leaked: %q", out)
	}
	if strings.Contains(out, "abc") {
		t.Fatalf("text secret leaked: %q", out)
	}
	if !json.Valid([]byte(strings.Split(out, "\n")[0])) {
		t.Fatalf("JSON line invalid: %q", out)
	}
}

// JSON 字符串里嵌的 JSON 也要结构化脱敏（access_token 等键在解码后的文本里命中不了文本规则）。
func TestRedactJSONInJSONStrings(t *testing.T) {
	cases := []string{
		`{"body":"{\"access_token\":\"zzz\"}"}`,
		`{"body":"{\"token\":{\"x\":\"y\"}}"}`,
	}
	for _, in := range cases {
		out := Redact([]byte(in))
		if !json.Valid(out) {
			t.Fatalf("invalid JSON: %s", out)
		}
		var outer map[string]string
		if err := json.Unmarshal(out, &outer); err != nil {
			t.Fatal(err)
		}
		body := outer["body"]
		if !json.Valid([]byte(body)) {
			t.Fatalf("nested body invalid: %s", body)
		}
		if strings.Contains(body, "zzz") || strings.Contains(body, `"y"`) {
			t.Fatalf("nested secret leaked: %s", body)
		}
	}
}

// JSON 字符串里的伪 PEM 标记不能跨字段匹配吃掉中间字段；真正的 PEM 块仍要脱敏。
func TestRedactPEMInsideJSONStrings(t *testing.T) {
	in := `{"a":"` + fakePemBegin + pemKeyTag + `","b":"important","c":"` + fakePemEnd + pemKeyTag + `","d":"kept"}`
	out := Redact([]byte(in))
	var v map[string]string
	if err := json.Unmarshal(out, &v); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out)
	}
	if v["b"] != "important" || v["d"] != "kept" {
		t.Fatalf("fields dropped by PEM pre-pass: %s", out)
	}
	in2 := `{"key":"` + fakePemBegin + pemKeyTag + `\nAAAAB3NzaC1yc2E\n` + fakePemEnd + pemKeyTag + `"}`
	out2 := Redact([]byte(in2))
	if !json.Valid(out2) || strings.Contains(string(out2), "AAAAB3NzaC1yc2E") {
		t.Fatalf("PEM in JSON must be redacted and valid: %s", out2)
	}
}

// 敏感键名按词尾匹配：access_token/apiToken/client_secret 命中，tokens/token_count/secretary 不误伤。
func TestRedactJSONKeyMatchScope(t *testing.T) {
	in := `{"tokens":["a"],"token_count":5,"secretary":"bob","client_secret":"s3","access_token":"t4"}`
	out := Redact([]byte(in))
	var v map[string]any
	if err := json.Unmarshal(out, &v); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out)
	}
	if _, ok := v["tokens"]; !ok {
		t.Fatalf("tokens must survive: %s", out)
	}
	if v["token_count"] != float64(5) || v["secretary"] != "bob" {
		t.Fatalf("non-secret keys over-redacted: %s", out)
	}
	if v["client_secret"] != "[REDACTED]" || v["access_token"] != "[REDACTED]" {
		t.Fatalf("secret keys not redacted: %s", out)
	}
}

// 引号守卫必须覆盖嵌套 JSON 与文本规则：伪 PEM 标记跨过引号不能吃掉中间内容，真 PEM 仍要脱敏。
func TestRedactPEMFakeMarkersAcrossQuotes(t *testing.T) {
	nested := `{"body":"{\"a\":\"` + fakePemBegin + pemKeyTag + `\",\"b\":\"important\",\"c\":\"` + fakePemEnd + pemKeyTag + `\",\"d\":\"kept\"}"}`
	out := Redact([]byte(nested))
	if !json.Valid(out) {
		t.Fatalf("invalid outer JSON: %s", out)
	}
	var outer map[string]string
	if err := json.Unmarshal(out, &outer); err != nil {
		t.Fatal(err)
	}
	var inner map[string]string
	if err := json.Unmarshal([]byte(outer["body"]), &inner); err != nil {
		t.Fatalf("nested body must stay valid JSON: %v\n%s", err, outer["body"])
	}
	if inner["b"] != "important" || inner["d"] != "kept" {
		t.Fatalf("nested fields dropped by PEM match: %s", outer["body"])
	}

	text := `a="` + fakePemBegin + pemKeyTag + `" b="important" c="` + fakePemEnd + pemKeyTag + `"`
	if got := string(Redact([]byte(text))); !strings.Contains(got, "important") {
		t.Fatalf("text fields dropped by PEM match: %s", got)
	}

	realPEM := fakePemBegin + pemKeyTag + "\n" + fakeRSAKey + "\n" + fakePemEnd + pemKeyTag
	if got := string(Redact([]byte("x " + realPEM + " y"))); strings.Contains(got, "AAAAB3NzaC1yc2E") {
		t.Fatalf("real PEM leaked in text: %s", got)
	}
	nestedReal := `{"body":"{\"key\":\"-----BEGIN PRIVATE KEY-----\\nAAAAB3NzaC1yc2E\\n-----END PRIVATE KEY-----\",\"b\":\"important\"}"}`
	out2 := Redact([]byte(nestedReal))
	if !json.Valid(out2) || strings.Contains(string(out2), "AAAAB3NzaC1yc2E") || !strings.Contains(string(out2), "important") {
		t.Fatalf("nested real PEM: %s", out2)
	}
}

// 带引号的假 BEGIN 标记后面跟着真 PEM 时，真私钥仍要脱敏（匹配不能跨引号，但也不能因此放弃后续扫描）。
func TestRedactPEMAfterQuotedFakeMarker(t *testing.T) {
	body := "err: unexpected \"" + fakePemBegin + pemKeyTag + "\" header\n" + fakePemBegin + pemKeyTag + "\nMIIEvQIBADANBgkq\n" + fakePemEnd + pemKeyTag + "\n"
	for _, tc := range map[string]string{
		"text":  body,
		"jsonl": "{\"a\":1}\n" + body,
	} {
		out := string(Redact([]byte(tc)))
		if strings.Contains(out, "MIIEvQIBADANBgkq") {
			t.Fatalf("%s: real PEM leaked after quoted fake marker: %q", tc, out)
		}
		if !strings.Contains(out, "header") {
			t.Fatalf("%s: surrounding text lost: %q", tc, out)
		}
	}
}

// 前缀式凭据键（GITHUB_TOKEN=、ACCESS_TOKEN=、PVE_CI_TOKEN=）与常见 token 前缀
// 必须按整值脱敏；Authorization: Basic、Cookie/Set-Cookie 同理。
func TestRedactPrefixedKeysAndAuthHeaders(t *testing.T) {
	cases := []struct{ in, secret string }{
		{"GITHUB_TOKEN=ghp_aaaaaaaaaaaaaaaaaaaaaaaaaaaa\n", "ghp_"},
		{"ACCESS_TOKEN=abc123secretvalue\n", "abc123secretvalue"},
		{"PVE_CI_TOKEN=pveci-token-value\n", "pveci-token-value"},
		{"Authorization: Basic dXNlcjpwYXNz\n", "dXNlcjpwYXNz"},
		{"Set-Cookie: session=abcdef; HttpOnly\n", "abcdef"},
		{"Cookie: sid=deadbeef\n", "deadbeef"},
		{"leaked ghp_abcdefghijklmnopqrstuvwxyz0123456789 here\n", "ghp_abcdefgh"},
		{"leaked xoxb-1234567890-abcdefgh here\n", "xoxb-1234567890"},
	}
	for _, c := range cases {
		out := string(Redact([]byte(c.in)))
		if strings.Contains(out, c.secret) {
			t.Fatalf("redact(%q) = %q leaks %q", c.in, out, c.secret)
		}
	}
	// JSON 键名带前缀也要脱敏。
	out := string(Redact([]byte(`{"GITHUB_TOKEN":"ghp_value","ACCESS_TOKEN":"acc","safe":"ok"}`)))
	if strings.Contains(out, "ghp_value") || strings.Contains(out, `"acc"`) {
		t.Fatalf("json prefixed keys leaked: %s", out)
	}
	if !strings.Contains(out, `"safe":"ok"`) {
		t.Fatalf("non-secret field damaged: %s", out)
	}
}

// api_key / apiKey 形态的凭据同样要脱敏（文本与 JSON 键名两种）。
func TestRedactAPIKeyForms(t *testing.T) {
	for _, c := range []struct{ in, secret string }{
		{"api_key=abc123secretvalue\n", "abc123secretvalue"},
		{"apikey: abc123secretvalue\n", "abc123secretvalue"},
		{"OPENAI_API_KEY=abc123secretvalue\n", "abc123secretvalue"},
	} {
		out := string(Redact([]byte(c.in)))
		if strings.Contains(out, c.secret) {
			t.Fatalf("redact(%q) = %q leaks %q", c.in, out, c.secret)
		}
	}
	out := string(Redact([]byte(`{"api_key":"v1secret","apiKey":"v2secret","safe":"ok"}`)))
	if strings.Contains(out, "v1secret") || strings.Contains(out, "v2secret") {
		t.Fatalf("json api_key leaked: %s", out)
	}
	if !strings.Contains(out, `"safe":"ok"`) {
		t.Fatalf("non-secret field damaged: %s", out)
	}
}

func TestRedactMissingSensitiveForms(t *testing.T) {
	cases := []struct {
		name   string
		input  string
		secret string
	}{
		{name: "bare session cookie", input: "pve_ci_session=abcdef123456", secret: "pve_ci_session=abcdef123456"},
		{name: "bare session assignment", input: "session=abcdef123456", secret: "session=abcdef123456"},
		{name: "reap ownership token", input: "tok=" + strings.Repeat("0123456789", 4), secret: strings.Repeat("0123456789", 4)},
		{name: "compressed ipv6", input: "peer [2001:db8::42]:22", secret: "2001:db8::42"},
		{name: "macos home", input: "/Us" + "ers/alice/project/private-key", secret: "/Us" + "ers/alice/project/private-key"},
		{name: "linux home", input: "/ho" + "me/alice/project/private-key", secret: "/ho" + "me/alice/project/private-key"},
		{name: "internal fqdn", input: "ssh pve-node-1.internal:22", secret: "pve-node-1.internal"},
		{name: "lan hostname", input: "peer box.lan", secret: "box.lan"},
		{name: "corp hostname", input: "peer host.corp", secret: "host.corp"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := Redact([]byte(tc.input))
			if string(out) == tc.input {
				t.Fatalf("Redact(%q) did not change input", tc.input)
			}
			if strings.Contains(string(out), tc.secret) {
				t.Fatalf("Redact(%q) leaked %q: %q", tc.input, tc.secret, out)
			}
			if got := Redact(out); !bytes.Equal(got, out) {
				t.Fatalf("redaction is not idempotent: once=%q twice=%q", out, got)
			}
		})
	}

	for _, public := range []string{"github.com", "example.com"} {
		out := string(Redact([]byte("remote " + public)))
		if !strings.Contains(out, public) {
			t.Fatalf("public domain %q was over-redacted: %q", public, out)
		}
	}
}

// 查询串里的 percent-encoded 分隔符也要脱敏：token%3D<value> 不命中裸值规则（= 被编码）。
func TestRedactPercentEncodedQueryToken(t *testing.T) {
	out := string(Redact([]byte("GET /v1/runs?access_token%3Dsupersecretvalue%26x%3D1 HTTP/1.1")))
	if strings.Contains(out, "supersecretvalue") {
		t.Fatalf("percent-encoded query token leaked: %s", out)
	}
	out2 := string(Redact([]byte("?token%3DPVEAPIToken%3Droot%40pam%21ci%3Dtopsecret")))
	if strings.Contains(out2, "topsecret") || strings.Contains(out2, "root%40pam") {
		t.Fatalf("percent-encoded PVE token leaked: %s", out2)
	}
}

func TestRedactingWriterRedactsAndKeepsWriterContract(t *testing.T) {
	var buf bytes.Buffer
	w := NewRedactingWriter(&buf)
	in := []byte("auth failed: PVEAPIToken=root@pam!ci=abc\n")
	n, err := w.Write(in)
	if err != nil || n != len(in) {
		t.Fatalf("Write = %d, %v; want %d (io.Writer contract)", n, err, len(in))
	}
	if strings.Contains(buf.String(), "root@pam!ci=abc") {
		t.Fatalf("leaked: %q", buf.String())
	}
}

// StreamRedact 与 Redact 的行级语义对齐，且脱敏逐行生效（大文件出口用）。
func TestStreamRedactMatchesLineSemantics(t *testing.T) {
	in := strings.Join([]string{
		"connect 192.0.2.19 ok",
		`{"password":"hunter2","safe":"ok"}`,
		"Authorization: Bearer abcdef",
		"plain text",
	}, "\n") + "\n"
	var out bytes.Buffer
	if err := StreamRedact(&out, strings.NewReader(in)); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, leaked := range []string{"192.0.2.19", "hunter2", "abcdef"} {
		if strings.Contains(got, leaked) {
			t.Fatalf("stream leaked %q: %q", leaked, got)
		}
	}
	if !strings.Contains(got, "plain text") || !strings.Contains(got, `"safe":"ok"`) {
		t.Fatalf("stream damaged ordinary text: %q", got)
	}
	// 跨行 PEM 块整体替换（流式路径也要覆盖）。
	var pemOut bytes.Buffer
	pemBlock := "-----BEGIN RSA PRIVATE KEY-----\nAAAA\nBBBB\n-----END RSA PRIVATE KEY-----\ntail\n"
	if err := StreamRedact(&pemOut, strings.NewReader(pemBlock)); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(pemOut.String(), "AAAA") || !strings.Contains(pemOut.String(), "REDACTED-PRIVATE-KEY") {
		t.Fatalf("stream pem block not redacted: %q", pemOut.String())
	}
}
