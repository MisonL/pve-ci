package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/MisonL/pve-ci/internal/verdict"
)

// 本地 CLI 的 verdict 帧与服务端同口径：stdout/stderr 都先过统一脱敏。
// errorKind 里会带构建机/ssh 的 stderr（内网地址、路径、token），不脱敏就等于
// 把服务端已经堵掉的泄露面从本地出口重新打开。
func TestLocalRunEmitterRedactsBothOutlets(t *testing.T) {
	var out, errb bytes.Buffer
	em := localRunEmitter(&out, &errb)
	kind := "ssh: dial 198.51.100.7:22: PVEAPIToken=root@pam!ci=abcdef123456"
	v := &verdict.Verdict{SchemaVersion: verdict.SchemaVersion, RunID: "20261213T023000-demo-e5f6",
		Status: verdict.StatusFailed, FailureClass: strPtr(verdict.FCInfraFailed), ErrorKind: &kind}
	if err := em.Final(v); err != nil {
		t.Fatal(err)
	}
	if err := em.Progress(map[string]any{"phase": "build", "detail": kind}); err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]string{"stdout": out.String(), "stderr": errb.String()} {
		for _, leak := range []string{"198.51.100.7", "abcdef123456"} {
			if strings.Contains(got, leak) {
				t.Fatalf("%s leaks %q: %s", name, leak, got)
			}
		}
	}
	// stdout 仍是可解析的单帧 JSON（脱敏不能把 verdict 打成非 JSON）。
	frame := strings.TrimSpace(out.String())
	if strings.Contains(frame, "\n") {
		t.Fatalf("stdout must stay a single JSON frame: %q", frame)
	}
	var back verdict.Verdict
	if err := json.Unmarshal([]byte(frame), &back); err != nil {
		t.Fatalf("redacted stdout is not valid JSON: %v (%s)", err, frame)
	}
	if back.RunID != v.RunID || back.Status != verdict.StatusFailed ||
		back.FailureClass == nil || *back.FailureClass != verdict.FCInfraFailed {
		t.Fatalf("functional verdict fields lost in redaction: %+v", back)
	}
}

func strPtr(s string) *string { return &s }
