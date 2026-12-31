package main

import (
	"strings"
	"testing"
)

// `project delete` 此前只要 org 管理员 PAT + --id 就直接发 DELETE，没有任何确认环节：
// 打错一个项目号就把另一个项目的 runs/event/lease/vm_allocation/run_attempt/tokens/
// ci_configs/source_snapshots 整段带走（store.DeleteProject 的级联清单），且没有预览路径。
// 同仓的同类不可逆动作都有门禁（reap / vm destroy 走 reapExecutionGate 的
// 交互终端 + 调度器角色双门），这里按 AGENTS 的「人工确认资源名」口径补齐：
// 必须 --yes，并且 --confirm 逐字重复项目号；不匹配就拒，且一个请求都不发。

func TestProjectDeleteGateRequiresYesAndNameEcho(t *testing.T) {
	if err := (projectDeleteGate{ID: "p1"}).check(); err == nil {
		t.Fatal("missing --yes must be refused")
	} else if !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("message must name --yes: %v", err)
	}
	if err := (projectDeleteGate{ID: "p1", Yes: true}).check(); err == nil {
		t.Fatal("missing --confirm must be refused")
	} else if !strings.Contains(err.Error(), "--confirm") {
		t.Fatalf("message must name --confirm: %v", err)
	}
	if err := (projectDeleteGate{ID: "p1", Yes: true, Confirm: "p2"}).check(); err == nil {
		t.Fatal("mismatched --confirm must be refused")
	} else if !strings.Contains(err.Error(), "p1") {
		t.Fatalf("mismatch message must show the target id: %v", err)
	}
	// 逐字比较，不做大小写折叠或去空白：确认串与目标号必须是同一个字符串。
	if err := (projectDeleteGate{ID: "p1", Yes: true, Confirm: "P1"}).check(); err == nil {
		t.Fatal("--confirm must match case-sensitively")
	}
	if err := (projectDeleteGate{ID: "p1", Yes: true, Confirm: "p1"}).check(); err != nil {
		t.Fatalf("exact confirmation must pass: %v", err)
	}
}

// 拒绝路径必须在建客户端之前，否则「忘了带旗标」会变成一次真实 DELETE。
func TestRunProjectDeleteRefusesWithoutConfirmation(t *testing.T) {
	isolateClientEnv(t)
	for _, args := range [][]string{
		{"delete", "--id", "p1", "--yes"},                     // 缺 --confirm
		{"delete", "--id", "p1", "--confirm", "p1"},           // 缺 --yes
		{"delete", "--id", "p1", "--yes", "--confirm", "p2"},  // 确认串不符
		{"delete", "--id", "p1", "--yes", "--confirm", " p1"}, // 前后空白不算同串
	} {
		rs := startRec(t, nil)
		argv := append(append([]string{}, args...), "--server", rs.url())
		var code int
		out := captureStderr(t, func() {
			captureStdout(t, func() { code = runProject(argv) })
		})
		if code != 30 {
			t.Fatalf("%v: exit = %d, want 30 (stderr=%s)", args, code, out)
		}
		if !strings.Contains(out, "--yes") || !strings.Contains(out, "--confirm") {
			t.Fatalf("%v: stderr must teach both flags: %s", args, out)
		}
		if reqs := rs.requests(); len(reqs) != 0 {
			t.Fatalf("%v: requests = %v, want none", args, reqs)
		}
	}
}

// 确认到位时正常放行（否则运维路径被堵死）。
func TestRunProjectDeleteWithExactConfirmationSendsDelete(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, nil)
	var code int
	captureStdout(t, func() {
		code = runProject([]string{"delete", "--id", "p1", "--yes", "--confirm", "p1", "--server", rs.url()})
	})
	if code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
	if !rs.seen("DELETE /v1/projects/p1") {
		t.Fatalf("requests = %v, want DELETE /v1/projects/p1", rs.requests())
	}
}
