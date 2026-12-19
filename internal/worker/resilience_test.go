package worker

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

// P1-3：PVE 不可达或一次 SSH 抖动不得让 worker 循环（进而 server 进程）退出。
// 收敛失败只能降级为「本轮跳过 + 暂停认领 + 记审计/日志」，宿主恢复后下一轮继续。
func TestRunLoopSurvivesReconcileTransportFailure(t *testing.T) {
	fx := newWorkerFx(t)
	fx.tr.listErr = errors.New("QmList: ssh qm-list failed: exit status 255: Connection refused")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ticks := 0
	fx.w.d.Sleep = func(c context.Context, _ time.Duration) error {
		ticks++
		fx.advance(2 * time.Minute) // 越过收敛节流窗，让下一 tick 真的重试 Reconcile
		if ticks >= 3 {
			cancel()
		}
		if c.Err() != nil {
			return c.Err()
		}
		return nil
	}
	if err := fx.w.Run(ctx); err != nil {
		t.Fatalf("Run must survive reconcile transport failures, got %v", err)
	}
	if fx.tr.listCalls < 2 {
		t.Fatalf("reconcile must be retried on later ticks, QmList calls=%d", fx.tr.listCalls)
	}
}

func TestRunOnceSkipsRoundOnReconcileErrorAndRecovers(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	var logBuf bytes.Buffer
	fx.w.d.Log = &logBuf
	run := fx.submitSameSource("k-rec")
	fx.tr.listErr = errors.New("QmList: ssh: connect to host pve-node-1 port 22: Connection timed out")

	out, err := fx.w.RunOnce(ctx)
	if err != nil {
		t.Fatalf("reconcile infra error must be skipped, not returned: %v", err)
	}
	if out.RunID != "" {
		t.Fatalf("must not claim queued runs while the host is unverified, got %+v", out)
	}
	if got, gerr := fx.st.GetRun(ctx, run.ID); gerr != nil || got.State != "queued" {
		t.Fatalf("queued run state = %+v err=%v, want queued", got, gerr)
	}
	// 同一收敛窗内不重复打宿主，也不认领排队 run。
	fx.advance(time.Second)
	if out, err := fx.w.RunOnce(ctx); err != nil || out.RunID != "" {
		t.Fatalf("throttled tick: out=%+v err=%v", out, err)
	}
	if fx.tr.listCalls != 1 {
		t.Fatalf("QmList calls = %d, want 1 within one reconcile interval", fx.tr.listCalls)
	}
	// 审计只在进入降级态时记一次（不随失败轮次刷屏），日志留痕。
	if n, aerr := fx.st.CountAudit(ctx, "reconcile_failed"); aerr != nil || n != 1 {
		t.Fatalf("reconcile_failed audit rows=%d err=%v, want 1", n, aerr)
	}
	if !strings.Contains(logBuf.String(), "reconcile failed") {
		t.Fatalf("log must record reconcile failure, got %q", logBuf.String())
	}
	// 宿主恢复：下一轮收敛成功 → 记恢复审计、恢复认领并执行排队 run。
	fx.tr.listErr = nil
	fx.advance(2 * time.Minute)
	out, err = fx.w.RunOnce(ctx)
	if err != nil {
		t.Fatalf("run after recovery: %v", err)
	}
	if out.State != "done" || out.RunID != run.ID {
		t.Fatalf("after recovery out = %+v, want done %s", out, run.ID)
	}
	if n, aerr := fx.st.CountAudit(ctx, "reconcile_recovered"); aerr != nil || n != 1 {
		t.Fatalf("reconcile_recovered audit rows=%d err=%v, want 1", n, aerr)
	}
	if !strings.Contains(logBuf.String(), "reconcile recovered") {
		t.Fatalf("log must record reconcile recovery, got %q", logBuf.String())
	}
}

// 降级审计写失败不能被吞掉：写不进去时下一轮必须补写，
// 否则「宿主不可达」这一事实会永久消失在审计里（运维只剩日志）。
func TestReconcileFailureAuditIsRetriedAfterWriteFailure(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	fx.tr.listErr = errors.New("QmList: ssh qm-list failed: exit status 255: Connection refused")
	t.Setenv("PVE_CI_FAULT_ALLOW", "1")
	t.Setenv("PVE_CI_FAULT", "audit_fail")

	if _, err := fx.w.RunOnce(ctx); err != nil {
		t.Fatalf("reconcile infra error must be skipped, not returned: %v", err)
	}
	if !fx.w.Degraded() {
		t.Fatal("worker must be degraded after reconcile failure")
	}
	if n, aerr := fx.st.CountAudit(ctx, "reconcile_failed"); aerr != nil || n != 0 {
		t.Fatalf("reconcile_failed audit rows=%d err=%v, want 0 (write failed)", n, aerr)
	}

	// 审计写入恢复后的下一轮：补写这一条降级事件。
	os.Unsetenv("PVE_CI_FAULT")
	fx.advance(2 * time.Minute)
	if _, err := fx.w.RunOnce(ctx); err != nil {
		t.Fatalf("second round: %v", err)
	}
	if n, aerr := fx.st.CountAudit(ctx, "reconcile_failed"); aerr != nil || n != 1 {
		t.Fatalf("reconcile_failed audit rows=%d err=%v, want 1 (retried after write failure)", n, aerr)
	}

	// 同一次降级不刷屏：再失败几轮也只留一条。
	fx.advance(2 * time.Minute)
	if _, err := fx.w.RunOnce(ctx); err != nil {
		t.Fatalf("third round: %v", err)
	}
	if n, aerr := fx.st.CountAudit(ctx, "reconcile_failed"); aerr != nil || n != 1 {
		t.Fatalf("reconcile_failed audit rows=%d err=%v, want 1 (no spam)", n, aerr)
	}
}

