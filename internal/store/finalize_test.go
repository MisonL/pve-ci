package store

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

// 接管后的陈旧 owner 不得覆盖接管者写下的 verdict：
// FinalizeRun 把「running→done + 写 verdict」做成一条按 epoch CAS 的 UPDATE。
func TestFinalizeRunGuardsStateAndEpoch(t *testing.T) {
	now := time.Unix(1781000000, 0)
	s := openTempAt(t, now)
	ctx := context.Background()
	r, _, err := s.CreateRun(ctx, mkRun(runA))
	if err != nil {
		t.Fatal(err)
	}
	running, err := s.TransitionRun(ctx, r.ID, "queued", "running", r.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	adopter := []byte(`{"status":"failed","failureClass":"aborted"}`)
	done, ok, err := s.FinalizeRun(ctx, r.ID, "running", running.Epoch, adopter)
	if err != nil || !ok {
		t.Fatalf("finalize: ok=%v err=%v", ok, err)
	}
	if done.State != "done" || done.Epoch != running.Epoch+1 {
		t.Fatalf("done = %+v", done)
	}
	var v map[string]any
	if err := json.Unmarshal(done.VerdictJSON, &v); err != nil || v["failureClass"] != "aborted" {
		t.Fatalf("verdict = %s err=%v", done.VerdictJSON, err)
	}
	// 陈旧 owner（同一 running epoch，但状态已被接管成 done）再来收口：必须拒绝且不改 verdict。
	stale := []byte(`{"status":"failed","failureClass":"infra_failed","errorKind":"context canceled"}`)
	cur, ok2, err := s.FinalizeRun(ctx, r.ID, "running", running.Epoch, stale)
	if err != nil {
		t.Fatal(err)
	}
	if ok2 {
		t.Fatal("stale owner must not finalize: run is no longer running at that epoch")
	}
	if cur == nil || cur.State != "done" {
		t.Fatalf("cur = %+v", cur)
	}
	var v2 map[string]any
	if err := json.Unmarshal(cur.VerdictJSON, &v2); err != nil || v2["failureClass"] != "aborted" {
		t.Fatalf("stale finalize clobbered verdict: %s", cur.VerdictJSON)
	}
	// epoch 匹配但状态不对（例如仍在 queued）同样拒绝。
	r2, _, err := s.CreateRun(ctx, func() CreateRunParams { p := mkRun(runB); return p }())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok3, err := s.FinalizeRun(ctx, r2.ID, "running", r2.Epoch, stale); err != nil || ok3 {
		t.Fatalf("wrong state must be refused: ok=%v err=%v", ok3, err)
	}
}
