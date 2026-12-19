package pipeline

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/config"
	"github.com/MisonL/pve-ci/internal/ledger"
	"github.com/MisonL/pve-ci/internal/pvetransport"
	"github.com/MisonL/pve-ci/internal/secrets"
)

func testKey(t *testing.T) *secrets.Key {
	t.Helper()
	k, err := secrets.LoadOrCreate(filepath.Join(t.TempDir(), "reap.key"))
	if err != nil {
		t.Fatalf("key: %v", err)
	}
	return k
}

func markerPurpose(kind, id string, vmid int, ts time.Time) string {
	return kind + "=" + id + ":" + strconv.Itoa(vmid) + ":" + strconv.FormatInt(ts.Unix(), 10)
}

func markerDesc(k *secrets.Key, kind, id string, vmid int, ts time.Time) string {
	unix := ts.Unix()
	return "pve-ci " + kind + "=" + id + " tok=" + k.Sign(markerPurpose(kind, id, vmid, ts)) + " ts=" + strconv.FormatInt(unix, 10)
}

func repoTNow() time.Time { return time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC) }

func replanOne(t *testing.T, vm VMInfo, view *ledger.View, k *secrets.Key) []Action {
	t.Helper()
	return ReapPlan(ReapInput{
		VMs: []VMInfo{vm}, View: view, Now: repoTNow(), Key: k,
		SpareMaxAge: 24 * time.Hour,
	})
}

func TestReapNeverTouchesBelow900(t *testing.T) {
	k := testKey(t)
	v, _, _ := newLedger(t) // 空账本
	view, _ := v.View()
	acts := ReapPlan(ReapInput{
		VMs: []VMInfo{
			{VMID: 100, Description: markerDesc(k, "run", testRunID, 100, repoTNow().Add(-time.Hour))},
			{VMID: 899, Description: markerDesc(k, "run", testRunID, 899, repoTNow().Add(-time.Hour))},
		},
		View: view, Now: repoTNow(), Key: k, SpareMaxAge: 24 * time.Hour,
	})
	if len(acts) != 0 {
		t.Fatalf("reap must never touch <=899, got %+v", acts)
	}
}

func TestBadHMACOnlyWarns(t *testing.T) {
	k := testKey(t)
	dl, _, _ := newLedger(t)
	view, _ := dl.View()
	vm := VMInfo{VMID: 912, Description: "pve-ci run=" + testRunID + " tok=" + strings.Repeat("0", 64) + " ts=1765600000"}
	acts := replanOne(t, vm, view, k)
	if len(acts) != 1 || acts[0].Class != "warn" {
		t.Fatalf("acts = %+v, want single warn", acts)
	}
	// 执行层：warn 不产生任何 PVE 写
	f := pvetransport.NewFake()
	rep, err := ReapExecute(context.Background(), f, dl, acts, false, k, testConfig())
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if f.CallsOf("QmDestroy") != 0 || len(rep.Destroyed) != 0 {
		t.Fatalf("warn action must not destroy anything, calls=%d", f.CallsOf("QmDestroy"))
	}
}

// 真机：保现场的 VM 仍在运行，qm destroy 会拒绝；reap 执行销毁前必须先停机。
func TestReapStopsRunningRetainedVM(t *testing.T) {
	w := NewFakeWorld()
	k := testKey(t)
	ts := time.Date(2026, 12, 15, 5, 0, 0, 0, time.UTC)
	w.VMs[908] = &fwVM{status: "running", desc: markerDesc(k, "run", testRunID, 908, ts)}
	l, _, _ := newLedger(t)
	purpose := markerPurpose("run", testRunID, 908, ts)
	acts := []Action{{VMID: 908, Class: "destroy", Purpose: purpose, Reason: "retain-until"}}
	rep, err := ReapExecute(context.Background(), w, l, acts, false, k, testConfig())
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Destroyed) != 1 || rep.Destroyed[0] != 908 {
		t.Fatalf("destroyed=%v errors=%v, want 908 collected", rep.Destroyed, rep.Errors)
	}
}

