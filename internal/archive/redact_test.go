package archive

import (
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
