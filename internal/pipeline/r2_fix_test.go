package pipeline

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/assert"
	"github.com/MisonL/pve-ci/internal/ledger"
	"github.com/MisonL/pve-ci/internal/pvetransport"
)

// P1-2：探测错误必须显式入 Files，fileAbsent 不得因此假绿。
func TestProbeErrorNotGreen(t *testing.T) {
	var spec assert.AssertSpec
	spec.FileAbsent = []string{`C:\DemoTest\x.dll`}
	_, err := assert.Run(spec, assert.LogSet{Files: map[string][]byte{
		"probe-error:C:\\DemoTest\\x.dll": []byte("qga timeout"),
	}}, assert.Witness{})
	if err == nil {
		t.Fatal("probe error must surface as assertion error (infra), not pass")
	}
}

// P2-1：no_change 不得回写缓存（隔轮自毁）。
func TestNoChangeDoesNotPoisonCache(t *testing.T) {
	fx := newRunFx(t)
	if _, code := fx.run(t, RunOptions{}); code != 0 {
		t.Fatalf("run1 code=%d", code)
	}
	cachePath := fx.cachePath
	fx2 := newRunFxWithCache(t, cachePath)
	if _, code := fx2.run(t, RunOptions{}); code != 5 {
		t.Fatalf("run2 code=%d", code)
	}
	fx3 := newRunFxWithCache(t, cachePath)
	if _, code := fx3.run(t, RunOptions{}); code != 5 {
		t.Fatalf("run3 code=%d, cache self-destroyed by no_change record", code)
	}
}

// P2-2：reap 销毁成功后必须写 destroyed 释放 VMID。
func TestReapWritesDestroyed(t *testing.T) {
	l, _, _ := newLedger(t)
	key := testKey(t)
	ts := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	desc := markerDesc(key, "run", "r1", 912, ts)
	purpose := markerPurpose("run", "r1", 912, ts)
	f := pvetransport.NewFake().
		On("QmConfig", []byte("description: "+desc+"\n"), nil).
		On("QmStop", pvetransport.TaskUPID("UPID:pve-node-1:1:2:3:qmstop:912:root@pam:"), nil).
		On("QmDestroy", pvetransport.TaskUPID("UPID:pve-node-1:1:2:3:qmdestroy:912:root@pam:"), nil).
		On("QmConfig", nil, errors.New("configuration file does not exist")).
		// 空卷清单也要核 thin 残留（vm-<vmid>-disk-* 命名），存储为空才放行。
		On("PveshGet", []byte("[]"), nil)
	_ = l.Append(ledger.Event{Type: ledger.TypeVMIDAllocated, OwnerEpoch: 1, Data: map[string]any{"vmid": 912, "runId": "r1"}})
	acts := []Action{{VMID: 912, Class: "destroy", Reason: "t", Purpose: purpose}}
	rep, err := ReapExecute(context.Background(), f, l, acts, false, key, testConfig())
	if err != nil || len(rep.Destroyed) != 1 {
		t.Fatalf("rep=%+v err=%v", rep, err)
	}
	v, _ := l.View()
	if _, still := v.VMIDsAllocated[912]; still {
		t.Fatal("destroyed vmid must be released in ledger view")
	}
}

// P2-3：spare 弃用时销毁失败不得记 destroyed（防伪证）。
func TestSpareDiscardVerifiesDestroy(t *testing.T) {
	w := NewFakeWorld()
	key := testKey(t)
	ts := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	w.VMs[903] = &fwVM{status: "running", protection: 0, desc: markerDesc(key, "spare", "s1", 903, ts)}
	w.Digests[903] = "dig-good"
	w.DestroyErr = errors.New("qmp timeout")
	l, _, _ := newLedger(t)
	ok, err := ConsumeSpare(context.Background(), w, l, key, testConfig(), "run-1", 903, "dig-bad", "pve-ci run=run-1 tok=x ts=2")
	if err != nil || ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	evs, _ := l.Events()
	for _, e := range evs {
		if e.Type == ledger.TypeDestroyed {
			t.Fatal("destroy failed but ledger claims destroyed")
		}
	}
}