// 标记绑定 vmid：同一段标记挪到别的 VM 上 HMAC 不再成立（防复制标记逃逸回收）。
func TestMarkerBindsVMID(t *testing.T) {
	k := testKey(t)
	dl, _, _ := newLedger(t)
	view, _ := dl.View()
	desc := markerDesc(k, "run", testRunID, 912, repoTNow().Add(-time.Hour))
	own := replanOne(t, VMInfo{VMID: 912, Description: desc}, view, k)
	if len(own) != 1 || own[0].Reason == "bad-hmac" {
		t.Fatalf("own marker must verify on its own vmid, acts=%+v", own)
	}
	moved := replanOne(t, VMInfo{VMID: 913, Description: desc}, view, k)
	if len(moved) != 1 || moved[0].Reason != "bad-hmac" {
		t.Fatalf("marker moved to another vmid must fail HMAC, acts=%+v", moved)
	}
}

func TestGraceWindow15m(t *testing.T) {
	k := testKey(t)
	dl, _, _ := newLedger(t)
	view, _ := dl.View()
	// 5 分钟前创建、账本无记录 → skip
	young := VMInfo{VMID: 913, Description: markerDesc(k, "run", "20261213T090000-demoapp-aaaa", 913, repoTNow().Add(-5*time.Minute))}
	// 16 分钟前 → destroy
	old := VMInfo{VMID: 914, Description: markerDesc(k, "run", "20261213T090000-demoapp-bbbb", 914, repoTNow().Add(-16*time.Minute))}
	acts := ReapPlan(ReapInput{VMs: []VMInfo{young, old}, View: view, Now: repoTNow(), Key: k, SpareMaxAge: 24 * time.Hour})
	var destroy914 bool
	for _, a := range acts {
		if a.VMID == 913 && a.Class == "destroy" {
			t.Fatal("young unrecorded VM must stay within grace")
		}
		if a.VMID == 914 && a.Class == "destroy" {
			destroy914 = true
		}
	}
	if !destroy914 {
		t.Fatalf("old unrecorded VM must be reclaimed after grace, acts=%+v", acts)
	}
}

func TestConsumedSpareDefersToRunRetain(t *testing.T) {
	k := testKey(t)
	dl, _, _ := newLedger(t)
	seedRun(t, dl, ledger.TypeRunCreated, map[string]any{"ttl": "60s"})
	seedRun(t, dl, ledger.TypeVMIDAllocated, map[string]any{"vmid": 912})
	seedRun(t, dl, ledger.TypeVerdictFinal, map[string]any{"status": "passed"})
	until := repoTNow().Add(45 * time.Minute)
	if err := dl.SetRetainUntil(testRunID, until); err != nil {
		t.Fatal(err)
	}
	view, _ := dl.View()
	vm := VMInfo{VMID: 912, Description: markerDesc(k, "run", testRunID, 912, repoTNow().Add(-time.Hour))}
	acts := replanOne(t, vm, view, k)
	for _, a := range acts {
		if a.Class == "destroy" {
			t.Fatalf("retained run VM must not be destroyed, acts=%+v", acts)
		}
	}
}

func TestDryRunDefault(t *testing.T) {
	k := testKey(t)
	dl, _, _ := newLedger(t)
	acts := []Action{{VMID: 912, Class: "destroy", Reason: "test", Purpose: "run=x"}}
	f := pvetransport.NewFake()
	if _, err := ReapExecute(context.Background(), f, dl, acts, true, k, testConfig()); err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if f.CallsOf("QmDestroy") != 0 || f.CallsOf("QmUnlock") != 0 || f.CallsOf("QmConfig") != 0 {
		t.Fatal("dry run must not call transport")
	}
}

func descLine(desc string) []byte { return []byte("description: " + desc + "\n") }

