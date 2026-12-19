package worker

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/pipeline"
	"github.com/MisonL/pve-ci/internal/pvetransport"
	"github.com/MisonL/pve-ci/internal/store"
	"github.com/MisonL/pve-ci/internal/verdict"
)

func verdictClassOf(t *testing.T, run *store.Run) string {
	t.Helper()
	var v struct {
		FailureClass string `json:"failureClass"`
	}
	if err := json.Unmarshal(run.VerdictJSON, &v); err != nil {
		t.Fatalf("verdict json: %v (%s)", err, run.VerdictJSON)
	}
	return v.FailureClass
}

// P2（复评）：Reconcile 可能很慢（销毁 VM / SSH 超时）。RunOnce 在 Reconcile 之后必须重新取时钟：
// 队列截止判断、NextQueued 与租约起点都用收敛结束后的 now，不能用调用开始时的旧值。
func TestRunOnceUsesFreshClockAfterSlowReconcile(t *testing.T) {
	fx := newWorkerFx(t)
	ctx := context.Background()
	fx.w.cfg.QueueDeadline = 30 * time.Second
	run := fx.submitSameSource("k-slow")
	fx.tr.listHook = func() { fx.advance(2 * time.Minute) } // 本轮 Reconcile 花了 2 分钟
	out, err := fx.w.RunOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got, err := fx.st.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "done" || verdictClassOf(t, got) != verdict.FCQueueRefused {
		t.Fatalf("run past queue deadline during slow Reconcile must be refused: state=%s class=%s (out=%+v)",
			got.State, verdictClassOf(t, got), out)
	}
	if fx.fr.count() != 0 {
		t.Fatalf("runner must not be invoked for an overdue run; calls=%d", fx.fr.count())
	}
}

// P2（复评）：Reconcile 的 CAS 冲突（并发取消/别处已收口）是良性竞态，不是收敛失败：
// 不能因此把 worker 打进降级态并记 reconcile_failed 审计。
func TestAdoptOrAbortTreatsStateConflictAsBenign(t *testing.T) {
	fx := newWorkerFx(t)
	ctx := context.Background()
	run := fx.submitSameSource("k-conflict")
	running, err := fx.st.TransitionRun(ctx, run.ID, "queued", "running", run.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	// 别处先把 run 收口（如并发取消）：epoch 前进、状态 done。
	if _, ok, ferr := fx.st.FinalizeRun(ctx, run.ID, "running", running.Epoch,
		classVerdict(verdict.FCCancelled, "cancelled elsewhere")); ferr != nil || !ok {
		t.Fatalf("finalize: ok=%v err=%v", ok, ferr)
	}
	fx.tr.configs[950] = "description: " + pipeline.RunMarker(fx.key, run.ID, 950, fx.now.Add(-time.Hour)) + "\n"
	allocOf := map[string]store.Allocation{run.ID: {Cluster: "c1", VMID: 950, RunID: run.ID}}
	present := map[int]pvetransport.VMRow{950: {VMID: 950}}
	rid, lost, aerr := fx.w.adoptOrAbort(ctx, running, present, allocOf)
	if aerr != nil {
		t.Fatalf("CAS conflict must be benign, not a reconcile failure: %v", aerr)
	}
	if rid != "" || lost {
		t.Fatalf("conflicted run must be skipped, got rid=%q lost=%v", rid, lost)
	}
	if fx.tr.destroyCalls != 0 {
		t.Fatalf("must not adopt/destroy a run finalized elsewhere; destroyCalls=%d", fx.tr.destroyCalls)
	}
}

// P2（复评）：降级期间只暂停「依赖宿主实况」的动作；队列截止（queue_refused）与
// follower 结算是纯存储动作，必须照常执行，不能把该拒的 run 一直挂着。
func TestDegradedStillRefusesOverdueQueuedRuns(t *testing.T) {
	fx := newWorkerFx(t)
	ctx := context.Background()
	fx.w.cfg.QueueDeadline = 30 * time.Second
	run := fx.submitSameSource("k-degraded")
	fx.tr.listErr = errors.New("QmList: ssh: connect to host pve-node-1 port 22: Connection timed out")
	fx.advance(time.Minute) // 已过队列截止时间
	if _, err := fx.w.RunOnce(ctx); err != nil {
		t.Fatalf("degraded round must not error: %v", err)
	}
	got, err := fx.st.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "done" || verdictClassOf(t, got) != verdict.FCQueueRefused {
		t.Fatalf("overdue queued run must be refused while degraded: state=%s class=%s",
			got.State, verdictClassOf(t, got))
	}
	if fx.fr.count() != 0 {
		t.Fatalf("runner must not run while degraded; calls=%d", fx.fr.count())
	}
}
