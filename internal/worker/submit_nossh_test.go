package worker

import (
	"context"
	"errors"
	"testing"
)

// K-P2（复评）：Submit 计算 preKey 不得依赖宿主实况。spec §13.1 规定 preKey 只含模板的
// 逻辑选择（名称/版本约束），不含解析后的摘要；摘要只进 envFingerprint/fullKey/identity。
// 宿主不可达时提交必须照常入队（降级期「仍能收 run，只是排队等收敛」），且不得发起 QmConfig 往返。
func TestSubmitComputesPreKeyWithoutHostAccess(t *testing.T) {
	fx := newWorkerFx(t)
	ctx := context.Background()
	// 宿主不可达：任何 QmConfig 调用都会失败。
	fx.tr.configErrs[899] = errors.New("QmConfig: ssh: connect to host pve-node-1 port 22: Connection timed out")
	before := fx.tr.configCalls
	run, created, err := fx.w.Submit(ctx, SubmitParams{
		Project: "p1", Actor: "u1", TarSHA: "tar1", ConfigSHA: "cfg1",
		FlagsJSON: "{}", IdempotencyKey: "k-nossh", RequestHash: "rh-k-nossh",
	})
	if err != nil {
		t.Fatalf("Submit must not depend on host reachability: %v", err)
	}
	if !created || run == nil || run.PreKey == "" {
		t.Fatalf("expected a new queued run with preKey: created=%v run=%+v", created, run)
	}
	if fx.tr.configCalls != before {
		t.Fatalf("Submit must not call QmConfig for preKey: %d round-trip(s)", fx.tr.configCalls-before)
	}
}

// 降级态（宿主不可达、收敛失败）下服务仍必须能收 run 入队；等宿主恢复后由下一轮收敛认领。
func TestSubmitSucceedsWhileDegraded(t *testing.T) {
	fx := newWorkerFx(t)
	ctx := context.Background()
	sshErr := errors.New("QmList: ssh: connect to host pve-node-1 port 22: Connection timed out")
	fx.tr.listErr = sshErr
	fx.tr.configErrs[899] = sshErr
	if _, err := fx.w.RunOnce(ctx); err != nil {
		t.Fatalf("degraded round must not error: %v", err)
	}
	if !fx.w.Degraded() {
		t.Fatal("worker must be degraded after reconcile failure")
	}
	run, _, err := fx.w.Submit(ctx, SubmitParams{
		Project: "p1", Actor: "u1", TarSHA: "tar1", ConfigSHA: "cfg1",
		FlagsJSON: "{}", IdempotencyKey: "k-degraded-submit", RequestHash: "rh-kds",
	})
	if err != nil {
		t.Fatalf("degraded worker must still accept runs: %v", err)
	}
	if run.State != "queued" {
		t.Fatalf("state = %s, want queued", run.State)
	}
}