func TestUnlockRequiresSettledTask(t *testing.T) {
	k := testKey(t)
	ts := repoTNow().Add(-time.Hour)
	desc := markerDesc(k, "run", testRunID, 912, ts)
	purpose := markerPurpose("run", testRunID, 912, ts)
	acts := []Action{{VMID: 912, Class: "destroy", Reason: "test", Purpose: purpose}}

	// 有运行中的任务 → 等待，不得 unlock/destroy
	dl1, _, _ := newLedger(t)
	f1 := pvetransport.NewFake().
		On("QmConfig", append(descLine(desc), []byte("lock: clone\n")...), nil).
		On("PveshGet", []byte(`[{"upid":"UPID:pve-node-1:1:2:3:qmclone:912:root@pam:","status":"running"}]`), nil)
	rep1, err := ReapExecute(context.Background(), f1, dl1, acts, false, k, testConfig())
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if len(rep1.Waiting) != 1 || f1.CallsOf("QmUnlock") != 0 || f1.CallsOf("QmDestroy") != 0 {
		t.Fatalf("running task must block unlock/destroy, rep=%+v", rep1)
	}

	// 无运行中任务（锁是 stale）→ 带证明 unlock 后 destroy
	dl2, _, _ := newLedger(t)
	f2 := pvetransport.NewFake().
		On("QmConfig", append(descLine(desc), []byte("lock: backup\n")...), nil).
		On("PveshGet", []byte(`[]`), nil). // tasks list
		On("PveshGet", []byte(`[]`), nil). // thin 残留核验（空卷清单也要查）
		On("QmUnlock", nil, nil).
		On("QmStop", pvetransport.TaskUPID("UPID:pve-node-1:1:2:3:qmstop:912:root@pam:"), nil).
		On("QmDestroy", pvetransport.TaskUPID("UPID:pve-node-1:1:2:3:qmdestroy:912:root@pam:"), nil).
		On("QmConfig", nil, errors.New("configuration file does not exist"))
	rep2, err := ReapExecute(context.Background(), f2, dl2, acts, false, k, testConfig())
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if len(rep2.Destroyed) != 1 || f2.CallsOf("QmUnlock") != 1 || f2.CallsOf("QmDestroy") != 1 {
		t.Fatalf("settled task should unlock+destroy, rep=%+v calls=%+v", rep2, f2.Calls)
	}
	// unlock 的证明必须非 nil
	for _, c := range f2.Calls {
		if c.Method == "QmUnlock" {
			if args := c.Args.([]any); args[1] == nil {
				t.Fatal("unlock proof must not be nil")
			}
		}
	}
	// 账本必须有 reap_event
	v2, _ := dl2.View()
	if len(v2.ReapEvents) != 1 {
		t.Fatalf("reap events = %d, want 1", len(v2.ReapEvents))
	}
}

var _ = config.Config{} // keep import

// 意图先写后执行：reap 的 destroy 意图失败时不得停机/销毁。
func TestReapDestroyIntentGate(t *testing.T) {
	w := NewFakeWorld()
	k := testKey(t)
	ts := time.Date(2026, 12, 15, 5, 0, 0, 0, time.UTC)
	w.VMs[908] = &fwVM{status: "running", desc: markerDesc(k, "run", testRunID, 908, ts)}
	l, _, _ := newLedger(t)
	purpose := markerPurpose("run", testRunID, 908, ts)
	acts := []Action{{VMID: 908, Class: "destroy", Purpose: purpose, Reason: "retain-until"}}
	if _, err := ReapExecute(context.Background(), w, l, acts, false, k, testConfig(),
		failingJournal{typ: "destroy_issued"}); err == nil {
		t.Fatal("failed destroy intent must abort reap")
	}
	if w.index("destroy") >= 0 {
		t.Fatalf("destroy must not run: %v", w.Calls)
	}
}

