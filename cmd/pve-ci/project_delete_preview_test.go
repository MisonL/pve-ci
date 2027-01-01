package main

import (
	"strings"
	"testing"
)

// project delete 的预览旗标：不可逆动作应当「预览 → 确认 → 执行」，此前只有后两步。
// 关键断言是**没有发出 DELETE**——预览必须是纯读操作。

func TestProjectDeleteDryRunShowsImpactAndDeletesNothing(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, jsonHandler(`{"project":"p1","runs":12,"nonTerminalRuns":1,"tokens":3,"ciConfigs":2,"sourceSnapshots":4,"members":1}`))
	var code int
	var errOut string
	out := captureStdout(t, func() {
		errOut = captureStderr(t, func() {
			code = runProject([]string{"delete", "--id", "p1", "--dry-run", "--server", rs.url()})
		})
	})
	out = out + errOut
	if code != 0 {
		t.Fatalf("exit = %d, want 0 (stdout=%s)", code, out)
	}
	for _, want := range []string{"p1", "12", "preview"} {
		if !strings.Contains(out, want) {
			t.Fatalf("preview output must carry %q: %s", want, out)
		}
	}
	for _, r := range rs.requests() {
		if strings.HasPrefix(r, "DELETE") {
			t.Fatalf("--dry-run must not delete: requests = %v", rs.requests())
		}
	}
	if !rs.seen("GET /v1/projects/p1/impact") {
		t.Fatalf("requests = %v, want the impact read", rs.requests())
	}
}

// 预览与确认门同时存在后的组合口径（PR #9 的门 + 本 PR 的预览）：
// --dry-run 是纯读，不该被确认门挡住；正式删除仍然必须过门，且门仍在任何请求之前。
func TestProjectDeleteDryRunNeedsNoConfirmationButDeleteDoes(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, jsonHandler(`{"project":"p1","runs":1}`))
	var code int
	captureStdout(t, func() {
		captureStderr(t, func() {
			code = runProject([]string{"delete", "--id", "p1", "--dry-run", "--server", rs.url()})
		})
	})
	if code != 0 {
		t.Fatalf("dry-run exit = %d, want 0（预览不该要求 --yes/--confirm）", code)
	}
	for _, r := range rs.requests() {
		if strings.HasPrefix(r, "DELETE") {
			t.Fatalf("dry-run sent a DELETE: %v", rs.requests())
		}
	}

	rs2 := startRec(t, nil)
	var code2 int
	captureStdout(t, func() {
		captureStderr(t, func() {
			code2 = runProject([]string{"delete", "--id", "p1", "--dry-run=false", "--server", rs2.url()})
		})
	})
	if code2 != 30 {
		t.Fatalf("delete without confirmation exit = %d, want 30", code2)
	}
	if reqs := rs2.requests(); len(reqs) != 0 {
		t.Fatalf("requests = %v, want none", reqs)
	}
}
