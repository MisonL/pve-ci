package pipeline

import (
	"context"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/ledger"
	"github.com/MisonL/pve-ci/internal/pvetransport"
)

const upidDestroy912 = "UPID:pve-node-1:1:2:3:qmdestroy:912:root@pam:"

func cleanDestroyFake() *pvetransport.Fake {
	return pvetransport.NewFake().
		On("QmList", []pvetransport.VMRow{}, nil).
		On("TaskStatus", []byte(`{"status":"stopped"}`), nil).
		On("PveshGet", storageJSON("local-lvm:vm-100-disk-0"), nil)
}

func destroyedEvents(t *testing.T, l *ledger.Ledger) int {
	t.Helper()
	evs, err := l.Events()
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, ev := range evs {
		if ev.Type == ledger.TypeDestroyed {
			n++
		}
	}
	return n
}

// VM 不在场且销毁证明成立后必须写 lost 收口：否则 run 永远非终态，
// 每轮 lease 到期都会被重新核算、重复写 destroyed。
func TestReconcileIssuedDestroyTerminalizesRun(t *testing.T) {
	l, _, clk := newLedger(t)
	seedRun(t, l, ledger.TypeRunCreated, map[string]any{"ttl": "60s"})
	seedRun(t, l, ledger.TypeVMIDAllocated, map[string]any{"vmid": 912})
	seedRun(t, l, ledger.TypeDestroyIssued, map[string]any{
		"vmid": 912, "volids": []any{"local-lvm:vm-912-disk-0"}, "upid": upidDestroy912,
	})
	clk.wall = clk.wall.Add(10 * time.Minute)

	if _, err := Reconcile(context.Background(), cleanDestroyFake(), l, clk, testConfig(), testKey(t)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	v, _ := l.View()
	rs := v.Runs[testRunID]
	if !rs.Terminal || rs.Status != "lost" {
		t.Fatalf("destroyed run must be terminalized as lost, got status=%s terminal=%v", rs.Status, rs.Terminal)
	}
	if _, still := v.VMIDsAllocated[912]; still {
		t.Fatal("vmid 912 must be freed")
	}
	// 第二轮不得再对已终态 run 动手/多写事件
	if _, err := Reconcile(context.Background(), cleanDestroyFake(), l, clk, testConfig(), testKey(t)); err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	if n := destroyedEvents(t, l); n != 1 {
		t.Fatalf("destroyed events = %d, want 1", n)
	}
}

// 上一轮已写 destroyed 但没来得及写 lost（崩溃窗）：下一轮只补 lost，不重复写销毁证明。
func TestReconcileDestroyedRunWithoutLostGetsLostOnce(t *testing.T) {
	l, _, clk := newLedger(t)
	seedRun(t, l, ledger.TypeRunCreated, map[string]any{"ttl": "60s"})
	seedRun(t, l, ledger.TypeVMIDAllocated, map[string]any{"vmid": 912})
	seedRun(t, l, ledger.TypeDestroyIssued, map[string]any{
		"vmid": 912, "volids": []any{"local-lvm:vm-912-disk-0"}, "upid": upidDestroy912,
	})
	seedRun(t, l, ledger.TypeDestroyed, map[string]any{"vmid": 912})
	clk.wall = clk.wall.Add(10 * time.Minute)

	if _, err := Reconcile(context.Background(), cleanDestroyFake(), l, clk, testConfig(), testKey(t)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	v, _ := l.View()
	if rs := v.Runs[testRunID]; !rs.Terminal || rs.Status != "lost" {
		t.Fatalf("status=%s terminal=%v, want lost/terminal", rs.Status, rs.Terminal)
	}
	if n := destroyedEvents(t, l); n != 1 {
		t.Fatalf("destroyed events = %d, want 1 (no duplicate proof)", n)
	}
}

// 终态 run 也可能留下没核完的销毁（reap 已 destroy 但崩溃在写 destroyed 之前）：
// vmid 仍占着分配。必须补核 thin 残留后写 destroyed 释放；有残留则报告并保持分配。
func TestTerminalRunLeftoverDestroyIsReconciled(t *testing.T) {
	seed := func(t *testing.T) (*ledger.Ledger, *fakeClock) {
		t.Helper()
		l, _, clk := newLedger(t)
		seedRun(t, l, ledger.TypeRunCreated, map[string]any{"ttl": "60s"})
		seedRun(t, l, ledger.TypeVMIDAllocated, map[string]any{"vmid": 912})
		seedRun(t, l, ledger.TypeVerdictFinal, map[string]any{"status": "passed"})
		seedRun(t, l, ledger.TypeDestroyIssued, map[string]any{
			"vmid": 912, "volids": []any{"local-lvm:vm-912-disk-0"}, "by": "reap",
		})
		clk.wall = clk.wall.Add(10 * time.Minute)
		return l, clk
	}

	t.Run("clean-thin-releases-vmid", func(t *testing.T) {
		l, clk := seed(t)
		rep, err := Reconcile(context.Background(), cleanDestroyFake(), l, clk, testConfig(), testKey(t))
		if err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if len(rep.Freed) != 1 || rep.Freed[0] != testRunID {
			t.Fatalf("freed = %v, want [%s]", rep.Freed, testRunID)
		}
		v, _ := l.View()
		if _, still := v.VMIDsAllocated[912]; still {
			t.Fatal("vmid 912 must be freed after verified leftover destroy")
		}
		if n := destroyedEvents(t, l); n != 1 {
			t.Fatalf("destroyed events = %d, want 1", n)
		}
	})

	t.Run("residue-keeps-allocation", func(t *testing.T) {
		l, clk := seed(t)
		f := pvetransport.NewFake().
			On("QmList", []pvetransport.VMRow{}, nil).
			On("TaskStatus", []byte(`{"status":"stopped"}`), nil).
			On("PveshGet", storageJSON("local-lvm:vm-912-disk-0"), nil)
		rep, err := Reconcile(context.Background(), f, l, clk, testConfig(), testKey(t))
		if err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if len(rep.Residues[testRunID]) == 0 {
			t.Fatalf("residue must be reported for terminal run: %+v", rep.Residues)
		}
		v, _ := l.View()
		if _, still := v.VMIDsAllocated[912]; !still {
			t.Fatal("residue must keep vmid 912 allocated")
		}
		if n := destroyedEvents(t, l); n != 0 {
			t.Fatalf("destroyed events = %d, want 0 while residue exists", n)
		}
	})
}