// ISO 删除意图失败时不得删除归档 ISO。
func TestReapISOIntentGate(t *testing.T) {
	l, _, _ := newLedger(t)
	_ = l.Append(ledger.Event{Type: ledger.TypeRunCreated, RunID: "20261214T000000-proj-efgh", OwnerEpoch: 1, Data: map[string]any{"ttl": "60s"}})
	_ = l.Append(ledger.Event{Type: ledger.TypeVerdictFinal, RunID: "20261214T000000-proj-efgh", OwnerEpoch: 1})
	content := []byte(`[{"volid":"hdd:iso/ci-20261214T000000-proj-efgh.iso"}]`)
	f := pvetransport.NewFake().
		On("PveshGet", content, nil).
		On("ISOPath", []byte("/srv/pve-data/template/iso/ci-20261214T000000-proj-efgh.iso\n"), nil)
	_, err := ReapOrphanISOs(context.Background(), f, l, "hdd", failingJournal{typ: "iso_delete_issued"})
	if err == nil {
		t.Fatal("failed ISO delete intent must surface an error")
	}
	if f.CallsOf("ISODelete") != 0 {
		t.Fatal("ISO must not be deleted after a failed intent")
	}
}

// ISOVols 只挑出本工具生成且 runID 语法合法的 ISO，供 reconcile 的孤儿巡检复用同一解析。
func TestISOVolsKeepsOnlyRunShapedISOs(t *testing.T) {
	content := []byte(`[
	 {"volid":"hdd:iso/ci-20261214T000000-proj-efgh.iso"},
	 {"volid":"hdd:iso/debian-12.iso"},
	 {"volid":"hdd:iso/ci-notarunid.iso"},
	 {"volid":"local:iso/ci-20261214T000000-proj-efgh.iso,media=cdrom"}
	]`)
	vols, err := ISOVols(content)
	if err != nil {
		t.Fatal(err)
	}
	if len(vols) != 1 {
		t.Fatalf("vols=%+v", vols)
	}
	if vols[0].VolID != "hdd:iso/ci-20261214T000000-proj-efgh.iso" ||
		vols[0].RunID != "20261214T000000-proj-efgh" {
		t.Fatalf("%+v", vols[0])
	}
}

// 执行层销毁必须被证明：config 明确消失 + thin 卷无残留，否则不记 destroyed。
func TestReapExecuteRequiresDestroyProof(t *testing.T) {
	k := testKey(t)
	ts := time.Date(2026, 12, 15, 5, 0, 0, 0, time.UTC)
	desc := markerDesc(k, "run", testRunID, 912, ts)
	purpose := markerPurpose("run", testRunID, 912, ts)
	cfgText := []byte("description: " + desc + "\nscsi0: local-lvm:vm-912-disk-0,size=32G\n")
	acts := []Action{{VMID: 912, Class: "destroy", Purpose: purpose, Reason: "test"}}

	goneErr := errors.New("configuration file does not exist")
	cases := map[string]struct {
		firstCfg  []byte // 销毁前的 config（nil = 用带 scsi0 的默认）
		secondCfg []byte
		cfgErr    error
		storage   []byte
		wantErr   string
	}{
		"config-still-present": {secondCfg: cfgText, wantErr: "still present"},
		"config-unresolved":    {cfgErr: errors.New("ssh: i/o timeout"), wantErr: "unverified"},
		"volume-residue":       {cfgErr: goneErr, storage: []byte(`[{"volid":"local-lvm:vm-912-disk-0"}]`), wantErr: "residue"},
		"volume-clean":         {cfgErr: goneErr, storage: []byte(`[]`)},
		// config 里没解析出卷（无盘/解析缺失/记录丢失）≠ 存储上没有卷：必须按 vmid 命名核残留。
		"no-config-volids-but-vmid-volume": {
			firstCfg: []byte("description: " + desc + "\n"),
			cfgErr:   goneErr,
			storage:  []byte(`[{"volid":"local-lvm:vm-912-disk-0"}]`),
			wantErr:  "residue",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			firstCfg := tc.firstCfg
			if firstCfg == nil {
				firstCfg = cfgText
			}
			l, _, _ := newLedger(t)
			f := pvetransport.NewFake().
				On("QmConfig", firstCfg, nil).
				On("QmStop", pvetransport.TaskUPID("UPID:pve-node-1:1:2:3:qmstop:912:root@pam:"), nil).
				On("QmDestroy", pvetransport.TaskUPID("UPID:pve-node-1:1:2:3:qmdestroy:912:root@pam:"), nil).
				On("QmConfig", tc.secondCfg, tc.cfgErr)
			if tc.storage != nil {
				f.On("PveshGet", tc.storage, nil)
			}
			rep, err := ReapExecute(context.Background(), f, l, acts, false, k, testConfig())
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantErr == "" {
				if len(rep.Destroyed) != 1 {
					t.Fatalf("proven destroy must be recorded: %+v", rep)
				}
				return
			}
			if len(rep.Destroyed) != 0 {
				t.Fatalf("unproven destroy recorded: %+v", rep)
			}
			found := false
			for _, e := range rep.Errors {
				if strings.Contains(strings.ToLower(e), tc.wantErr) {
					found = true
				}
			}
			if !found {
				t.Fatalf("error %q missing from %+v", tc.wantErr, rep.Errors)
			}
		})
	}
}

