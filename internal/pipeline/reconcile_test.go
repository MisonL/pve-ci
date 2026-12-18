package pipeline

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/config"
	"github.com/MisonL/pve-ci/internal/ledger"
	"github.com/MisonL/pve-ci/internal/pvetransport"
)

type fakeEpoch struct{ e uint64 }

func (f *fakeEpoch) Epoch() uint64 { return f.e }

type fakeClock struct {
	wall time.Time
	mono int64
}

func (c *fakeClock) Now() time.Time { return c.wall }
func (c *fakeClock) MonoNS() int64  { return c.mono }

func testConfig() *config.Config {
	cfg := &config.Config{SSHHost: "h", SSHUser: "root", SSHPort: 8164, Node: "pve-node-1"}
	cfg.Storage.Thin = "local-lvm"
	cfg.Storage.ISO = "hdd"
	return cfg
}

const testRunID = "20261213T023000-demoapp-e5f6"

func newLedger(t *testing.T) (*ledger.Ledger, *fakeEpoch, *fakeClock) {
	t.Helper()
	ep := &fakeEpoch{e: 1}
	clk := &fakeClock{wall: time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)}
	l, err := ledger.Open(filepath.Join(t.TempDir(), "ledger.jsonl"), ep, clk)
	if err != nil {
		t.Fatalf("ledger.Open: %v", err)
	}
	return l, ep, clk
}

func seedRun(t *testing.T, l *ledger.Ledger, typ string, data map[string]any) {
	t.Helper()
	if err := l.Append(ledger.Event{Type: typ, RunID: testRunID, OwnerEpoch: 1, Data: data}); err != nil {
		t.Fatalf("seed %s: %v", typ, err)
	}
}

func storageJSON(volids ...string) []byte {
	b := []byte("[")
	for i, v := range volids {
		if i > 0 {
			b = append(b, ',')
		}
		b = append(b, []byte(`{"volid":"`+v+`"}`)...)
	}
	return append(b, ']')
}

// Review Focus：候选 verdict 之后进程被杀——恢复后必须 unknown→lost，绝不继承绿。
func TestCandidateVerdictLostNeverInheritsGreen(t *testing.T) {
	l, _, clk := newLedger(t)
	seedRun(t, l, ledger.TypeRunCreated, map[string]any{"ttl": "60s"})
	seedRun(t, l, ledger.TypeVMIDAllocated, map[string]any{"vmid": 912})
	seedRun(t, l, ledger.TypeVerdictCandidate, map[string]any{"status": "passed"})
	clk.wall = clk.wall.Add(10 * time.Minute) // lease 失效

	f := pvetransport.NewFake().On("QmList", []pvetransport.VMRow{}, nil)
	rep, err := Reconcile(context.Background(), f, l, clk, testConfig(), testKey(t))
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(rep.Lost) != 1 || rep.Lost[0] != testRunID {
		t.Fatalf("lost = %v, want [%s]", rep.Lost, testRunID)
	}
	v, _ := l.View()
	rs := v.Runs[testRunID]
	if !rs.Terminal || rs.Status != "lost" {
		t.Fatalf("run status = %s terminal=%v, want lost/terminal", rs.Status, rs.Terminal)
	}
	for _, ev := range rs.Events {
		if ev.Type == ledger.TypeVerdictFinal {
			t.Fatal("lost run must never carry a final verdict")
		}
	}
}

func TestResidueVolumesBlockLedgerRelease(t *testing.T) {
	l, _, clk := newLedger(t)
	seedRun(t, l, ledger.TypeRunCreated, map[string]any{"ttl": "60s"})
	seedRun(t, l, ledger.TypeVMIDAllocated, map[string]any{"vmid": 912})
	seedRun(t, l, ledger.TypeDestroyIssued, map[string]any{
		"vmid": 912, "volids": []any{"local-lvm:vm-912-disk-0"}, "upid": "UPID:pve-node-1:1:2:3:qmdestroy:912:root@pam:",
	})
	clk.wall = clk.wall.Add(10 * time.Minute)

	f := pvetransport.NewFake().
		On("QmList", []pvetransport.VMRow{}, nil).
		On("TaskStatus", []byte(`{"status":"stopped"}`), nil).
		On("PveshGet", storageJSON("local-lvm:vm-912-disk-0"), nil)
	rep, err := Reconcile(context.Background(), f, l, clk, testConfig(), testKey(t))
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(rep.Residues[testRunID]) != 1 {
		t.Fatalf("residues = %+v, want leftover volid", rep.Residues)
	}
	v, _ := l.View()
	if _, still := v.VMIDsAllocated[912]; !still {
		t.Fatal("vmid must stay allocated while residue exists")
	}
}

