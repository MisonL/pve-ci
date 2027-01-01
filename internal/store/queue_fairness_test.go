package store

import (
	"context"
	"testing"
	"time"
)

// 有效优先级打平时必须先来先服务。`NextQueued` 的 SQL 没有 ORDER BY，取队首用的是
// 严格 `>` 的第一个最大值——而 priority 在服务端提交路径上恒为 0，同一小时内到达的
// 多条 run 有效优先级完全相同，此时谁先跑就取决于 SQLite 的扫描顺序（即入库顺序）。
// 本用例刻意把「该先跑的」后入库，让扫描顺序与公平性相反。

func TestNextQueuedTiesResolveOldestFirst(t *testing.T) {
	now := time.Unix(1781000000, 0)
	s := openTempAt(t, now)
	ctx := context.Background()

	later := mkRun(runB)
	later.Priority, later.RequestHash = 0, "rh-later"
	earlier := mkRun(runA)
	earlier.Priority, earlier.RequestHash = 0, "rh-earlier"
	// 入库顺序：runB 在前（无序扫描会先看到它），但它排队更短。
	if _, _, err := s.CreateRun(ctx, later); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CreateRun(ctx, earlier); err != nil {
		t.Fatal(err)
	}
	// 两条都落在同一个 aging 小时桶里（30 分钟与 10 分钟都取整为 0 小时），eff 相同。
	for id, age := range map[string]time.Duration{runA: 30 * time.Minute, runB: 10 * time.Minute} {
		if _, err := s.db.ExecContext(ctx, `UPDATE runs SET created_at=? WHERE id=?`,
			now.Add(-age).UnixNano(), id); err != nil {
			t.Fatal(err)
		}
	}

	r, err := s.NextQueued(ctx, "c1", now)
	if err != nil {
		t.Fatal(err)
	}
	if r.ID != runA {
		t.Fatalf("打平时必须取排队更久的 %s，实际取到 %s（扫描顺序赢了公平性）", runA, r.ID)
	}
	if r.EffectivePriority != 0 {
		t.Fatalf("EffectivePriority = %d, want 0（同一小时桶内）", r.EffectivePriority)
	}
}

// 打平取最旧，但不能盖过真正的优先级差：高优先级刚提交的仍要赢过老的低优先级队首，
// 只要 aging 还没追平。这条防止把 ORDER BY 写成按 created_at 直接排序（那会让
// 优先级失效——排序必须在「eff 相同」时才用 created_at 决胜）。
func TestNextQueuedTieBreakDoesNotOverridePriority(t *testing.T) {
	now := time.Unix(1781000000, 0)
	s := openTempAt(t, now)
	ctx := context.Background()

	oldLow := mkRun(runA)
	oldLow.Priority, oldLow.RequestHash = 0, "rh-old-low"
	newHigh := mkRun(runB)
	newHigh.Priority, newHigh.RequestHash = 5, "rh-new-high"
	if _, _, err := s.CreateRun(ctx, oldLow); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CreateRun(ctx, newHigh); err != nil {
		t.Fatal(err)
	}
	// runA 排了 2 小时（eff=2），runB 刚提交（eff=5）——优先级必须赢。
	if _, err := s.db.ExecContext(ctx, `UPDATE runs SET created_at=? WHERE id=?`,
		now.Add(-2*time.Hour).UnixNano(), runA); err != nil {
		t.Fatal(err)
	}
	if r, err := s.NextQueued(ctx, "c1", now); err != nil || r.ID != runB {
		t.Fatalf("eff 5 必须赢过 eff 2: got %v err %v", r, err)
	}
	// 再过 8 小时：runA 的 eff 到 10（0+10），runB 是 5+8=13 也被截到 10 —— 只有在
	// 封顶造成打平之后，才轮到「更旧的先跑」这条决胜规则。
	if r, err := s.NextQueued(ctx, "c1", now.Add(8*time.Hour)); err != nil || r.ID != runA {
		t.Fatalf("封顶打平后应换更旧的 runA 先跑: got %v err %v", r, err)
	}
}
