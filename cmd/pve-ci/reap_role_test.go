package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/MisonL/pve-ci/internal/cliexit"
)

// reap --execute 是破坏性操作（销毁 9xx VM/ISO）。文档一直写「仅限 scheduler 角色」，
// 但此前只有 --execute --yes 两个旗标，没有任何可执行的约束：
// 任何能读状态目录的交互会话都能直接销毁 VM。
// 这里把约束落到代码里：交互会话（stdin 是 TTY）一律拒绝；
// 非交互环境还必须显式声明调度器角色 PVE_CI_SCHEDULER_ROLE=scheduler。
func TestReapExecutionGateRefusesInteractiveSession(t *testing.T) {
	err := reapExecutionGate{Interactive: true, Role: reapSchedulerRoleValue}.check()
	if err == nil {
		t.Fatal("interactive session must be refused")
	}
	msg := err.Error()
	if !strings.Contains(msg, "调度器") || !strings.Contains(msg, "--dry-run") {
		t.Fatalf("message must point at scheduler role and dry-run preview: %s", msg)
	}
}

func TestReapExecutionGateRequiresSchedulerRole(t *testing.T) {
	if err := (reapExecutionGate{Interactive: false}).check(); err == nil {
		t.Fatal("missing scheduler role must be refused")
	} else if !strings.Contains(err.Error(), reapSchedulerRoleEnv) {
		t.Fatalf("message must name %s: %v", reapSchedulerRoleEnv, err)
	}
	if err := (reapExecutionGate{Interactive: false, Role: "guest"}).check(); err == nil {
		t.Fatal("wrong role must be refused")
	}
	if err := (reapExecutionGate{Interactive: false, Role: reapSchedulerRoleValue}).check(); err != nil {
		t.Fatalf("scheduler role in non-interactive session must pass: %v", err)
	}
}

// 门禁必须在接触 PVE（qm list）与读配置之前拦下，否则「拒绝」路径本身就会连上 PVE。
func TestRunReapRefusesExecuteInInteractiveSessionBeforeAnyPVECall(t *testing.T) {
	restore := reapInteractive
	reapInteractive = func() bool { return true }
	defer func() { reapInteractive = restore }()

	var code int
	out := captureStderr(t, func() {
		// 配置路径不存在：若门禁没先拦下，这里会先撞上配置错误（40）而不是门禁拒绝（20）。
		code = runReap([]string{"--execute", "--yes", "--config", filepath.Join(t.TempDir(), "missing.json")})
	})
	if code != cliexit.Infra {
		t.Fatalf("exit=%d, want %d (stderr=%s)", code, cliexit.Infra, out)
	}
	if !strings.Contains(out, "调度器") {
		t.Fatalf("stderr must explain the scheduler-only rule: %s", out)
	}
}

// 非交互但没声明调度器角色：同样拒绝，且仍在读配置之前。
func TestRunReapRefusesExecuteWithoutSchedulerRole(t *testing.T) {
	restore := reapInteractive
	reapInteractive = func() bool { return false }
	defer func() { reapInteractive = restore }()
	t.Setenv(reapSchedulerRoleEnv, "")

	var code int
	out := captureStderr(t, func() {
		code = runReap([]string{"--execute", "--yes", "--config", filepath.Join(t.TempDir(), "missing.json")})
	})
	if code != cliexit.Infra {
		t.Fatalf("exit=%d, want %d (stderr=%s)", code, cliexit.Infra, out)
	}
	if !strings.Contains(out, reapSchedulerRoleEnv) {
		t.Fatalf("stderr must name %s: %s", reapSchedulerRoleEnv, out)
	}
}

