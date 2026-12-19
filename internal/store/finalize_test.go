package store

import (
	"context"
	"encoding/json"
	"strings"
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

// store 写边界脱敏（Redact）必须只动敏感文本：verdict 里被功能逻辑读取的字段
// （cleanup.retainUntil 供 RetainedRunIDs 的 LIKE 检索、archive 供下载入口、
// status/failureClass 供退出码与归类）不能被任何脱敏规则改坏。
func TestFinalizeRunRedactionPreservesFunctionalVerdictFields(t *testing.T) {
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
	raw := []byte(`{"schemaVersion":2,"runId":"` + runA + `","status":"passed","action":"done",` +
		`"failureClass":null,"errorKind":"warn: host 192.0.2.77 unreachable (retried)",` +
		`"archive":"2026/12/17/20261217T010203-demo-abc1.tar.gz",` +
		`"cleanup":{"destroyed":true,"isoDeleted":true,"retainUntil":"2026-12-20T01:02:03Z"}}`)
	done, ok, err := s.FinalizeRun(ctx, r.ID, "running", running.Epoch, raw)
	if err != nil || !ok {
		t.Fatalf("finalize: ok=%v err=%v", ok, err)
	}
	if strings.Contains(string(done.VerdictJSON), "192.0.2.77") {
		t.Fatalf("sensitive IP must be redacted: %s", done.VerdictJSON)
	}
	var v struct {
		Status       string  `json:"status"`
		FailureClass *string `json:"failureClass"`
		Archive      string  `json:"archive"`
		Cleanup      struct {
			RetainUntil string `json:"retainUntil"`
		} `json:"cleanup"`
	}
	if err := json.Unmarshal(done.VerdictJSON, &v); err != nil {
		t.Fatalf("verdict must remain valid JSON: %v", err)
	}
	if v.Status != "passed" || v.Archive != "2026/12/17/20261217T010203-demo-abc1.tar.gz" ||
		v.Cleanup.RetainUntil != "2026-12-20T01:02:03Z" {
		t.Fatalf("functional fields lost in redaction: %+v (%s)", v, done.VerdictJSON)
	}
	// retainUntil 的 LIKE 检索必须仍然命中（保留现场靠这条 SQL 找 run）。
	ids, err := s.RetainedRunIDs(ctx, time.Unix(1781000000, 0))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, id := range ids {
		if id == r.ID {
			found = true
		}
	}
	if !found {
		t.Fatalf("RetainedRunIDs must still find the retained run after redaction: %v", ids)
	}
}
