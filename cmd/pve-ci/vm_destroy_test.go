package main

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/ledger"
	"github.com/MisonL/pve-ci/internal/pvetransport"
)

type dtEpoch struct{ e uint64 }

func (d *dtEpoch) Epoch() uint64 { return d.e }

type dtClock struct{}

func (dtClock) Now() time.Time { return time.Now() }
func (dtClock) MonoNS() int64  { return 0 }

func ledgerForTest(t *testing.T) (*ledger.Ledger, *dtEpoch, string) {
	t.Helper()
	dir := t.TempDir()
	ep := &dtEpoch{e: 1}
	l, err := ledger.Open(filepath.Join(dir, "ledger.jsonl"), ep, dtClock{})
	if err != nil {
		t.Fatal(err)
	}
	return l, ep, dir
}

var goneCfg = errors.New("configuration file does not exist")

func scriptedFake(cfgErrBefore error, residue string) *pvetransport.Fake {
	f := pvetransport.NewFake()
	if cfgErrBefore != nil {
		f.On("QmConfig", nil, cfgErrBefore)
	} else {
		f.On("QmConfig", []byte("scsi0: local-lvm:vm-912-disk-0,size=8G\n"), nil)
	}
	f.On("QmDestroy", pvetransport.TaskUPID("UPID:pve-node-1:1:2:3:qmdestroy:912:root@pam:"), nil).
		On("QmConfig", nil, goneCfg).
		On("PveshGet", []byte(residue), nil)
	return f
}

// 逃生舱也必须先证明销毁落地：config 还在就声称 destroyed = 假证据。
func TestDestroyWithProofRequiresConfigGone(t *testing.T) {
	f := pvetransport.NewFake().
		On("QmConfig", []byte("scsi0: local-lvm:vm-912-disk-0,size=8G\n"), nil).
		On("QmDestroy", pvetransport.TaskUPID("UPID:x"), nil).
		On("QmConfig", []byte("scsi0: local-lvm:vm-912-disk-0,size=8G\n"), nil)
	if err := destroyWithProof(context.Background(), f, "local-lvm", 912); err == nil {
		t.Fatal("config still readable must not be reported as destroyed")
	}
}

func TestDestroyWithProofRequiresNoResidue(t *testing.T) {
	f := scriptedFake(nil, `[{"volid":"local-lvm:vm-912-disk-0"}]`)
	if err := destroyWithProof(context.Background(), f, "local-lvm", 912); err == nil {
		t.Fatal("volume residue must keep the destroy unproven")
	}
}

func TestDestroyWithProofPassesWhenClean(t *testing.T) {
	f := scriptedFake(nil, `[]`)
	if err := destroyWithProof(context.Background(), f, "local-lvm", 912); err != nil {
		t.Fatalf("clean destroy must be proven: %v", err)
	}
}

// 销毁前读不到 config（传输错误）：人工授权的逃生舱仍可动手，卷按 vm-<vmid>-disk-* 命名兜底核残留。
func TestDestroyWithProofFallsBackToVMIDNaming(t *testing.T) {
	f := scriptedFake(errors.New("ssh: connection reset"), `[]`)
	if err := destroyWithProof(context.Background(), f, "local-lvm", 912); err != nil {
		t.Fatalf("clean storage with unknown volids must pass: %v", err)
	}
	f2 := scriptedFake(errors.New("ssh: connection reset"), `[{"volid":"local-lvm:vm-912-disk-0"}]`)
	if err := destroyWithProof(context.Background(), f2, "local-lvm", 912); err == nil {
		t.Fatal("vmid-named residue must keep the destroy unproven")
	}
}

func TestDestroyWithProofPropagatesDestroyError(t *testing.T) {
	f := pvetransport.NewFake().
		On("QmConfig", []byte("scsi0: local-lvm:vm-912-disk-0\n"), nil).
		On("QmDestroy", nil, errors.New("VM 912 is running - destroy failed"))
	if err := destroyWithProof(context.Background(), f, "local-lvm", 912); err == nil {
		t.Fatal("destroy failure must be returned")
	}
}

// 记账失败不得静默：销毁已落地但账本没记上，运维必须看见（两条事件都要覆盖）。
func TestRecordEscapeHatchDestroySurfacesAppendFailure(t *testing.T) {
	for _, failAt := range []int{1, 2} {
		l, _, _ := ledgerForTest(t)
		a := &failAppender{Ledger: l, failAt: failAt, n: 0}
		if err := recordEscapeHatchDestroy(a, 912); err == nil {
			t.Fatalf("append #%d failure must surface", failAt)
		}
	}
	l, _, _ := ledgerForTest(t)
	if err := recordEscapeHatchDestroy(l, 912); err != nil {
		t.Fatalf("healthy ledger must record: %v", err)
	}
	evs, err := l.Events()
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 2 || evs[0].Type != ledger.TypeReapEvent || evs[1].Type != ledger.TypeDestroyed {
		t.Fatalf("events = %+v, want [reap_event destroyed]", evs)
	}
}

type failAppender struct {
	*ledger.Ledger
	failAt, n int
}

func (a *failAppender) Append(ev ledger.Event) error {
	a.n++
	if a.n == a.failAt {
		return errors.New("injected append failure")
	}
	return a.Ledger.Append(ev)
}
