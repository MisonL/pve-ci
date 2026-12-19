package worker

import (
	"context"
	"encoding/json"
	"testing"
)

// P1（复评）：失败关闭的最终一环——陈旧 owner 的 finalize 不能覆盖接管者的 verdict，
// 也不能把陈旧 verdict 复制给 follower（epoch CAS 已经挡住了状态迁移，但 verdict 写入
// 此前是无条件 UPDATE）。
func TestStaleOwnerFinalizeDoesNotClobberAdoptedRun(t *testing.T) {
	fx := newWorkerFx(t)
	ctx := context.Background()
	leader := fx.submitSameSource("k-lead")
	follower := fx.submitSameSource("k-follow")
	if follower.AttachedTo != leader.ID {
		t.Fatalf("follower.AttachedTo = %q, want %q", follower.AttachedTo, leader.ID)
	}
	running, err := fx.st.TransitionRun(ctx, leader.ID, "queued", "running", leader.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	// 接管者（协作方）已把 run 收口为 aborted 并释放：epoch 前进、状态 done。
	adopterRaw := []byte(`{"status":"failed","failureClass":"aborted","cleanup":{"destroyed":true}}`)
	if _, ok, err := fx.st.FinalizeRun(ctx, leader.ID, "running", running.Epoch, adopterRaw); err != nil || !ok {
		t.Fatalf("adopter finalize: ok=%v err=%v", ok, err)
	}
	// 陈旧 owner 醒来收尾：必须被拒绝，且不碰 verdict、不复制给 follower。
	staleRaw := []byte(`{"status":"failed","failureClass":"infra_failed","errorKind":"context canceled"}`)
	out, err := fx.w.finalizeRunning(ctx, running, staleRaw)
	if err != nil {
		t.Fatalf("stale finalize must not error: %v", err)
	}
	got, err := fx.st.GetRun(ctx, leader.ID)
	if err != nil {
		t.Fatal(err)
	}
	var v map[string]any
	if err := json.Unmarshal(got.VerdictJSON, &v); err != nil {
		t.Fatalf("verdict json: %v (%s)", err, got.VerdictJSON)
	}
	if v["failureClass"] != "aborted" {
		t.Fatalf("stale owner clobbered verdict: failureClass=%v want aborted", v["failureClass"])
	}
	if out.State != "done" {
		t.Fatalf("outcome state = %q, want the actual terminal state done", out.State)
	}
	f, err := fx.st.GetRun(ctx, follower.ID)
	if err != nil {
		t.Fatal(err)
	}
	if f.State != "queued" {
		t.Fatalf("stale owner must not finalize followers; follower state=%q verdict=%s", f.State, f.VerdictJSON)
	}
}
