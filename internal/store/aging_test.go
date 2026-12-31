package store

import (
	"context"
	"testing"
	"time"
)

// 队列公平性全靠 NextQueued 里这一条公式：eff = Priority + 已排队小时数，上限 10。
// 一期是串行 lane（maxParallel=1），选错队首就是把别人的回归推后一整轮；
// 而此前没有任何测试断言过优先级或 aging（计划 Task 7 Step 4 的覆盖清单里列了 aging）。

// 同一时刻入队按优先级；排得更久的低优先级 run 应当靠 aging 反超。
func TestNextQueuedAgingOvertakesHigherPriority(t *testing.T) {
	now := time.Unix(1781000000, 0)
	s := openTempAt(t, now)
	ctx := context.Background()

	low := mkRun(runA)
	low.Priority, low.RequestHash = 0, "rh-low"
	high := mkRun(runB)
	high.Priority, high.RequestHash = 5, "rh-high"
	if _, _, err := s.CreateRun(ctx, low); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CreateRun(ctx, high); err != nil {
		t.Fatal(err)
	}

	if r, err := s.NextQueued(ctx, "c1", now); err != nil || r.ID != runB {
		t.Fatalf("同一时刻入队必须按优先级取队首: got %v err %v", r, err)
	}

	// 把低优先级那条的排队时间回拨 6 小时：aging=6 超过对方的 5，队首换人。
	if _, err := s.db.ExecContext(ctx, `UPDATE runs SET created_at=? WHERE id=?`,
		now.Add(-6*time.Hour).UnixNano(), runA); err != nil {
		t.Fatal(err)
	}
	r, err := s.NextQueued(ctx, "c1", now)
	if err != nil || r.ID != runA {
		t.Fatalf("排了 6 小时的 run 必须反超: got %v err %v", r, err)
	}
	if r.EffectivePriority != 6 {
		t.Fatalf("EffectivePriority = %d, want 6（0 + 6 小时）", r.EffectivePriority)
	}
}

// aging 有上限：排了 50 小时也只能到 10，不会把有效优先级撑成无界。
func TestNextQueuedAgingIsCappedAtTen(t *testing.T) {
	now := time.Unix(1781000000, 0)
	s := openTempAt(t, now)
	ctx := context.Background()

	stale := mkRun(runA)
	stale.Priority, stale.RequestHash = 0, "rh-stale"
	fresh := mkRun(runB)
	fresh.Priority, fresh.RequestHash = 9, "rh-fresh"
	if _, _, err := s.CreateRun(ctx, stale); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CreateRun(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE runs SET created_at=? WHERE id=?`,
		now.Add(-50*time.Hour).UnixNano(), runA); err != nil {
		t.Fatal(err)
	}

	r, err := s.NextQueued(ctx, "c1", now)
	if err != nil || r.ID != runA {
		t.Fatalf("长等队的 run 仍应优先: got %v err %v", r, err)
	}
	if r.EffectivePriority != 10 {
		t.Fatalf("EffectivePriority = %d, want 10（aging 必须截在 10）", r.EffectivePriority)
	}
}