// ReapExecute 的 destroy_issued 意图必须带 volids：后续 reconcile 在 VM 已消失时
// 靠它核对 thin 存储残留；空清单会零迭代误判"无残留"。
func TestReapExecuteDestroyIntentRecordsVolids(t *testing.T) {
	k := testKey(t)
	ts := time.Date(2026, 12, 15, 5, 0, 0, 0, time.UTC)
	desc := markerDesc(k, "run", testRunID, 912, ts)
	purpose := markerPurpose("run", testRunID, 912, ts)
	cfgText := []byte("description: " + desc + "\nscsi0: local-lvm:vm-912-disk-0,size=32G\n")
	acts := []Action{{VMID: 912, Class: "destroy", Purpose: purpose, Reason: "test"}}
	l, _, _ := newLedger(t)
	// 意图只归属到账本里已存在的 run（孤儿不归属，否则会造出非终态幽灵 RunState）。
	seedRun(t, l, ledger.TypeRunCreated, map[string]any{"ttl": "60s"})
	seedRun(t, l, ledger.TypeVMIDAllocated, map[string]any{"vmid": 912})
	seedRun(t, l, ledger.TypeVerdictFinal, map[string]any{"status": "passed"})
	f := pvetransport.NewFake().
		On("QmConfig", cfgText, nil).
		On("QmStop", pvetransport.TaskUPID("UPID:pve-node-1:1:2:3:qmstop:912:root@pam:"), nil).
		On("QmDestroy", pvetransport.TaskUPID("UPID:pve-node-1:1:2:3:qmdestroy:912:root@pam:"), nil).
		On("QmConfig", nil, errors.New("configuration file does not exist")).
		On("PveshGet", []byte("[]"), nil)
	rep, err := ReapExecute(context.Background(), f, l, acts, false, k, testConfig())
	if err != nil || len(rep.Destroyed) != 1 {
		t.Fatalf("rep=%+v err=%v", rep, err)
	}
	evs, err := l.Events()
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range evs {
		if ev.Type != ledger.TypeDestroyIssued {
			continue
		}
		raw, _ := ev.Data["volids"].([]any)
		if len(raw) != 1 || raw[0] != "local-lvm:vm-912-disk-0" {
			t.Fatalf("destroy_issued volids = %#v", ev.Data["volids"])
		}
		// RunID 必须归属到被回收的 run：否则 ledger View 的 RunState.Events 读不到这条意图。
		if ev.RunID != testRunID {
			t.Fatalf("destroy_issued RunID = %q, want %q", ev.RunID, testRunID)
		}
		return
	}
	t.Fatal("destroy_issued event missing")
}

