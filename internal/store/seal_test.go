package store

import (
	"context"
	"testing"
	"time"
)

// SealRun 只按 id 匹配时，过期 owner（租约已被接管）能把已终态 run 的身份字段
// pre_key/full_key/env_fingerprint/build_env 改写成一次从未发生的构建。
// 终态与 epoch 不匹配的写入必须被拒。
func TestSealRunRefusesTerminalRunAndStaleEpoch(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1781000000, 0)
	s := openTempAt(t, now)
	if _, _, err := s.CreateRun(ctx, CreateRunParams{
		ID: runA, Project: "demo", Actor: "a", PreKey: "pk", FlagsJSON: "{}",
		IdempotencyKey: "k1", RequestHash: "rh1",
	}); err != nil {
		t.Fatal(err)
	}
	running, err := s.TransitionRun(ctx, runA, "queued", "running", 0)
	if err != nil {
		t.Fatal(err)
	}

	// 正常路径：running + epoch 匹配 → 写入成功。
	sealed, err := s.SealRun(ctx, runA, running.Epoch, "pk", "fk", "env", "go")
	if err != nil {
		t.Fatal(err)
	}
	if !sealed {
		t.Fatal("seal on a running run with a matching epoch must succeed")
	}

	// 终态 run：拒绝写入。
	if _, _, err := s.FinalizeRun(ctx, runA, "running", running.Epoch, []byte(`{"status":"passed"}`)); err != nil {
		t.Fatal(err)
	}
	sealed, err = s.SealRun(ctx, runA, running.Epoch, "pk", "fk-stale", "env-stale", "go-stale")
	if err != nil {
		t.Fatal(err)
	}
	if sealed {
		t.Fatal("seal must not write to a terminal run")
	}
	got, err := s.GetRun(ctx, runA)
	if err != nil {
		t.Fatal(err)
	}
	if got.FullKey != "fk" || got.EnvFingerprint != "env" {
		t.Fatalf("terminal run identity was overwritten: %+v", got)
	}
}

// epoch 不匹配（被接管）同样必须拒写。
func TestSealRunRefusesStaleEpoch(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1781000000, 0)
	s := openTempAt(t, now)
	if _, _, err := s.CreateRun(ctx, CreateRunParams{
		ID: runB, Project: "demo", Actor: "a", PreKey: "pk", FlagsJSON: "{}",
		IdempotencyKey: "k2", RequestHash: "rh2",
	}); err != nil {
		t.Fatal(err)
	}
	running, err := s.TransitionRun(ctx, runB, "queued", "running", 0)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := s.SealRun(ctx, runB, running.Epoch+1, "pk", "fk-stale", "env-stale", "go")
	if err != nil {
		t.Fatal(err)
	}
	if sealed {
		t.Fatal("seal must not write with a stale epoch")
	}
	got, err := s.GetRun(ctx, runB)
	if err != nil {
		t.Fatal(err)
	}
	if got.FullKey != "" {
		t.Fatalf("stale epoch wrote identity: %+v", got)
	}
}
