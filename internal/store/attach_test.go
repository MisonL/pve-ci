package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

// attached_to 链成环（数据损坏）时根遍历此前是死循环，调用方只能等 ctx 超时；
// 自身挂自身（follower==leader）此前被接受，run 从此退出 NextQueued 且无人接管。
func TestAttachRunRefusesCycles(t *testing.T) {
	now := time.Unix(1781000000, 0)
	s := openTempAt(t, now)
	ctx := context.Background()
	a, _, err := s.CreateRun(ctx, mkRun(runA))
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := s.CreateRun(ctx, mkRun(runB))
	if err != nil {
		t.Fatal(err)
	}
	c, _, err := s.CreateRun(ctx, mkRun("20261216T010203-demo-ijkl"))
	if err != nil {
		t.Fatal(err)
	}
	// 制造损坏：a→b、b→a。
	if _, err := s.db.ExecContext(ctx, `UPDATE runs SET attached_to=? WHERE id=?`, b.ID, a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE runs SET attached_to=? WHERE id=?`, a.ID, b.ID); err != nil {
		t.Fatal(err)
	}
	tctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	err = s.AttachRun(tctx, c.ID, a.ID)
	if err == nil {
		t.Fatal("attaching to a cyclic chain must be refused")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("root walk hung on cycle instead of detecting it")
	}
	got, err := s.GetRun(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.AttachedTo != "" {
		t.Fatalf("refused attach must not modify follower: attached_to=%q", got.AttachedTo)
	}

	// follower == leader：自挂后 run 永远处于 attached_to 非空、无人执行的孤儿态。
	if err := s.AttachRun(ctx, c.ID, c.ID); err == nil {
		t.Fatal("self attach must be refused")
	}
	got, err = s.GetRun(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.AttachedTo != "" {
		t.Fatalf("self attach must not modify run: attached_to=%q", got.AttachedTo)
	}
}
