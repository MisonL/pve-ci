package store

import (
	"context"
	"testing"
	"time"
)

// 删除项目前必须能看到「这次会带走什么」：spec 对不可逆动作用的口径是
// 「预览 → 证明 → 执行」（reap/vm destroy 都是这个形状），project delete 此前只有确认门。

func TestProjectImpactCounts(t *testing.T) {
	now := time.Unix(1781000000, 0)
	s := openTempAt(t, now)
	ctx := context.Background()

	if err := s.CreateProject(ctx, "imp", "Impact"); err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{runA, runB} {
		p := mkRun(id)
		p.Project = "imp"
		p.RequestHash = "rh-imp-" + id
		p.IdempotencyKey = "k-imp-" + id
		if _, _, err := s.CreateRun(ctx, p); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			// 一条结算、一条仍排队：只有排队那条算「会被连带删掉的非终态 run」。
			if _, err := s.db.ExecContext(ctx, `UPDATE runs SET state='done' WHERE id=?`, id); err != nil {
				t.Fatal(err)
			}
		}
	}
	// 别的项目的同名度量不能被算进来。
	other := mkRun("20261216T010203-demo-othr")
	other.Project = "demo"
	other.RequestHash = "rh-other"
	other.IdempotencyKey = "k-other"
	if _, _, err := s.CreateRun(ctx, other); err != nil {
		t.Fatal(err)
	}
	if err := s.PutCIConfig(ctx, "imp", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "2", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.PutSnapshot(ctx, SnapshotRow{Project: "imp", TarSHA: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		ContentSHA: "cccc", Actor: "admin", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}

	imp, err := s.ProjectImpact(ctx, "imp")
	if err != nil {
		t.Fatal(err)
	}
	if imp.Project != "imp" || imp.Runs != 2 || imp.NonTerminalRuns != 1 {
		t.Fatalf("impact = %+v, want runs 2 / nonTerminal 1", imp)
	}
	if imp.CIConfigs != 1 || imp.SourceSnapshots != 1 {
		t.Fatalf("impact = %+v, want 1 config and 1 snapshot", imp)
	}
	if imp.Tokens != 0 || imp.IdempotencyKeys != 2 {
		t.Fatalf("impact = %+v, want 0 tokens and 2 idempotency keys (one per submit)", imp)
	}
	// 不存在的项目要报 ErrNotFound，让 handler 回 404 而不是回一份全零报告。
	if _, err := s.ProjectImpact(ctx, "nope"); err != ErrNotFound {
		t.Fatalf("missing project err = %v, want ErrNotFound", err)
	}
}

// 并发删除落在「检查项目存在」与「数级联行数」之间时，旧写法会返回一份**全零预览**
// 而不是报错——读起来像「这项目没历史」，实际是它已经没了（机器评审指出）。
// 存在性与计数同事务后，删除一旦提交就必须报 ErrNotFound。
func TestProjectImpactAfterDeleteIsNotFound(t *testing.T) {
	now := time.Unix(1781000000, 0)
	s := openTempAt(t, now)
	ctx := context.Background()
	if err := s.CreateProject(ctx, "gone", "gone"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CreateRun(ctx, mkRun(runA)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ProjectImpact(ctx, "gone"); err != nil {
		t.Fatalf("impact before delete: %v", err)
	}
	if err := s.DeleteProject(ctx, "gone"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := s.ProjectImpact(ctx, "gone"); err != ErrNotFound {
		t.Fatalf("impact after delete err = %v, want ErrNotFound（不得回全零预览）", err)
	}
}
