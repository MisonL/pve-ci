package worker

import (
	"bytes"
	"context"
	"errors"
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