// 调度器角色 + 非交互：门禁放行，后面才会因为缺配置退出 40（证明没有把正常调度路径堵死）。
func TestRunReapLetsSchedulerRoleThroughTheGate(t *testing.T) {
	restore := reapInteractive
	reapInteractive = func() bool { return false }
	defer func() { reapInteractive = restore }()
	t.Setenv(reapSchedulerRoleEnv, reapSchedulerRoleValue)

	var code int
	out := captureStderr(t, func() {
		code = runReap([]string{"--execute", "--yes", "--config", filepath.Join(t.TempDir(), "missing.json")})
	})
	if code != cliexit.SchemaInvalid {
		t.Fatalf("exit=%d, want %d (gate must let the scheduler role through; stderr=%s)", code, cliexit.SchemaInvalid, out)
	}
}

// 预览（--dry-run / 不带 --execute）不受门禁约束：交互会话照常可预览。
func TestRunReapDryRunIsNotGated(t *testing.T) {
	restore := reapInteractive
	reapInteractive = func() bool { return true }
	defer func() { reapInteractive = restore }()
	t.Setenv(reapSchedulerRoleEnv, "")

	var code int
	out := captureStderr(t, func() {
		code = runReap([]string{"--config", filepath.Join(t.TempDir(), "missing.json")})
	})
	if code != cliexit.SchemaInvalid {
		t.Fatalf("exit=%d, want %d (dry-run must not be gated; stderr=%s)", code, cliexit.SchemaInvalid, out)
	}
	if strings.Contains(out, "调度器") {
		t.Fatalf("dry-run must not mention the scheduler gate: %s", out)
	}
}

// R2-CLI-1：vm destroy --execute --yes 是另一个能销毁 9xx VM 的入口，此前没有任何门禁，
// 交互会话可绕过「仅调度器可销毁」的约定（保留现场与 spare 都不持 run 锁，最易误删）。
func TestRunVMDestroyExecuteIsGatedLikeReap(t *testing.T) {
	t.Setenv("PVE_CI_STATE_DIR", t.TempDir())
	missing := filepath.Join(t.TempDir(), "missing.json")

	restore := reapInteractive
	defer func() { reapInteractive = restore }()
	reapInteractive = func() bool { return true }
	t.Setenv(reapSchedulerRoleEnv, reapSchedulerRoleValue)
	var code int
	out := captureStderr(t, func() {
		code = runVMDestroy([]string{"--vmid", "950", "--execute", "--yes", "--config", missing})
	})
	if code != cliexit.Infra || !strings.Contains(out, "调度器") {
		t.Fatalf("interactive --execute must be refused with %d + scheduler hint; got %d stderr=%s", cliexit.Infra, code, out)
	}

	reapInteractive = func() bool { return false }
	t.Setenv(reapSchedulerRoleEnv, "")
	out = captureStderr(t, func() {
		code = runVMDestroy([]string{"--vmid", "950", "--execute", "--yes", "--config", missing})
	})
	if code != cliexit.Infra || !strings.Contains(out, reapSchedulerRoleEnv) {
		t.Fatalf("non-interactive without role must be refused; got %d stderr=%s", code, out)
	}

	// 调度器角色 + 非交互：门禁放行，后面才会因为缺配置退 30。
	t.Setenv(reapSchedulerRoleEnv, reapSchedulerRoleValue)
	_ = captureStderr(t, func() {
		code = runVMDestroy([]string{"--vmid", "950", "--execute", "--yes", "--config", missing})
	})
	if code != cliexit.SchemaInvalid {
		t.Fatalf("scheduler role must pass the gate and reach config load (%d); got %d", cliexit.SchemaInvalid, code)
	}

	// 预览（不带 --execute --yes）不受门禁约束：交互会话照常 exit 4。
	reapInteractive = func() bool { return true }
	t.Setenv(reapSchedulerRoleEnv, "")
	out = captureStderr(t, func() {
		code = runVMDestroy([]string{"--vmid", "950", "--config", missing})
	})
	if code != 4 {
		t.Fatalf("preview must stay ungated (exit 4); got %d stderr=%s", code, out)
	}
}
