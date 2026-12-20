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
