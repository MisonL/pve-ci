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

// follower 在 Submit 建 run 与挂靠之间可能已被 worker 领走开跑（AttachRun 此前只判
// attached_to=”，不判 follower 自己的 state）。那时再挂成 follower 会让它既自己跑完、
// 又被当作 leader 的复制对象——重复执行。现在挂不上就按独立 run 继续。
func TestAttachRunRefusesStartedFollower(t *testing.T) {
	now := time.Unix(1781000000, 0)
	s := openTempAt(t, now)
	ctx := context.Background()
	leader := mkRun(runA)
	leader.RequestHash = "rh-leader"
	follower := mkRun(runB)
	follower.RequestHash = "rh-follower"
	if _, _, err := s.CreateRun(ctx, leader); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CreateRun(ctx, follower); err != nil {
		t.Fatal(err)
	}
	// follower 已被领取开跑
	if _, err := s.db.ExecContext(ctx, `UPDATE runs SET state='running' WHERE id=?`, runB); err != nil {
		t.Fatal(err)
	}
	if err := s.AttachRun(ctx, runB, runA); !errors.Is(err, ErrStateConflict) {
		t.Fatalf("attaching a started follower: err = %v, want ErrStateConflict", err)
	}
	got, err := s.GetRun(ctx, runB)
	if err != nil {
		t.Fatal(err)
	}
	if got.AttachedTo != "" || got.State != "running" {
		t.Fatalf("started follower must stay independent: attachedTo=%q state=%q", got.AttachedTo, got.State)
	}
	// 仍在排队的 follower 照常可挂（别把正常合并路径堵死）
	third := mkRun("20261216T010203-demo-othr")
	third.RequestHash = "rh-third"
	if _, _, err := s.CreateRun(ctx, third); err != nil {
		t.Fatal(err)
	}
	if err := s.AttachRun(ctx, third.ID, runA); err != nil {
		t.Fatalf("queued follower must still attach: %v", err)
	}
}