// destroy_issued 没记下卷清单（空/缺失）时也要按 vm-<vmid>-disk- 命名核 thin 残留，
// 不能因为清单为空就放行释放。
func TestResidueByVMIDPatternBlocksReleaseEvenWithoutVolids(t *testing.T) {
	l, _, clk := newLedger(t)
	seedRun(t, l, ledger.TypeRunCreated, map[string]any{"ttl": "60s"})
	seedRun(t, l, ledger.TypeVMIDAllocated, map[string]any{"vmid": 912})
	seedRun(t, l, ledger.TypeDestroyIssued, map[string]any{
		"vmid": 912, "upid": "UPID:pve-node-1:1:2:3:qmdestroy:912:root@pam:",
	})
	clk.wall = clk.wall.Add(10 * time.Minute)

	f := pvetransport.NewFake().
		On("QmList", []pvetransport.VMRow{}, nil).
		On("TaskStatus", []byte(`{"status":"stopped"}`), nil).
		On("PveshGet", storageJSON("local-lvm:vm-912-disk-0"), nil)
	rep, err := Reconcile(context.Background(), f, l, clk, testConfig(), testKey(t))
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(rep.Residues[testRunID]) == 0 {
		t.Fatalf("vmid-named residue must block release with empty volids: %+v", rep.Residues)
	}
	v, _ := l.View()
	if _, still := v.VMIDsAllocated[912]; !still {
		t.Fatal("vmid must stay allocated while vmid-named residue exists")
	}
}

func TestAdoptVsAbandon(t *testing.T) {
	k := testKey(t)
	cases := []struct {
		name    string
		cfgLine string
		adopt   bool
	}{
		{"adopt", "description: " + RunMarker(k, testRunID, 912, time.Unix(1700000000, 0)) + "\n", true},
		{"abandon", "description: pve-ci run=other tok=abc\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l, _, clk := newLedger(t)
			seedRun(t, l, ledger.TypeRunCreated, map[string]any{"ttl": "60s"})
			seedRun(t, l, ledger.TypeVMIDAllocated, map[string]any{"vmid": 912})
			clk.wall = clk.wall.Add(10 * time.Minute)

			fk := pvetransport.NewFake().
				On("QmList", []pvetransport.VMRow{{VMID: 912, Name: "ci-" + testRunID, Status: "running"}}, nil).
				On("QmConfig", []byte(tc.cfgLine), nil)
			var f *pvetransport.Fake
			if tc.adopt {
				f = fk.On("QmStop", pvetransport.TaskUPID("UPID:pve-node-1:1:2:3:qmstop:912:root@pam:"), nil).
					On("QmDestroy", pvetransport.TaskUPID("UPID:pve-node-1:1:2:3:qmdestroy:912:root@pam:"), nil).
					On("QmConfig", nil, errors.New("configuration file does not exist")).
					On("PveshGet", []byte(`[]`), nil) // 空卷清单也要核 thin 残留
			} else {
				f = fk
			}
			rep, err := Reconcile(context.Background(), f, l, clk, testConfig(), k)
			if err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			if tc.adopt && (len(rep.Adopted) != 1) {
				t.Fatalf("adopted = %v", rep.Adopted)
			}
			if !tc.adopt && (len(rep.Abandoned) != 1) {
				t.Fatalf("abandoned = %v", rep.Abandoned)
			}
		})
	}
}

func TestTaskNotSettledKeepsLockPending(t *testing.T) {
	l, _, clk := newLedger(t)
	seedRun(t, l, ledger.TypeRunCreated, map[string]any{"ttl": "60s"})
	seedRun(t, l, ledger.TypeVMIDAllocated, map[string]any{"vmid": 912})
	seedRun(t, l, ledger.TypeDestroyIssued, map[string]any{
		"vmid": 912, "volids": []any{}, "upid": "UPID:pve-node-1:1:2:3:qmdestroy:912:root@pam:",
	})
	clk.wall = clk.wall.Add(10 * time.Minute)

	f := pvetransport.NewFake().
		On("QmList", []pvetransport.VMRow{}, nil).
		On("TaskStatus", []byte(`{"status":"running"}`), nil)
	rep, err := Reconcile(context.Background(), f, l, clk, testConfig(), testKey(t))
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(rep.WaitingForTask) != 1 {
		t.Fatalf("waiting = %v, want [%s] (must not destroy/unlock while task runs)", rep.WaitingForTask, testRunID)
	}
	v, _ := l.View()
	if _, still := v.VMIDsAllocated[912]; !still {
		t.Fatal("vmid must not be freed while destroy task still running")
	}
}

