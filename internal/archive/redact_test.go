package archive

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/MisonL/pve-ci/internal/testutil"
)

func TestRedactTokensNotEvidence(t *testing.T) {
	in := "PVEAPIToken=root@pam!ci=secret\nAuthorization: bearer abc\n" +
		"-----BEGIN OPENSSH PRIVATE KEY-----\nAAAAB3NzaC1yc2E\n-----END OPENSSH PRIVATE KEY-----\n" +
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
