package archive

import (
	"strings"
	"testing"
)

// PVE 任务 ID（UPID）里的 `root@pam` 是固定认证后缀，不是凭据。
// user:pass@host 规则把它当凭据吃掉后，`taskSettled` 证明（pipeline/reconcile.go）
// 再也对不上号，销毁收敛会静默失效。
func TestRedactPreservesUPID(t *testing.T) {
	const upid = "UPID:pve1:00001234:000ABCDE:6753A1B2:qmstart:100:root@pam:"
	for _, tc := range []struct {
		name string
		in   string
	}{
		{"plain", "destroy issued " + upid + " ok"},
		{"jsonl", `{"type":"task","upid":"` + upid + `","note":"stop done"}` + "\n" + "plain line"},
		{"nested json string", `{"data":{"upid":"` + upid + `"}}`},
	} {
		got := string(Redact([]byte(tc.in)))
		if !strings.Contains(got, upid) {
			t.Errorf("%s: UPID must survive redaction, got %q", tc.name, got)
		}
	}
}

// 真正的凭据形态仍必须被吃掉，且不能被 UPID 豁免带出去。
func TestRedactStillCredentialedAfterUPIDGuard(t *testing.T) {
	got := string(Redact([]byte("ssh svc-backup:S3cr3tP@ss@198.51.100.9 failed")))
	if strings.Contains(got, "S3cr3tP@ss") || strings.Contains(got, "198.51.100.9") {
		t.Fatalf("credential leaked through: %q", got)
	}
	// 值里带 UPID 的敏感键仍整段替换（占位符不能把密钥放回去）。
	got = string(Redact([]byte(`{"apiToken":"abc123456789def","upid":"UPID:n:1:2:3:qmstop:9:x@pam:"}`)))
	if strings.Contains(got, "abc123456789def") {
		t.Fatalf("token must still be redacted: %q", got)
	}
	if !strings.Contains(got, "UPID:n:1:2:3:qmstop:9:x@pam:") {
		t.Fatalf("UPID field must survive next to a redacted token: %q", got)
	}
}