func TestFreedVMIDAfterDestroyVerified(t *testing.T) {
	l, _, clk := newLedger(t)
	seedRun(t, l, ledger.TypeRunCreated, map[string]any{"ttl": "60s"})
	seedRun(t, l, ledger.TypeVMIDAllocated, map[string]any{"vmid": 912})
	seedRun(t, l, ledger.TypeDestroyIssued, map[string]any{
		"vmid": 912, "volids": []any{"local-lvm:vm-912-disk-0"}, "upid": "UPID:pve-node-1:1:2:3:qmdestroy:912:root@pam:",
	})
	clk.wall = clk.wall.Add(10 * time.Minute)

	f := pvetransport.NewFake().
		On("QmList", []pvetransport.VMRow{}, nil).
		On("TaskStatus", []byte(`{"status":"stopped"}`), nil).
		On("PveshGet", storageJSON("local-lvm:vm-100-disk-0"), nil) // 本轮卷已消失
	rep, err := Reconcile(context.Background(), f, l, clk, testConfig(), testKey(t))
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(rep.Freed) != 1 {
		t.Fatalf("freed = %v, want [%s]", rep.Freed, testRunID)
	}
	v, _ := l.View()
	if _, still := v.VMIDsAllocated[912]; still {
		t.Fatal("vmid 912 must be freed after verified destroy")
	}
}

// adopt 意图失败时不得停机/销毁他人 run 的 VM。
func TestReconcileAdoptIntentGate(t *testing.T) {
	k := testKey(t)
	l, _, clk := newLedger(t)
	seedRun(t, l, ledger.TypeRunCreated, map[string]any{"ttl": "60s"})
	seedRun(t, l, ledger.TypeVMIDAllocated, map[string]any{"vmid": 912})
	clk.wall = clk.wall.Add(10 * time.Minute)
	f := pvetransport.NewFake().
		On("QmList", []pvetransport.VMRow{{VMID: 912, Status: "running"}}, nil).
		On("QmConfig", []byte("description: "+RunMarker(k, testRunID, 912, time.Unix(1700000000, 0))+"\n"), nil)
	_, err := Reconcile(context.Background(), f, l, clk, testConfig(), k, failingJournal{typ: "adopt"})
	if err == nil {
		t.Fatal("failed adopt intent must abort reconcile")
	}
	if f.CallsOf("QmDestroy") != 0 {
		t.Fatal("destroy must not run after a failed adopt intent")
	}
}

// adopt 卷残留失败后必须留下带 volids 的 destroy_issued；下一轮 VM 消失仍要核卷，
// 绝不能直接写 lost（否则孤儿 thin 卷被永久遗忘，ledger 还声称已销毁）。
func TestReconcileAdoptResidueSurvivesNextRound(t *testing.T) {
	k := testKey(t)
	l, _, clk := newLedger(t)
	seedRun(t, l, ledger.TypeRunCreated, map[string]any{"ttl": "60s"})
	seedRun(t, l, ledger.TypeVMIDAllocated, map[string]any{"vmid": 912})
	clk.wall = clk.wall.Add(10 * time.Minute)
	cfgText := []byte("description: " + RunMarker(k, testRunID, 912, clk.wall) +
		"\nscsi0: local-lvm:vm-912-disk-0,size=32G\n")

	f1 := pvetransport.NewFake().
		On("QmList", []pvetransport.VMRow{{VMID: 912, Status: "running"}}, nil).
		On("QmConfig", cfgText, nil).
		On("QmStop", pvetransport.TaskUPID("UPID:pve-node-1:1:2:3:qmstop:912:root@pam:"), nil).
		On("QmDestroy", pvetransport.TaskUPID("UPID:pve-node-1:1:2:3:qmdestroy:912:root@pam:"), nil).
		On("QmConfig", nil, errors.New("configuration file does not exist")).
		On("PveshGet", storageJSON("local-lvm:vm-912-disk-0"), nil)
	if _, err := Reconcile(context.Background(), f1, l, clk, testConfig(), k); err != nil {
		t.Fatal(err)
	}
	view, _ := l.View()
	rs := view.Runs[testRunID]
	if rs.Terminal {
		t.Fatal("adopt with volume residue must not terminalize the run")
	}
	var sawVolids bool
	for _, ev := range rs.Events {
		if ev.Type == ledger.TypeLost {
			t.Fatal("unproven destroy wrote lost on round 1")
		}
		if ev.Type == ledger.TypeDestroyIssued {
			if raw, ok := ev.Data["volids"].([]any); ok && len(raw) == 1 {
				sawVolids = true
			}
		}
	}
	if !sawVolids {
		t.Fatalf("destroy intent must record volume list for later proof: %+v", rs.Events)
	}

	// 第二轮（租约再次过期）：VM 不在实况里，但卷仍残留 → 继续 Residues，不得 lost/freed。
	clk.wall = clk.wall.Add(10 * time.Minute)
	f2 := pvetransport.NewFake().
		On("QmList", []pvetransport.VMRow{}, nil).
		On("PveshGet", storageJSON("local-lvm:vm-912-disk-0"), nil)
	rep, err := Reconcile(context.Background(), f2, l, clk, testConfig(), k)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Lost) != 0 || len(rep.Freed) != 0 || len(rep.Residues[testRunID]) == 0 {
		t.Fatalf("round 2 must keep residue unresolved: %+v", rep)
	}
	view, _ = l.View()
	for _, ev := range view.Runs[testRunID].Events {
		if ev.Type == ledger.TypeLost {
			t.Fatal("round 2 terminalized an unproven destroy as lost")
		}
	}
}
