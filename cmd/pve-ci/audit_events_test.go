package main

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/store"
)

// v3 server 模式把 run 生命周期放在 ci.db：audit 必须从这里取窗口，
// 否则所有 root 会话都会被报成 unledgered。
func TestAuditEventsPreferServerStore(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "ci.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateCluster(ctx, "c1", "node"); err != nil {
		t.Fatal(err)
	}
	run, _, err := st.CreateRun(ctx, store.CreateRunParams{
		ID: "20261216T010101-p1-abcd", Project: "p1", Actor: "a", Cluster: "c1", PreKey: "pk",
		TarSHA: "t", ContentSHA: "c", ConfigSHA: "g", FlagsJSON: "{}",
		IdempotencyKey: "k1", RequestHash: "rh", Priority: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.TransitionRun(ctx, run.ID, "queued", "running", run.Epoch); err != nil {
		t.Fatal(err)
	}
	cur, err := st.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendEvent(ctx, store.Event{RunID: run.ID, Epoch: cur.Epoch, Type: "log", At: time.Now(), Data: []byte("{}")}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.TransitionRun(ctx, run.ID, "running", "done", cur.Epoch); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	events, err := auditEvents(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	var created, final bool
	for _, ev := range events {
		switch ev.Type {
		case "run_created":
			created = true
		case "verdict_final":
			final = true
		}
	}
	if !created || !final {
		t.Fatalf("windows must come from ci.db runs: created=%v final=%v events=%d", created, final, len(events))
	}
}

// unreachable 的 run 也要闭窗：保持 open 会让之后所有 root 会话都被判 covered，审计静默失效。
func TestAuditEventsCloseUnreachableRun(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "ci.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateCluster(ctx, "c1", "node"); err != nil {
		t.Fatal(err)
	}
	run, _, err := st.CreateRun(ctx, store.CreateRunParams{
		ID: "20261216T010101-p1-unre", Project: "p1", Actor: "a", Cluster: "c1", PreKey: "pk",
		TarSHA: "t", ContentSHA: "c", ConfigSHA: "g", FlagsJSON: "{}",
		IdempotencyKey: "k-unre", RequestHash: "rh", Priority: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.TransitionRun(ctx, run.ID, "queued", "running", run.Epoch); err != nil {
		t.Fatal(err)
	}
	cur, err := st.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.TransitionRun(ctx, run.ID, "running", "unreachable", cur.Epoch); err != nil {
		t.Fatal(err)
	}
	// unreachable 不写 finished_at：闭窗应取该 run 最后一条事件的时间，而不是创建时刻。
	lastEvent := time.Date(2026, 12, 16, 2, 0, 0, 0, time.UTC)
	if _, err := st.AppendEvent(ctx, store.Event{RunID: run.ID, Epoch: cur.Epoch, Type: "teardown_started", At: lastEvent, Data: []byte("{}")}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	events, err := auditEvents(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	var closed bool
	for _, ev := range events {
		if ev.Type == "verdict_final" && ev.RunID == run.ID {
			closed = true
			if !ev.TS.Equal(lastEvent) {
				t.Fatalf("window closed at %v, want last event time %v", ev.TS, lastEvent)
			}
		}
	}
	if !closed {
		t.Fatal("unreachable run must close its audit window")
	}
}

// ci.db 存在但没迁移（server 起过、还没 migrate）：退回账本，而不是报 no such table。
func TestAuditEventsFallBackWhenStoreUnmigrated(t *testing.T) {
	t.Setenv("PVE_CI_STATE_DIR", t.TempDir()) // 回退路径会打开本地账本：别碰真实 HOME
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "ci.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Close() // 留一个空库，不建表
	if _, err := auditEvents(context.Background(), dir); err != nil {
		t.Fatalf("unmigrated store must fall back to the ledger, got %v", err)
	}
}

// 排队中且还没有事件的 run（CreateRun 先落行、事件稍后写）不造零宽窗口：
// 那段区间确实没有 run 在执行，会话该按未记账处理。
func TestAuditEventsQueuedRunHasNoWindow(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "ci.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateCluster(ctx, "c1", "node"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.CreateRun(ctx, store.CreateRunParams{
		ID: "20261216T010101-p1-queu", Project: "p1", Actor: "a", Cluster: "c1", PreKey: "pk",
		TarSHA: "t", ContentSHA: "c", ConfigSHA: "g", FlagsJSON: "{}",
		IdempotencyKey: "k-queu", RequestHash: "rh", Priority: 1,
	}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	events, err := auditEvents(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range events {
		if ev.RunID == "20261216T010101-p1-queu" {
			t.Fatalf("queued run without events must not produce a window: %+v", ev)
		}
	}
}
