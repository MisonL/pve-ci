package worker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/runner"
	"github.com/MisonL/pve-ci/internal/verdict"
)

// K-P2（复评）：runDeadline 是单 run 总预算（--run-deadline 的语义），重试共用同一个截止
// 时刻——此前每次 attempt 都 WithTimeout(runDeadline)，3 次 attempt 最坏变成 3× 预算 + 退避。
func TestRunDeadlineIsSharedAcrossAttempts(t *testing.T) {
	fx := newWorkerFx(t)
	ctx := context.Background()
	fx.w.cfg.RunDeadline = 90 * time.Second
	fx.w.d.Sleep = func(_ context.Context, d time.Duration) error { fx.advance(d); return nil }
	var budgets []time.Duration
	fx.fr.fn = func(ctx context.Context, req runner.Request) (runner.Result, error) {
		dl, ok := ctx.Deadline()
		if !ok {
			t.Errorf("attempt ctx carries no deadline")
			return runner.Result{}, errors.New("no deadline")
		}
		budgets = append(budgets, time.Until(dl))
		fx.advance(40 * time.Second) // 模拟本轮 attempt 耗时 40s
		return classVerdictResult(verdict.FCBuildInfraFailed), nil
	}
	run := fx.submitSameSource("k-budget")
	if _, err := fx.w.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	// 90s 预算：40s attempt + 30s 退避 + 20s 剩余 → 只够两轮；第三轮不再启动。
	if len(budgets) != 2 {
		t.Fatalf("attempts = %d, want 2 (90s budget, 40s/attempt, 30s backoff)", len(budgets))
	}
	if budgets[0] < 80*time.Second || budgets[0] > 90*time.Second {
		t.Fatalf("first attempt budget = %v, want ~90s", budgets[0])
	}
	if budgets[1] < 10*time.Second || budgets[1] > 21*time.Second {
		t.Fatalf("second attempt budget = %v, want ~20s (remaining after 40s attempt + 30s backoff)", budgets[1])
	}
	if n, err := fx.st.Attempts(ctx, run.ID); err != nil || n != 2 {
		t.Fatalf("recorded attempts = %d, %v; want 2", n, err)
	}
	got, err := fx.st.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "done" {
		t.Fatalf("state = %s, want done (budget exhausted is terminal)", got.State)
	}
}