// 账本里不存在的孤儿 run：销毁意图不得凭空造出一个非终态 RunState，
// 否则下一轮 ReapPlan 会把它当 active-run 永久跳过（销毁失败的孤儿再也收不回来）。
func TestReapOrphanFailureStaysReapable(t *testing.T) {
	k := testKey(t)
	l, _, clk := newLedger(t)
	orphan := "20261213T023000-ghost-a1b2"
	ts := clk.wall.Add(-2 * time.Hour) // 早已过孤儿宽限窗
	purpose := markerPurpose("run", orphan, 912, ts)
	cfgText := []byte("description: " + markerDesc(k, "run", orphan, 912, ts) + "\n")
	acts := []Action{{VMID: 912, Class: "destroy", Reason: "orphan-grace-passed", Purpose: purpose}}

	// 第一次执行：destroy 失败（只写意图，不写 destroyed）。
	f1 := pvetransport.NewFake().
		On("QmConfig", cfgText, nil).
		On("QmStop", pvetransport.TaskUPID("UPID:pve-node-1:1:2:3:qmstop:912:root@pam:"), nil).
		On("QmDestroy", pvetransport.TaskUPID(""), errors.New("qm destroy: timeout"))
	rep, err := ReapExecute(context.Background(), f1, l, acts, false, k, testConfig())
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Errors) == 0 {
		t.Fatalf("failed destroy must be reported: %+v", rep)
	}
	view, err := l.View()
	if err != nil {
		t.Fatal(err)
	}
	if rs := view.Runs[orphan]; rs != nil {
		t.Fatalf("orphan intent created phantom run state: status=%s terminal=%v", rs.Status, rs.Terminal)
	}
	// 下一轮复检：仍是可回收的孤儿，不得变成 active-run skip。
	f2 := pvetransport.NewFake().On("QmList", []pvetransport.VMRow{{VMID: 912, Status: "stopped"}}, nil)
	rows, err := f2.QmList(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var vms []VMInfo
	for _, r := range rows {
		vms = append(vms, VMInfo{VMID: r.VMID, Status: r.Status, Description: strings.TrimSpace(string(cfgText))[len("description: "):]})
	}
	plan := ReapPlan(ReapInput{VMs: vms, View: view, Now: clk.wall, Key: k, SpareMaxAge: 24 * time.Hour})
	if len(plan) != 1 || plan[0].Class != "destroy" {
		t.Fatalf("orphan must stay reapable, got %+v", plan)
	}
}

// reap 写的 destroy_issued 必须归属到被回收的 run：ledger View 只把带 RunID 的事件挂进
// RunState.Events，否则下一轮 reconcile 在 VM 消失后读不到卷清单，会把仍有 thin 残留的
// run 当"无证明 lost"收口（孤儿卷被永久遗忘，账本却声称已销毁）。
func TestReapDestroyIntentIsVisibleToReconcile(t *testing.T) {
	k := testKey(t)
	l, _, clk := newLedger(t)
	seedRun(t, l, ledger.TypeRunCreated, map[string]any{"ttl": "60s"})
	seedRun(t, l, ledger.TypeVMIDAllocated, map[string]any{"vmid": 912})
	ts := clk.wall
	acts := []Action{{VMID: 912, Class: "destroy", Reason: "test",
		Purpose: markerPurpose("run", testRunID, 912, ts)}}
	cfgText := []byte("description: " + markerDesc(k, "run", testRunID, 912, ts) +
		"\nscsi0: local-lvm:vm-912-disk-0,size=32G\n")
	f := pvetransport.NewFake().
		On("QmConfig", cfgText, nil).
		On("QmStop", pvetransport.TaskUPID("UPID:pve-node-1:1:2:3:qmstop:912:root@pam:"), nil).
		On("QmDestroy", pvetransport.TaskUPID("UPID:pve-node-1:1:2:3:qmdestroy:912:root@pam:"), nil).
		On("QmConfig", nil, errors.New("configuration file does not exist")).
		On("PveshGet", storageJSON("local-lvm:vm-912-disk-0"), nil)
	if _, err := ReapExecute(context.Background(), f, l, acts, false, k, testConfig()); err != nil {
		t.Fatal(err)
	}
	// 下一轮：VM 不在实况，卷仍残留 → 必须报 Residues，不得 lost。
	clk.wall = clk.wall.Add(20 * time.Minute)
	f2 := pvetransport.NewFake().
		On("QmList", []pvetransport.VMRow{}, nil).
		On("PveshGet", storageJSON("local-lvm:vm-912-disk-0"), nil)
	rep, err := Reconcile(context.Background(), f2, l, clk, testConfig(), k)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Lost) != 0 {
		t.Fatalf("residue-bearing run must not be terminalized as lost: %+v", rep)
	}
	if len(rep.Residues[testRunID]) == 0 {
		t.Fatalf("reconcile did not read the reap destroy intent: %+v", rep)
	}
}

