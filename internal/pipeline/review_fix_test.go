package pipeline

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// 评审 P0：worker 预留的 VMID 已被 PVE 上别的 VM 占用时，绝不能 clone/teardown 它。
func TestAllocatedVMIDOccupiedIsNotUsed(t *testing.T) {
	fx := newRunFx(t)
	fx.w.VMs[930] = &fwVM{status: "stopped", desc: "someone else's vm"}
	fx.d.AllocVM = func(context.Context) (int, error) { return 930, nil }

	v, code := fx.run(t, RunOptions{})
	if code != 20 || v.Status != "failed" || v.FailureClass == nil || *v.FailureClass != "infra_failed" {
		t.Fatalf("code=%d status=%s class=%v, want infra_failed/20", code, v.Status, v.FailureClass)
	}
	if v.ErrorKind == nil || !strings.Contains(*v.ErrorKind, "occupied") {
		t.Fatalf("errorKind=%v, want mention of occupied vmid", v.ErrorKind)
	}
	for _, c := range fx.w.Calls {
		switch c {
		case "shutdown", "stop", "destroy", "clone", "set-protection":
			t.Fatalf("foreign VM at 930 was touched: calls=%v", fx.w.Calls)
		}
	}
	if _, still := fx.w.VMs[930]; !still {
		t.Fatal("foreign VM at 930 was destroyed")
	}
}

// teardown 入口必须核验 HMAC 标记；标记不属于本 run 时拒绝一切破坏性操作。
func TestTeardownRefusesForeignMarker(t *testing.T) {
	fx := newRunFx(t)
	fx.w.VMs[931] = &fwVM{status: "stopped", desc: RunMarker(fx.hmacKey, "other-run", 931, time.Now())}

	cu, err := doTeardown(context.Background(), fx.d, 931, "my-run")
	if err == nil || !strings.Contains(err.Error(), "ownership") {
		t.Fatalf("err=%v, want ownership refusal", err)
	}
	if cu.Destroyed {
		t.Fatal("destroyed=false expected when ownership refused")
	}
	if _, still := fx.w.VMs[931]; !still {
		t.Fatal("foreign VM was destroyed despite marker mismatch")
	}
	for _, c := range fx.w.Calls {
		if c == "destroy" || c == "stop" || c == "shutdown" {
			t.Fatalf("destructive call on foreign VM: %v", fx.w.Calls)
		}
	}
}

// config 读不到（传输错误 ≠ config 消失）时无法证明归属：拒绝销毁。
func TestTeardownRefusesWhenOwnershipUnverifiable(t *testing.T) {
	fx := newRunFx(t)
	fx.w.VMs[933] = &fwVM{status: "stopped", desc: RunMarker(fx.hmacKey, "my-run", 933, time.Now())}
	fx.w.ConfigErr = map[int]error{933: errors.New("ssh: connection reset")}

	cu, err := doTeardown(context.Background(), fx.d, 933, "my-run")
	if err == nil || !strings.Contains(err.Error(), "ownership") {
		t.Fatalf("err=%v, want ownership probe error", err)
	}
	if cu.Destroyed {
		t.Fatal("must not claim destroyed when config read failed")
	}
	if _, still := fx.w.VMs[933]; !still {
		t.Fatal("VM touched despite unverifiable config")
	}
}

// destroy 成功但存储内容查询失败：卷残留无法核验 → destroyed 必须保持 false。
func TestTeardownResidueCheckFailureIsNotDestroyed(t *testing.T) {
	fx := newRunFx(t)
	fx.w.VMs[934] = &fwVM{status: "stopped", desc: RunMarker(fx.hmacKey, "my-run", 934, time.Now())}
	fx.w.PveshErr = errors.New("pvesh timeout")

	cu, err := doTeardown(context.Background(), fx.d, 934, "my-run")
	if err == nil || !strings.Contains(err.Error(), "residue") {
		t.Fatalf("err=%v, want residue-check error", err)
	}
	if cu.Destroyed {
		t.Fatal("destroyed=true claimed although volume residue could not be verified")
	}
}
