package archive

import (
	"bytes"
	"strings"
	"testing"
)

// StreamRedact 与整段 Redact 在行级样本上必须等价（HTTP 出口与 CLI 读同一归档）。
func TestStreamRedactMatchesRedact(t *testing.T) {
	samples := []string{
		"connect 192.0.2.19 ok\nmac 52:54:00:aa:bb:cc\n",
		`{"password":"hunter2","safe":"ok"}` + "\n",
		"UPID:node100:0001:0002:0003:qmclone:100:root@pam\n",
		"line without newline",
		"-----BEGIN RSA PRIVATE KEY-----\nAAAA\n-----END RSA PRIVATE KEY-----\n",
		"prefix -----BEGIN OPENSSH PRIVATE KEY----- mid\n",
		strings.Repeat("x", 100000) + " 192.0.2.19\n",
		"{\n  \"events\": [\n    {\"token\": \"abcd1234efgh5678\"}\n  ]\n}\n",
	}
	for i, in := range samples {
		want := string(Redact([]byte(in)))
		var gotB bytes.Buffer
		if err := StreamRedact(&gotB, strings.NewReader(in)); err != nil {
			t.Fatalf("sample %d: %v", i, err)
		}
		if gotB.String() != want {
			t.Fatalf("sample %d differs:\n redact=%q\n stream=%q", i, want, gotB.String())
		}
	}
}

// BEGIN 行不构成跨行豁免：
//   - CERTIFICATE 这类非私钥块不触发缓冲；
//   - 未闭合的私钥 BEGIN 也不能把它后面（以及同一缓冲区里）的 IP/token/键值一起放过。
func TestStreamRedactBEGINDoesNotBypassTextRules(t *testing.T) {
	samples := []string{
		"-----BEGIN CERTIFICATE-----\nsubjectAltName=IP:192.0.2.19\ntoken=abcd1234efgh5678\n",
		"before\n-----BEGIN OPENSSH PRIVATE KEY-----\nconnect 192.0.2.19 password=hunter2\n",
		"x -----BEGIN CERTIFICATE----- subjectAltName=IP:192.0.2.19\n",
	}
	for i, in := range samples {
		var out bytes.Buffer
		if err := StreamRedact(&out, strings.NewReader(in)); err != nil {
			t.Fatalf("sample %d: %v", i, err)
		}
		got := out.String()
		for _, leak := range []string{"192.0.2.19", "abcd1234efgh5678", "hunter2"} {
			if strings.Contains(got, leak) {
				t.Fatalf("sample %d leaked %q: %q", i, leak, got)
			}
		}
		if want := string(Redact([]byte(in))); got != want {
			t.Fatalf("sample %d differs from Redact:\n redact=%q\n stream=%q", i, want, got)
		}
	}
}

// pretty-print JSON 里「键在上一行、值在下一行」的敏感字段：逐行路径必须与结构化 Redact 一致。
func TestStreamRedactSplitKeyValue(t *testing.T) {
	in := "{\n  \"password\":\n    \"hunter2\",\n  \"safe\": \"ok\"\n}\n"
	var out bytes.Buffer
	if err := StreamRedact(&out, strings.NewReader(in)); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if strings.Contains(got, "hunter2") {
		t.Fatalf("split-key value leaked: %q", got)
	}
	if strings.Contains(got, "REDACTED") == false || !strings.Contains(got, `"safe": "ok"`) {
		t.Fatalf("unexpected output: %q", got)
	}
	if want := string(Redact([]byte(in))); got != want {
		t.Fatalf("differs from Redact:\n redact=%q\n stream=%q", want, got)
	}
}
