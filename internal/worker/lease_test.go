package worker

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/runner"
	"github.com/MisonL/pve-ci/internal/store"
	"github.com/MisonL/pve-ci/internal/verdict"
)

// P2-2：租约 TTL 不能覆盖整个运行预算（默认 RunDeadline+StopGrace ≈ 2h05m）。
// owner 崩溃后应在一个收敛周期左右被接管，运行期靠心跳续租维持租约。

func TestLeaseTTLFollowsReconcileIntervalNotRunBudget(t *testing.T) {
	fx := newWorkerFx(t)
	fx.w.cfg.RunDeadline = 2 * time.Hour
	fx.w.cfg.ReconcileInterval = 0 // 未配置 → 一分钟
	if ttl := fx.w.leaseTTL(); ttl != 2*time.Minute {
		t.Fatalf("leaseTTL = %v, want 2m (2x reconcile interval)", ttl)
	}
	fx.w.cfg.RunDeadline = 30 * time.Minute
	if ttl := fx.w.leaseTTL(); ttl != 2*time.Minute {
		t.Fatalf("leaseTTL must not grow with the run budget: %v", ttl)
	}
	fx.w.cfg.ReconcileInterval = 5 * time.Minute
	if ttl := fx.w.leaseTTL(); ttl != 10*time.Minute {
		t.Fatalf("leaseTTL = %v, want 10m", ttl)
	}
}

func TestLeaseRenewedWhileRunInFlight(t *testing.T) {
	fx := newWorkerFx(t)
	fx.w.cfg.ReconcileInterval = 30 * time.Millisecond // TTL 钳到下限 2s，续租每 1s（上限 5s 内等到一次续租）
	ctx := context.Background()
	run := fx.submitSameSource("k-lease")

	started := make(chan struct{})
	release := make(chan struct{})
	fx.fr.fn = func(ctx context.Context, req runner.Request) (runner.Result, error) {
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
			return runner.Result{}, ctx.Err()
		}
		return runner.Result{RunID: req.RunID, Verdict: &verdict.Verdict{Status: verdict.StatusPassed}}, nil
	}
	outc := make(chan Outcome, 1)
	errc := make(chan error, 1)
	go func() {
		out, err := fx.w.RunOnce(ctx)
		outc <- out
		errc <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("runner not started")
	}
	l0, err := fx.st.LeaseOf(ctx, "run", run.ID)
	if err != nil {
		t.Fatalf("lease missing while run in flight: %v", err)
	}
	// 时间前进（仍在 TTL 内）：心跳必须把租约到期时间一起推后，否则 owner 崩溃后无人及时接管。
	// 不能跨过 TTL：过期租约不可再续（接管路径的真实条件），见 TestLeaseLostCancelsRun。
	fx.advance(time.Second)
	deadline := time.Now().Add(5 * time.Second)
	for {
		l, lerr := fx.st.LeaseOf(ctx, "run", run.ID)
		if lerr == nil && l.ExpiresAt.After(l0.ExpiresAt) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("lease not renewed during run: expires=%v now=%v", l0.ExpiresAt, fx.nowTime())
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(release)
	out := <-outc
	if err := <-errc; err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if out.State != "done" || out.RunID != run.ID {
		t.Fatalf("out = %+v, want done %s", out, run.ID)
	}
	// 运行结束必须释放租约。
	if _, lerr := fx.st.LeaseOf(ctx, "run", run.ID); !errors.Is(lerr, store.ErrNotFound) {
		t.Fatalf("lease must be released after run, err=%v", lerr)
	}
}

func TestLeaseLostCancelsRun(t *testing.T) {
	fx := newWorkerFx(t)
	fx.w.cfg.ReconcileInterval = 30 * time.Millisecond
	var logBuf bytes.Buffer
	fx.w.d.Log = &logBuf
	ctx := context.Background()
	fx.submitSameSource("k-lease-lost")

	started := make(chan struct{})
	canceled := make(chan struct{})
	fx.fr.fn = func(ctx context.Context, req runner.Request) (runner.Result, error) {
		close(started)
		<-ctx.Done()
		close(canceled)
		return runner.Result{}, ctx.Err()
	}
	outc := make(chan Outcome, 1)
	errc := make(chan error, 1)
	go func() {
		out, err := fx.w.RunOnce(ctx)
		outc <- out
		errc <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("runner not started")
	}
	// 模拟 owner 卡死超过租约 TTL（接管路径真正会发生的条件）：过期租约不可再续，
	// 续租失败必须失败关闭（停止执行），否则可能与接管者同时操作同一台 VM。
	fx.advance(3 * time.Second) // TTL = max(2*reconcileEvery, 2s) = 2s
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("run must be cancelled when the lease is lost")
	}
	out := <-outc
	if err := <-errc; err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if out.State != "done" {
		t.Fatalf("out = %+v, want terminal state", out)
	}
	if !strings.Contains(logBuf.String(), "lease renew") {
		t.Fatalf("log must record lease renewal failure, got %q", logBuf.String())
	}
}

// 续租失败不全是 ErrNotFound：DB 抖动之类的瞬时错误此前只打日志然后继续重试，
// 两次失败之间租约在库里悄悄过期，另一实例的 Reconcile 会接管并 teardown
// 同一台 VM，而这边还以为自己持有租约继续跑。距上次成功续租满一个 TTL
// （租约已过期、可被接管）就必须失败关闭：取消执行。
func TestLeaseRenewTransientFailureCancelsOnceExpired(t *testing.T) {
	fx := newWorkerFx(t)
	fx.w.cfg.ReconcileInterval = 30 * time.Millisecond // TTL 钳到下限 2s，续租每 1s
	t.Setenv("PVE_CI_FAULT_ALLOW", "1")
	t.Setenv("PVE_CI_FAULT", "lease_renew_fail")
	ctx := context.Background()
	var logBuf bytes.Buffer
	fx.w.d.Log = &logBuf
	fx.submitSameSource("k-lease-transient")

	started := make(chan struct{})
	canceled := make(chan struct{})
	fx.fr.fn = func(ctx context.Context, req runner.Request) (runner.Result, error) {
		close(started)
		<-ctx.Done()
		close(canceled)
		return runner.Result{}, ctx.Err()
	}
	outc := make(chan Outcome, 1)
	errc := make(chan error, 1)
	go func() {
		out, err := fx.w.RunOnce(ctx)
		outc <- out
		errc <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("runner not started")
	}
	// 未满 TTL（1.5s < 2s）：一次续租失败只重试，不能取消。
	fx.advance(1500 * time.Millisecond)
	select {
	case <-canceled:
		t.Fatal("must not cancel before the lease TTL has elapsed")
	case <-time.After(1200 * time.Millisecond):
	}
	// 满 TTL：租约已过期，必须失败关闭。
	fx.advance(1 * time.Second)
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("run must be cancelled once the lease expired after sustained renew failures")
	}
	if err := <-errc; err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if out := <-outc; out.State != "done" {
		t.Fatalf("out = %+v, want terminal state", out)
	}
	if !strings.Contains(logBuf.String(), "lease renew failed") {
		t.Fatalf("log must record lease renewal failure, got %q", logBuf.String())
	}
}
