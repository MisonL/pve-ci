package store

import (
	"context"
	"testing"
	"time"
)

// P2（复评）：降级期间也要能按队列截止批量收口。
// OverdueQueued 只返回「本集群、queued、非 follower、已过 deadline」的 run；
// 无 deadline 的、未过期的、follower 与已 running 的都不在其中。
func TestOverdueQueuedSelectsOnlyExpiredIndependentRuns(t *testing.T) {
	now := time.Unix(1781000000, 0)
	s := openTempAt(t, now)
	ctx := context.Background()

	mk := func(id string, deadline time.Time) *Run {
		p := mkRun(id)
		p.Deadline = deadline
		r, _, err := s.CreateRun(ctx, p)
		if err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
		return r
	}
	overdue := mk("r-overdue", now.Add(-time.Nanosecond))
	mk("r-future", now.Add(time.Hour))
	mk("r-nodateadline", time.Time{})
	leader := mk("r-leader", time.Time{})
	attached := mk("r-attached", now.Add(-time.Hour))
	if err := s.AttachRun(ctx, attached.ID, leader.ID); err != nil {
		t.Fatalf("attach: %v", err)
	}
	running := mk("r-running", now.Add(-time.Hour))
	if _, err := s.TransitionRun(ctx, running.ID, "queued", "running", running.Epoch); err != nil {
		t.Fatalf("transition: %v", err)
	}
	// 别的集群不受影响。
	other := mkRun("r-othercluster")
	other.Cluster = "c2"
	other.Deadline = now.Add(-time.Hour)
	if _, _, err := s.CreateRun(ctx, other); err != nil {
		t.Fatalf("create other: %v", err)
	}

	got, err := s.OverdueQueued(ctx, "c1", now)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != overdue.ID {
		t.Fatalf("overdue queued = %s, want only %s", runIDs(got), overdue.ID)
	}
}

func runIDs(runs []*Run) []string {
	out := make([]string, 0, len(runs))
	for _, r := range runs {
		out = append(out, r.ID)
	}
	return out
}