// 账本里没有这个 run（真孤儿 ISO）：iso_delete_issued / iso_deleted 都不得带 RunID 归属到它——
// 带 RunID 的事件会让 View 凭空造出一个非终态 RunState，之后 ReapPlan 把它当 active-run 永久跳过。
func TestReapOrphanISOsDoNotAttributeToUnknownRun(t *testing.T) {
	l, _, _ := newLedger(t)
	runID := "20261214T000000-proj-efgh"
	content := []byte(`[{"volid":"hdd:iso/ci-` + runID + `.iso"}]`)
	f := pvetransport.NewFake().
		On("PveshGet", content, nil).
		On("ISOPath", []byte("/srv/pve-data/template/iso/ci-"+runID+".iso\n"), nil).
		On("ISODelete", []byte("GONE\n"), nil)
	deleted, err := ReapOrphanISOs(context.Background(), f, l, "hdd")
	if err != nil {
		t.Fatalf("ReapOrphanISOs: %v", err)
	}
	if len(deleted) != 1 {
		t.Fatalf("deleted = %v, want the orphan iso removed", deleted)
	}
	v, verr := l.View()
	if verr != nil {
		t.Fatal(verr)
	}
	if rs := v.Runs[runID]; rs != nil {
		t.Fatalf("orphan iso must not create a phantom run state: %+v", rs.Events)
	}
}

// ISO 已真删掉但 iso_deleted 事件写不进账本：必须报错，不能静默当成回收成功。
func TestReapOrphanISOsSurfacesDeletedEventFailure(t *testing.T) {
	l, _, _ := newLedger(t)
	runID := "20261214T000000-proj-ijkl"
	_ = l.Append(ledger.Event{Type: ledger.TypeRunCreated, RunID: runID, OwnerEpoch: 1, Data: map[string]any{"ttl": "60s"}})
	_ = l.Append(ledger.Event{Type: ledger.TypeVerdictFinal, RunID: runID, OwnerEpoch: 1})
	content := []byte(`[{"volid":"hdd:iso/ci-` + runID + `.iso"}]`)
	f := pvetransport.NewFake().
		On("PveshGet", content, nil).
		On("ISOPath", []byte("/srv/pve-data/template/iso/ci-"+runID+".iso\n"), nil).
		On("ISODelete", []byte("GONE\n"), nil)
	j := &recJournal{}
	if cerr := l.Close(); cerr != nil { // 之后的直接 Append 一律失败
		t.Fatal(cerr)
	}
	if _, err := ReapOrphanISOs(context.Background(), f, l, "hdd", j); err == nil {
		t.Fatal("iso_deleted append failure must surface")
	}
}

// 服务端 mint 的 run id 带 8 位 hex 后缀：孤儿巡检的正则此前只认 4 位后缀，
// 这些 ISO 永远扫不到（残留一直堆在存储里）。
func TestISOVolsAcceptsServerMintedEightHexSuffix(t *testing.T) {
	content := []byte(`[
	 {"volid":"hdd:iso/ci-20261219T231500-p1-aabbccdd.iso"},
	 {"volid":"hdd:iso/ci-20261219T231500-p1-toolongsuffix.iso"}
	]`)
	vols, err := ISOVols(content)
	if err != nil {
		t.Fatal(err)
	}
	if len(vols) != 1 {
		t.Fatalf("vols=%+v, want only the 8-hex-suffix ISO", vols)
	}
	if vols[0].RunID != "20261219T231500-p1-aabbccdd" {
		t.Fatalf("%+v", vols[0])
	}
}