// 恢复审计同样不能吞：写失败要留到下一轮补写。
func TestReconcileRecoveryAuditIsRetriedAfterWriteFailure(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	fx.tr.listErr = errors.New("QmList: ssh qm-list failed: exit status 255: Connection refused")
	if _, err := fx.w.RunOnce(ctx); err != nil {
		t.Fatalf("first round: %v", err)
	}
	if n, aerr := fx.st.CountAudit(ctx, "reconcile_failed"); aerr != nil || n != 1 {
		t.Fatalf("reconcile_failed audit rows=%d err=%v, want 1", n, aerr)
	}

	// 宿主恢复，但恢复审计写失败。
	fx.tr.listErr = nil
	t.Setenv("PVE_CI_FAULT_ALLOW", "1")
	t.Setenv("PVE_CI_FAULT", "audit_fail")
	fx.advance(2 * time.Minute)
	if _, err := fx.w.RunOnce(ctx); err != nil {
		t.Fatalf("recovery round: %v", err)
	}
	if fx.w.Degraded() {
		t.Fatal("worker must be healthy after successful reconcile")
	}
	if n, aerr := fx.st.CountAudit(ctx, "reconcile_recovered"); aerr != nil || n != 0 {
		t.Fatalf("reconcile_recovered audit rows=%d err=%v, want 0 (write failed)", n, aerr)
	}

	// 下一轮收敛成功 → 补写恢复审计。
	os.Unsetenv("PVE_CI_FAULT")
	fx.advance(2 * time.Minute)
	if _, err := fx.w.RunOnce(ctx); err != nil {
		t.Fatalf("third round: %v", err)
	}
	if n, aerr := fx.st.CountAudit(ctx, "reconcile_recovered"); aerr != nil || n != 1 {
		t.Fatalf("reconcile_recovered audit rows=%d err=%v, want 1 (retried after write failure)", n, aerr)
	}
}

// 重启后的降级别名不能因为内存标记丢失而重复写审计：
// 审计表里已有这条 reconcile_failed（同一事故）时，新的 worker 不再追加。
func TestReconcileFailureAuditNotDuplicatedAfterRestart(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	fx.tr.listErr = errors.New("QmList: ssh qm-list failed: exit status 255: Connection refused")
	if _, err := fx.w.RunOnce(ctx); err != nil {
		t.Fatalf("first round: %v", err)
	}
	if n, aerr := fx.st.CountAudit(ctx, "reconcile_failed"); aerr != nil || n != 1 {
		t.Fatalf("reconcile_failed audit rows=%d err=%v, want 1", n, aerr)
	}

	// 模拟进程重启：新 Worker 实例，共享同一个 store，内存里没有降级标记。
	restarted := New(fx.w.d, Config{Cluster: "c1", InstanceID: "inst-1", RunDeadline: time.Minute,
		QueueDeadline: time.Hour})
	if _, err := restarted.RunOnce(ctx); err != nil {
		t.Fatalf("round after restart: %v", err)
	}
	if n, aerr := fx.st.CountAudit(ctx, "reconcile_failed"); aerr != nil || n != 1 {
		t.Fatalf("reconcile_failed audit rows=%d err=%v, want 1 (no duplicate after restart)", n, aerr)
	}
}

// 故障审计写失败后宿主立即恢复：失败事件不能永久缺失。
// 恢复路径必须先把未落账的 reconcile_failed 补上，且顺序是 失败→恢复。
func TestReconcileFailureAuditSurvivesImmediateRecoveryAfterWriteFailure(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	fx.tr.listErr = errors.New("QmList: ssh qm-list failed: exit status 255: Connection refused")
	t.Setenv("PVE_CI_FAULT_ALLOW", "1")
	t.Setenv("PVE_CI_FAULT", "audit_fail")
	if _, err := fx.w.RunOnce(ctx); err != nil {
		t.Fatalf("first round: %v", err)
	}
	if n, aerr := fx.st.CountAudit(ctx, "reconcile_failed"); aerr != nil || n != 0 {
		t.Fatalf("reconcile_failed rows=%d err=%v, want 0 (write failed)", n, aerr)
	}

	// 宿主立即恢复，审计写入也恢复。
	os.Unsetenv("PVE_CI_FAULT")
	fx.tr.listErr = nil
	fx.advance(2 * time.Minute)
	if _, err := fx.w.RunOnce(ctx); err != nil {
		t.Fatalf("recovery round: %v", err)
	}
	if n, aerr := fx.st.CountAudit(ctx, "reconcile_failed"); aerr != nil || n != 1 {
		t.Fatalf("reconcile_failed rows=%d err=%v, want 1 (failure audit must not vanish when recovery follows immediately)", n, aerr)
	}
	if n, aerr := fx.st.CountAudit(ctx, "reconcile_recovered"); aerr != nil || n != 1 {
		t.Fatalf("reconcile_recovered rows=%d err=%v, want 1", n, aerr)
	}
	// ListAudit 是 id DESC：恢复在后，应排在前面。
	rows, err := fx.st.ListAudit(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	failIdx, recIdx := -1, -1
	for i, r := range rows {
		if r.Action == "reconcile_failed" {
			failIdx = i
		}
		if r.Action == "reconcile_recovered" {
			recIdx = i
		}
	}
	if failIdx < 0 || recIdx < 0 || recIdx > failIdx {
		t.Fatalf("audit order = failed@%d recovered@%d (want recovered newer, i.e. recIdx < failIdx): %+v", failIdx, recIdx, rows)
	}
}
