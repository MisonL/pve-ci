package pvetransport

import (
	"context"
	"testing"
)

// P3-2：unlock 证明两种合法形态——带真实 UPID，或 settled 理由（无 UPID）。
func TestUnlockProofForms(t *testing.T) {
	rec := &recorder{scripts: []script{{stdout: ""}, {stdout: ""}}} // 两次合法形态各一发
	tr := newWithExec(testConfig(), rec.exec)
	if err := tr.QmUnlock(context.Background(), 912, &TaskSettled{UPID: "UPID:pve-node-1:1:2:3:qmstop:912:root@pam:", Status: "stopped"}); err != nil {
		t.Fatalf("upid proof: %v", err)
	}
	if err := tr.QmUnlock(context.Background(), 912, &TaskSettled{Status: "settled:no-running-tasks"}); err != nil {
		t.Fatalf("settled proof: %v", err)
	}
	if err := tr.QmUnlock(context.Background(), 912, &TaskSettled{Status: "running"}); err == nil {
		t.Fatal("running status must not be accepted as proof")
	}
}
