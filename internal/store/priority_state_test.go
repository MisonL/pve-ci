package store

import (
	"context"
	"testing"
	"time"
)

// 抬升 leader 优先级必须与「它还在排队」这一判断原子化。coalesce 路径在 Go 层先读
// ActiveRunByKey 拿到 leader 快照，再调 RaisePriority；两次调用之间 worker 完全可以把
// leader 领走开跑。那时 UPDATE 若只判 priority，就会改到一条 running run 的 priority——
// 而 running run 的 priority 不参与选取，回显给用户的只是一个对调度无效的数
// （注释里声称不会发生的那件事，恰恰是本用例要钉住的）。

func TestRaisePrioritySkipsStartedLeader(t *testing.T) {
	now := time.Unix(1781000000, 0)
	s := openTempAt(t, now)
	ctx := context.Background()

	p := mkRun(runA)
	p.Priority, p.RequestHash = 0, "rh-a"
	if _, _, err := s.CreateRun(ctx, p); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE runs SET state='running' WHERE id=?`, runA); err != nil {
		t.Fatal(err)
	}

	// 抬升应当什么也不改（该轮已经开始，优先级无从生效），并且不能报错——
	// 报错会让 worker 把一次成功的提交说成失败。
	if err := s.RaisePriority(ctx, runA, 7); err != nil {
		t.Fatalf("raise on a started leader: err = %v, want nil (no-op)", err)
	}
	got, err := s.GetRun(ctx, runA)
	if err != nil {
		t.Fatal(err)
	}
	if got.Priority != 0 {
		t.Errorf("started leader priority = %d, want 0 (must not be raised)", got.Priority)
	}
	if got.State != "running" {
		t.Errorf("state = %q, want running (raise must not touch state)", got.State)
	}
}

// 反向护栏：别把正常路径堵死——还在排队的 leader 照常抬升。
func TestRaisePriorityStillMovesQueuedLeader(t *testing.T) {
	now := time.Unix(1781000000, 0)
	s := openTempAt(t, now)
	ctx := context.Background()

	p := mkRun(runA)
	p.Priority, p.RequestHash = 0, "rh-a"
	if _, _, err := s.CreateRun(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := s.RaisePriority(ctx, runA, 7); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetRun(ctx, runA)
	if err != nil {
		t.Fatal(err)
	}
	if got.Priority != 7 {
		t.Errorf("queued leader priority = %d, want 7", got.Priority)
	}
}
