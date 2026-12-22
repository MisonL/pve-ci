package worker

import (
	"bytes"
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/runner"
	"github.com/MisonL/pve-ci/internal/verdict"
)

// 取消状态（cancel_requested）读不到是存储故障，不是「未取消」：
// 构建前检查出错 → 不启动构建（失败关闭），且不得伪造 cancelled 终态。
// 此前 cancelRequested 把 err 吞成 false（fail-open），构建照样开跑。
func TestCancelCheckFailureBlocksStart(t *testing.T) {
	t.Setenv("PVE_CI_FAULT_ALLOW", "1")
	t.Setenv("PVE_CI_FAULT", "cancel_check_fail")
	fx := newWorkerFx(t)
	ctx := context.Background()
	run := fx.submitSameSource("k-cancel-check")
	_, err := fx.w.RunOnce(ctx)
	if err == nil {
		t.Fatal("cancel check failure must fail closed, not start the run")
	}
	if n := fx.fr.count(); n != 0 {
		t.Fatalf("runner called %d times, want 0", n)
	}
	got, gerr := fx.st.GetRun(ctx, run.ID)
	if gerr != nil {
		t.Fatal(gerr)
	}
	if got.State != "running" {
		t.Fatalf("state = %s, want running (no fabricated terminal verdict)", got.State)
	}
}

// 重试等待期间取消检查出错 → 不得继续下一轮构建（读不到取消状态就不再起新构建）。
//
// 这里原先断言 RunOnce 必须报错。WRK-P2-2 复核后改掉该断言：那次的 error 会把 worker
// 循环整个终止（Run 直接 return），run 停在 running 且 vmid 预留已被 defer 释放而 VM
// 可能还在 —— 第一轮拿到的判定也就此丢掉。「停住重试」才是本例要保的语义，收口必须照常。
func TestCancelCheckFailureStopsRetry(t *testing.T) {
	t.Setenv("PVE_CI_FAULT_ALLOW", "1")
	t.Setenv("PVE_CI_FAULT", "")
	fx := newWorkerFx(t)
	ctx := context.Background()
	fx.fr.fn = func(context.Context, runner.Request) (runner.Result, error) {
		// 第一轮之后才注入故障：构建前检查已通过，命中重试循环里的取消检查。
		os.Setenv("PVE_CI_FAULT", "cancel_check_fail")
		return classVerdictResult(verdict.FCBuildInfraFailed), nil
	}
	run := fx.submitSameSource("k-retry-cancel-check")
	out, err := fx.w.RunOnce(ctx)
	if err != nil {
		t.Fatalf("a cancel-read failure during retry must degrade, not abort the run: %v", err)
	}
	if n := fx.fr.count(); n != 1 {
		t.Fatalf("runner called %d times, want 1 (no further attempt after failed cancel check)", n)
	}
	if out.State != "done" || !strings.Contains(string(out.Verdict), verdict.FCBuildInfraFailed) {
		t.Fatalf("outcome = %s %s, want done with the first attempt's build_infra_failed", out.State, out.Verdict)
	}
	if got, _ := fx.st.GetRun(ctx, run.ID); got.State != "done" {
		t.Fatalf("run state = %s, want done", got.State)
	}
}

type syncLogBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncLogBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncLogBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// 运行中轮询取消标志出错：不取消（瞬时存储抖动不该砍掉健康的构建），但必须留痕；
// 故障恢复后仍能照常收到取消。
func TestWatchCancelLogsCheckFailuresAndRecovers(t *testing.T) {
	t.Setenv("PVE_CI_FAULT_ALLOW", "1")
	t.Setenv("PVE_CI_FAULT", "")
	fx := newWorkerFx(t)
	logBuf := &syncLogBuffer{}
	fx.w.d.Log = logBuf
	ctx := context.Background()
	started := make(chan struct{})
	canceled := make(chan struct{})
	fx.fr.fn = func(ctx context.Context, req runner.Request) (runner.Result, error) {
		close(started)
		<-ctx.Done()
		close(canceled)
		return runner.Result{}, ctx.Err()
	}
	run := fx.submitSameSource("k-watch-cancel")
	go func() { _, _ = fx.w.RunOnce(ctx) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("runner not started")
	}
	os.Setenv("PVE_CI_FAULT", "cancel_check_fail")
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(logBuf.String(), "cancel check failed") {
		if time.Now().After(deadline) {
			t.Fatalf("cancel check failure not logged, got %q", logBuf.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	os.Setenv("PVE_CI_FAULT", "")
	if err := fx.st.RequestCancel(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("cancel not honored after cancel check failure cleared")
	}
}
