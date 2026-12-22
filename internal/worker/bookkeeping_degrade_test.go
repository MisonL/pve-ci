package worker

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/MisonL/pve-ci/internal/runner"
	"github.com/MisonL/pve-ci/internal/verdict"
)

// WRK-P2-2：执行路径上的记账写失败此前一律 `return Outcome{}, err`。RunOnce 的错误会
// 终止 worker 循环（Run 直接 return），一个已经跑完并拿到判定的 run 就此停在 running：
// 租约还挂着、VM 可能还在、判定丢了，而代价只是一条 attempt 记录没写进去。
// 与同文件 Reconcile 的既有契约（基础设施错误降级、只有 ctx 取消才上抛）也不一致。
func TestAttemptRecordFailureKeepsVerdict(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	run := fx.submitSameSource("k-recfail")
	fx.w.d.Hooks.RecordAttempt = func(context.Context, string, string, string) (int, error) {
		return 0, errors.New("database is locked")
	}
	out, err := fx.w.RunOnce(ctx)
	if err != nil {
		t.Fatalf("a transient bookkeeping error must not abort a finished run: %v", err)
	}
	if out.State != "done" {
		t.Fatalf("state = %s, want done", out.State)
	}
	got, gerr := fx.st.GetRun(ctx, run.ID)
	if gerr != nil {
		t.Fatal(gerr)
	}
	if got.State != "done" {
		t.Fatalf("run state = %s, want done", got.State)
	}
	// vmid 预留必须随正常收口一起释放（降级不能把资源也漏掉）
	if !fx.allocationReleased(ctx) {
		t.Fatal("vmid allocation must still be released on the degraded path")
	}
}

// 取消状态读不到：构建前的安全点仍然失败关闭（不能盲目起构建），但重试退避期间的读失败
// 只该记日志——那一轮判定已经拿到了，为一次 DB 抖动把它扔掉是净损失。
func TestCancelCheckFailureDuringRetryKeepsResult(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	run := fx.submitSameSource("k-cancelfail")
	calls := 0
	fx.w.d.Hooks.CancelRead = func(context.Context, string) (bool, error) {
		calls++
		if calls == 1 {
			return false, nil // 启动前的检查照常
		}
		return false, errors.New("database is locked")
	}
	fx.fr.fn = func(context.Context, runner.Request) (runner.Result, error) {
		return classVerdictResult(verdict.FCBuildInfraFailed), nil
	}
	out, err := fx.w.RunOnce(ctx)
	if err != nil {
		t.Fatalf("a cancel-read failure between retries must not lose the verdict: %v", err)
	}
	if out.State != "done" || !strings.Contains(string(out.Verdict), verdict.FCBuildInfraFailed) {
		t.Fatalf("outcome = %s %s", out.State, out.Verdict)
	}
	if got, _ := fx.st.GetRun(ctx, run.ID); got.State != "done" {
		t.Fatalf("run state = %s, want done", got.State)
	}
}

// 身份封存被拒（epoch 变了 = 被接管）：这不是本实例的错误，不能让 worker 循环退出；
// 但也不能把自己那份 vmid 预留释放掉——接管方可能正在用它，释放会让第三个 run 撞同号。
func TestSealRejectedAsTakeoverKeepsAllocation(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	fx.submitSameSource("k-takeover")
	fx.w.d.Hooks.SealRun = func(context.Context, string, int, string, string, string, string) (bool, error) {
		return false, nil
	}
	_, err := fx.w.RunOnce(ctx)
	if !errors.Is(err, ErrTakenOver) {
		t.Fatalf("err = %v, want ErrTakenOver", err)
	}
	if fx.allocationReleased(ctx) {
		t.Fatal("a taken-over run must not release its vmid allocation")
	}
	// run 必须还停在 running：写终态的是接管方，我们什么都不能改。
	rows, rerr := fx.st.ListRuns(ctx, "p1", 10)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if len(rows) != 1 || rows[0].State != "running" {
		t.Fatalf("runs = %+v, want the single run still running", rows)
	}
}

// 封存写失败（DB 抖动）：身份字段没落库只是少一次缓存命中，不能因此丢掉终态。
func TestSealWriteErrorStillFinalizes(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	run := fx.submitSameSource("k-sealfail")
	fx.w.d.Hooks.SealRun = func(context.Context, string, int, string, string, string, string) (bool, error) {
		return false, errors.New("database is locked")
	}
	out, err := fx.w.RunOnce(ctx)
	if err != nil {
		t.Fatalf("seal write error must not abort finalization: %v", err)
	}
	if out.State != "done" {
		t.Fatalf("state = %s, want done", out.State)
	}
	if got, _ := fx.st.GetRun(ctx, run.ID); got.State != "done" {
		t.Fatalf("run state = %s, want done", got.State)
	}
}

// allocationReleased 断言本 run 名下不再有未释放的 vmid 预留。
func (fx *workerFx) allocationReleased(ctx context.Context) bool {
	fx.t.Helper()
	allocs, err := fx.st.Allocations(ctx, fx.w.cfg.Cluster)
	if err != nil {
		fx.t.Fatal(err)
	}
	if len(allocs) == 0 {
		return true
	}
	var ids []string
	for _, a := range allocs {
		ids = append(ids, a.RunID+"@"+strconv.Itoa(a.VMID))
	}
	fx.t.Logf("live allocations: %v", ids)
	return false
}

// 常驻循环的错误政策：被接管不能让 worker 退出（那会让队列停摆）。
func TestLoopFatalPolicy(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"shutdown", context.Canceled, false},
		{"wrapped shutdown", fmt.Errorf("attempt: %w", context.Canceled), false},
		{"taken over", fmt.Errorf("%w: seal run x", ErrTakenOver), false},
		{"real fault", errors.New("database is corrupt"), true},
	}
	for _, c := range cases {
		if got := loopFatal(c.err); got != c.want {
			t.Errorf("%s: loopFatal(%v) = %v, want %v", c.name, c.err, got, c.want)
		}
	}
}
