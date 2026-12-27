package worker

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// 降级只有很一个 bool 时，运维（和 agent）只能知道「坏了」，不知道「坏在哪」：
// 宿主 ssh 超时、存储读失败、还是别的。原因必须跟着降级态一起活着：失败时写上、
// 再次失败时换成最新的那条、恢复时清掉。
func TestDegradedReasonTracksReconcileError(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	if got := fx.w.DegradedReason(); got != "" {
		t.Fatalf("healthy worker reason = %q, want empty", got)
	}

	fx.tr.listErr = errors.New("QmList: ssh qm-list failed: exit status 255 (stderr: Timeout, server 198.51.100.9 not responding.)")
	if _, err := fx.w.RunOnce(ctx); err != nil {
		t.Fatalf("round 1: %v", err)
	}
	if got := fx.w.DegradedReason(); !strings.Contains(got, "not responding") {
		t.Fatalf("reason after ssh timeout = %q, want it to carry the ssh failure", got)
	}

	// 原因会变：上一轮的错不是这一轮的现状。降级期间每轮收敛失败都要刷新。
	fx.tr.listErr = errors.New("QmList: exit status 255: Connection refused")
	fx.advance(2 * time.Minute)
	if _, err := fx.w.RunOnce(ctx); err != nil {
		t.Fatalf("round 2: %v", err)
	}
	if got := fx.w.DegradedReason(); !strings.Contains(got, "Connection refused") {
		t.Fatalf("reason after a different failure = %q, want the newer error", got)
	}

	// 恢复后必须清掉，否则健康机器上还挂着一条过期原因。
	fx.tr.listErr = nil
	fx.advance(2 * time.Minute)
	if _, err := fx.w.RunOnce(ctx); err != nil {
		t.Fatalf("recovery round: %v", err)
	}
	if fx.w.Degraded() {
		t.Fatal("worker must be healthy after a successful reconcile")
	}
	if got := fx.w.DegradedReason(); got != "" {
		t.Fatalf("reason after recovery = %q, want empty", got)
	}
}