// P2-5：SIGINT 取消后 teardown 仍须获得可用 ctx。
func TestTeardownRunsOnDetachedContext(t *testing.T) {
	fx := newRunFx(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	v, _ := Run(ctx, fx.d, fx.ci, RunOptions{})
	_ = v
	if fx.w.DestroyCtxErr != "" {
		t.Fatalf("teardown saw canceled ctx: %s", fx.w.DestroyCtxErr)
	}
}

// P2-5b：孤儿 ISO 巡检——非活动 run 的 ci-*.iso 必须被受控删除。
func TestReapOrphanISOs(t *testing.T) {
	l, _, _ := newLedger(t)
	// r-live 非终态 → 其 ISO 保留；r-old 已终态 → ISO 删除
	_ = l.Append(ledger.Event{Type: ledger.TypeRunCreated, RunID: "20261214T000000-proj-abcd", OwnerEpoch: 1, Data: map[string]any{"ttl": "60s"}})
	_ = l.Append(ledger.Event{Type: ledger.TypeRunCreated, RunID: "20261214T000000-proj-efgh", OwnerEpoch: 1, Data: map[string]any{"ttl": "60s"}})
	_ = l.Append(ledger.Event{Type: ledger.TypeVerdictFinal, RunID: "20261214T000000-proj-efgh", OwnerEpoch: 1})
	content := []byte(`[{"volid":"hdd:iso/ci-20261214T000000-proj-abcd.iso"},{"volid":"hdd:iso/ci-20261214T000000-proj-efgh.iso"},{"volid":"hdd:iso/Win11_26H2.iso"}]`)
	f := pvetransport.NewFake().
		On("PveshGet", content, nil).
		On("ISOPath", []byte("/srv/pve-data/template/iso/ci-20261214T000000-proj-efgh.iso\n"), nil).
		On("ISODelete", []byte("GONE\n"), nil)
	deleted, err := ReapOrphanISOs(context.Background(), f, l, "hdd")
	if err != nil {
		t.Fatalf("ReapOrphanISOs: %v", err)
	}
	if len(deleted) != 1 || !strings.Contains(deleted[0], "efgh") {
		t.Fatalf("deleted = %v, want only terminal run ISO", deleted)
	}
}

// P2-6：adopt 必须执行收尾（stop+destroy+证明），而非只写事件。
func TestAdoptExecutesTeardown(t *testing.T) {
	k := testKey(t)
	l, _, clk := newLedger(t)
	seedRun(t, l, ledger.TypeRunCreated, map[string]any{"ttl": "60s"})
	seedRun(t, l, ledger.TypeVMIDAllocated, map[string]any{"vmid": 912})
	clk.wall = clk.wall.Add(10 * time.Minute)
	f := pvetransport.NewFake().
		On("QmList", []pvetransport.VMRow{{VMID: 912, Status: "running"}}, nil).
		On("QmConfig", []byte("description: "+RunMarker(k, testRunID, 912, time.Unix(1700000000, 0))+"\n"), nil).
		On("QmStop", pvetransport.TaskUPID("UPID:pve-node-1:1:2:3:qmstop:912:root@pam:"), nil).
		On("QmDestroy", pvetransport.TaskUPID("UPID:pve-node-1:1:2:3:qmdestroy:912:root@pam:"), nil).
		On("QmConfig", nil, errors.New("configuration file does not exist")).
		// 空卷清单也要核 thin 残留，存储为空才算证明通过。
		On("PveshGet", []byte("[]"), nil)
	rep, err := Reconcile(context.Background(), f, l, clk, testConfig(), k)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(rep.Adopted) != 1 {
		t.Fatalf("adopted = %v", rep.Adopted)
	}
	v, _ := l.View()
	if _, still := v.VMIDsAllocated[912]; still {
		t.Fatal("adopt teardown must release vmid after verified destroy")
	}
	if !v.Runs[testRunID].Terminal {
		t.Fatal("adopted run must terminalize after teardown")
	}
}

// P3-2：见证 StepID 必须与日志首行一致（防两步共用 LogPath 串味）。
func TestStepWitnessMismatch(t *testing.T) {
	var spec assert.AssertSpec
	spec.AppLogContains = []string{"x"}
	log := []byte("nonce step=other seq=1 machine=G boot=B\nx")
	_, err := assert.Run(spec, assert.LogSet{AppLog: log}, assert.Witness{Nonce: "nonce", MachineGUID: "G", BootID: "B", StepID: "selftest"})
	if !errors.Is(err, assert.ErrStaleLog) {
		t.Fatalf("err=%v, want ErrStaleLog", err)
	}
}
