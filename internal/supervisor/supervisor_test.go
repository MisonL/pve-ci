package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/config"
	"github.com/MisonL/pve-ci/internal/journal"
	"github.com/MisonL/pve-ci/internal/ledger"
	"github.com/MisonL/pve-ci/internal/lock"
	"github.com/MisonL/pve-ci/internal/pipeline"
	"github.com/MisonL/pve-ci/internal/pvetransport"
	"github.com/MisonL/pve-ci/internal/secrets"
)

type fakeEpoch struct{ e uint64 }

func (f *fakeEpoch) Epoch() uint64 { return f.e }

type fakeClock struct{ wall time.Time }

func (c *fakeClock) Now() time.Time { return c.wall }
func (c *fakeClock) MonoNS() int64  { return c.wall.UnixNano() }

// 只覆盖 Tick 用到的 QmList/QmStop/QmDestroy 的最小 fake。
type tinyWorld struct {
	pvetransport.Fake
	rows         []pvetransport.VMRow
	destroyed    []int
	cfgText      string
	key          *secrets.Key
	destroyErr   error
	stillPresent bool
	thinContent  string
	configErr    error
}

func (w *tinyWorld) QmConfig(context.Context, int) ([]byte, error) {
	if w.configErr != nil {
		return nil, w.configErr
	}
	if len(w.destroyed) > 0 && !w.stillPresent {
		return nil, errors.New("VM does not exist")
	}
	return []byte(w.cfgText), nil
}

func (w *tinyWorld) PveshGet(context.Context, pvetransport.PveshPath) ([]byte, error) {
	if w.thinContent != "" {
		return []byte(w.thinContent), nil
	}
	return []byte("[]"), nil
}

// mkWorld 造一个带合法 HMAC 标记（r1@912）的 fake，所有销毁路径必须验签通过才动手。
func mkWorld(t *testing.T, dir string, rows ...pvetransport.VMRow) *tinyWorld {
	t.Helper()
	key, err := secrets.LoadOrCreate(filepath.Join(dir, "reap-hmac.key"))
	if err != nil {
		t.Fatal(err)
	}
	return &tinyWorld{rows: rows, key: key,
		cfgText: "description: " + pipeline.RunMarker(key, "r1", 912, time.Unix(1700000000, 0)) +
			"\nscsi0: local-lvm:vm-912-disk-0,size=32G\n"}
}
func (w *tinyWorld) QmList(context.Context) ([]pvetransport.VMRow, error) { return w.rows, nil }
func (w *tinyWorld) QmStop(context.Context, int) (pvetransport.TaskUPID, error) {
	return "UPID:pve-node-1:1:2:3:qmstop:900:root@pam:", nil
}
func (w *tinyWorld) QmDestroy(_ context.Context, p pvetransport.QmDestroyParams) (pvetransport.TaskUPID, error) {
	if w.destroyErr != nil {
		return "", w.destroyErr
	}
	w.destroyed = append(w.destroyed, p.VMID)
	return "UPID:pve-node-1:1:2:3:qmdestroy:900:root@pam:", nil
}

func setup(t *testing.T) (*ledger.Ledger, *fakeClock, string) {
	t.Helper()
	dir := t.TempDir()
	clk := &fakeClock{wall: time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)}
	l, err := ledger.Open(filepath.Join(dir, "ledger.jsonl"), &fakeEpoch{e: 1}, clk)
	if err != nil {
		t.Fatal(err)
	}
	_ = l.Append(ledger.Event{Type: ledger.TypeRunCreated, RunID: "r1", OwnerEpoch: 1, Data: map[string]any{"ttl": "60s"}})
	_ = l.Append(ledger.Event{Type: ledger.TypeVMIDAllocated, RunID: "r1", OwnerEpoch: 1, Data: map[string]any{"vmid": 912}})
	clk.wall = clk.wall.Add(10 * time.Minute) // 租约失效
	return l, clk, dir
}

func cfg() *config.Config {
	c := &config.Config{Node: "pve-node-1"}
	c.Storage.Thin = "local-lvm"
	return c
}

func TestTickFencesThenActs(t *testing.T) {
	l, clk, dir := setup(t)
	w := mkWorld(t, dir, pvetransport.VMRow{VMID: 912, Status: "running"})
	rep, err := Tick(context.Background(), Deps{T: w, L: l, Cfg: cfg(), StateDir: dir, Now: clk.Now, Key: w.key})
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if len(rep.Destroyed) != 1 || rep.Destroyed[0] != 912 {
		t.Fatalf("destroyed = %v", rep.Destroyed)
	}
	evs, _ := l.Events()
	var hasIntent bool
	for _, e := range evs {
		if e.Type == ledger.TypeTimeoutIntent {
			hasIntent = true
		}
	}
	if !hasIntent {
		t.Fatal("timeout_intent event missing")
	}
}

// SIGKILL 后：内核释放 flock、心跳停在死亡时刻。即使离 deadline 还远、最后事件很新，
// 下一轮 tick 也必须收现场（spec：跨进程复核 = 墙钟 + 心跳失效 + 锁实况）。
func TestTickCollectsWhenOwnerPidIsGone(t *testing.T) {
	l, clk, dir := setup(t)
	_ = l.Append(ledger.Event{Type: ledger.TypeStepStarted, RunID: "r1", OwnerEpoch: 1, Data: map[string]any{"step": "selftest"}})
	info := lock.LeaderInfo{PID: 999999, Epoch: 1, HeartbeatAt: clk.wall.UTC(), TTL: "90s"}
	b, _ := json.Marshal(info)
	if err := os.WriteFile(filepath.Join(dir, "leader.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	w := mkWorld(t, dir, pvetransport.VMRow{VMID: 912, Status: "running"})
	rep, err := Tick(context.Background(), Deps{T: w, L: l, Cfg: cfg(), StateDir: dir, Now: clk.Now, Key: w.key})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Destroyed) != 1 || rep.Destroyed[0] != 912 {
		t.Fatalf("destroyed = %v, want the leaked VM collected", rep.Destroyed)
	}
}

func TestTickIdempotentAcrossSleep(t *testing.T) {
	l, clk, dir := setup(t)
	w := mkWorld(t, dir, pvetransport.VMRow{VMID: 912, Status: "running"})
	if _, err := Tick(context.Background(), Deps{T: w, L: l, Cfg: cfg(), StateDir: dir, Now: clk.Now, Key: w.key}); err != nil {
		t.Fatal(err)
	}
	// 唤醒后再次 tick：run 已 lost（终态），不得二次销毁
	if _, err := Tick(context.Background(), Deps{T: w, L: l, Cfg: cfg(), StateDir: dir, Now: clk.Now, Key: w.key}); err != nil {
		t.Fatal(err)
	}
	if len(w.destroyed) != 1 {
		t.Fatalf("destroy called %d times, want 1", len(w.destroyed))
	}
}

func TestSupervisorSkipsForeignVM(t *testing.T) {
	l, clk, dir := setup(t)
	key, _ := secrets.LoadOrCreate(filepath.Join(dir, "reap-hmac.key"))
	w := &tinyWorld{rows: []pvetransport.VMRow{{VMID: 912, Status: "running"}},
		cfgText: "description: pve-ci run=OTHER tok=x ts=1\n"}
	rep, err := Tick(context.Background(), Deps{T: w, L: l, Cfg: cfg(), StateDir: dir, Now: clk.Now, Key: key})
	if err != nil {
		t.Fatal(err)
	}
	if len(w.destroyed) != 0 {
		t.Fatal("foreign VM must never be destroyed")
	}
	if len(rep.Alerts) == 0 {
		t.Fatal("abandon must alert")
	}
}

// 销毁失败或无法证明时绝不写 lost：run 保持非终态、分配保留，下一轮/人工继续收敛。
// 三种失败模式：QmDestroy 报错、config 未消失、thin 卷残留。
func TestTickDestroyFailureKeepsRunNonTerminal(t *testing.T) {
	cases := map[string]func(w *tinyWorld){
		"destroy-error":        func(w *tinyWorld) { w.destroyErr = errors.New("qm destroy: timeout") },
		"config-still-present": func(w *tinyWorld) { w.stillPresent = true },
		"volume-residue": func(w *tinyWorld) {
			w.cfgText = "description: " + pipeline.RunMarker(w.key, "r1", 912, time.Unix(1700000000, 0)) +
				"\nscsi0: local-lvm:vm-912-disk-0,size=32G\n"
			w.thinContent = `[{"volid":"local-lvm:vm-912-disk-0"}]`
		},
		// config 没有可识别卷也要按 vmid 命名核 thin 残留。
		"empty-volids-vmid-residue": func(w *tinyWorld) {
			w.cfgText = "description: " + pipeline.RunMarker(w.key, "r1", 912, time.Unix(1700000000, 0)) + "\n"
			w.thinContent = `[{"volid":"local-lvm:vm-912-disk-0"}]`
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			l, clk, dir := setup(t)
			w := mkWorld(t, dir, pvetransport.VMRow{VMID: 912, Status: "running"})
			mutate(w)
			rep, err := Tick(context.Background(), Deps{T: w, L: l, Cfg: cfg(), StateDir: dir, Now: clk.Now, Key: w.key})
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if len(rep.Lost) != 0 {
				t.Fatalf("%s: unproven destroy must not be lost: %v", name, rep.Lost)
			}
			if len(rep.Alerts) == 0 {
				t.Fatalf("%s: must alert", name)
			}
			view, err := l.View()
			if err != nil {
				t.Fatal(err)
			}
			if view.Runs["r1"].Terminal {
				t.Fatalf("%s: run must stay non-terminal when destroy is unproven", name)
			}
			if view.VMIDsAllocated[912] != "r1" {
				t.Fatalf("%s: allocation must be kept", name)
			}
			for _, ev := range view.Runs["r1"].Events {
				if ev.Type == ledger.TypeLost {
					t.Fatalf("%s: TypeLost written despite unproven destroy", name)
				}
			}
		})
	}
}

func TestAuditDetectsUnledgeredSession(t *testing.T) {
	events := []ledger.Event{
		{Type: ledger.TypeRunCreated, RunID: "r1", TS: time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)},
		{Type: ledger.TypeVerdictFinal, RunID: "r1", TS: time.Date(2026, 12, 13, 10, 20, 0, 0, time.UTC)},
	}
	sessions := []Session{
		{Begin: time.Date(2026, 12, 13, 10, 5, 0, 0, time.UTC), End: time.Date(2026, 12, 13, 10, 6, 0, 0, time.UTC), Who: "root"},
		{Begin: time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC), End: time.Date(2026, 12, 13, 15, 1, 0, 0, time.UTC), Who: "root"},
	}
	findings, err := RunAudit(sessions, events)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 1 {
		t.Fatalf("findings = %+v, want 1", findings)
	}
}

// 锁被占但 leader 心跳新鲜 → 安静相位不告警（判据统一为 leader.json）。
func TestHeldLeaseFreshHeartbeatSilent(t *testing.T) {
	dir := t.TempDir()
	holder, err := lock.Acquire(dir, lock.LeaseSpec{PID: 4242, TTL: 60 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()
	l, clk, _ := setup(t)
	rep, err := Tick(context.Background(), Deps{T: &tinyWorld{}, L: l, Cfg: cfg(), StateDir: dir, Now: clk.Now})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Alerts) != 0 {
		t.Fatalf("fresh heartbeat must silence stale alert, got %v", rep.Alerts)
	}
}

type failJournal struct{ typ string }

func (f failJournal) Append(_ context.Context, typ string, _ any) error {
	if typ == f.typ {
		return errors.New("journal down")
	}
	return nil
}
func (f failJournal) Events() ([]ledger.Event, error) { return nil, nil }
func (f failJournal) CurrentEpoch() int               { return 1 }
func (f failJournal) RetainUntil() time.Time          { return time.Time{} }

func TestTickDestroyIntentGate(t *testing.T) {
	l, clk, dir := setup(t)
	w := mkWorld(t, dir, pvetransport.VMRow{VMID: 912, Status: "running"})
	_, err := Tick(context.Background(), Deps{T: w, L: l, Cfg: cfg(), StateDir: dir, Now: clk.Now, Key: w.key,
		J: failJournal{typ: ledger.TypeDestroyIssued}})
	if err == nil {
		t.Fatal("a failed destroy intent must abort the tick")
	}
	if len(w.destroyed) != 0 {
		t.Fatalf("destroyed = %v, want none", w.destroyed)
	}
}

// 文本里带 run=<id> 但没有有效 HMAC（伪造/复制到别的 vmid）绝不触发销毁。
func TestSupervisorRefusesUnsignedAndForeignVmidMarker(t *testing.T) {
	for name, makeCfg := range map[string]func(key *secrets.Key) string{
		"unsigned": func(*secrets.Key) string {
			return "description: pve-ci run=r1 tok=" + strings.Repeat("0", 64) + " ts=1\n"
		},
		"other-vmid": func(key *secrets.Key) string {
			return "description: " + pipeline.RunMarker(key, "r1", 913, time.Unix(1700000000, 0)) + "\n"
		},
	} {
		t.Run(name, func(t *testing.T) {
			l, clk, dir := setup(t)
			key, _ := secrets.LoadOrCreate(filepath.Join(dir, "reap-hmac.key"))
			w := &tinyWorld{key: key, rows: []pvetransport.VMRow{{VMID: 912, Status: "running"}}, cfgText: makeCfg(key)}
			rep, err := Tick(context.Background(), Deps{T: w, L: l, Cfg: cfg(), StateDir: dir, Now: clk.Now, Key: key})
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if len(w.destroyed) != 0 {
				t.Fatalf("%s: forged marker destroyed %v", name, w.destroyed)
			}
			if len(rep.Alerts) == 0 {
				t.Fatalf("%s: must alert", name)
			}
		})
	}
}

// destroy_issued 必须记下卷清单：崩溃重启后 VM 已消失时，下一轮才能核对 thin 残留。
func TestTickDestroyIssuedRecordsVolids(t *testing.T) {
	l, clk, dir := setup(t)
	w := mkWorld(t, dir, pvetransport.VMRow{VMID: 912, Status: "running"})
	if _, err := Tick(context.Background(), Deps{T: w, L: l, Cfg: cfg(), StateDir: dir, Now: clk.Now, Key: w.key}); err != nil {
		t.Fatal(err)
	}
	evs, err := l.Events()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range evs {
		if e.Type != ledger.TypeDestroyIssued || e.RunID != "r1" {
			continue
		}
		raw, ok := e.Data["volids"].([]any)
		if !ok {
			t.Fatalf("destroy_issued volids = %#v", e.Data["volids"])
		}
		if len(raw) != 1 || raw[0] != "local-lvm:vm-912-disk-0" {
			t.Fatalf("destroy_issued volids = %v", raw)
		}
		return
	}
	t.Fatal("destroy_issued event for r1 missing")
}

// 写证据失败（destroyed/lost）不得吞：保持非终态、不报 Lost、给告警。
type failingView struct {
	inner journal.View
	fail  string
}

func (f failingView) Append(ctx context.Context, typ string, data any) error {
	if typ == f.fail {
		return errors.New("journal down")
	}
	return f.inner.Append(ctx, typ, data)
}
func (f failingView) Events() ([]ledger.Event, error) { return f.inner.Events() }
func (f failingView) CurrentEpoch() int               { return f.inner.CurrentEpoch() }
func (f failingView) RetainUntil() time.Time          { return f.inner.RetainUntil() }

func TestTickEvidenceIntentFailureKeepsRunNonTerminal(t *testing.T) {
	for _, failType := range []string{ledger.TypeDestroyed, ledger.TypeLost} {
		t.Run(failType, func(t *testing.T) {
			l, clk, dir := setup(t)
			w := mkWorld(t, dir, pvetransport.VMRow{VMID: 912, Status: "running"})
			j := failingView{inner: journal.NewLedgerRun(l, "r1"), fail: failType}
			rep, err := Tick(context.Background(), Deps{T: w, L: l, Cfg: cfg(), StateDir: dir, Now: clk.Now, Key: w.key, J: j})
			if err != nil {
				t.Fatal(err)
			}
			if failType == ledger.TypeDestroyed && len(rep.Destroyed) != 1 {
				t.Fatalf("destroyed = %v", rep.Destroyed)
			}
			if len(rep.Lost) != 0 {
				t.Fatalf("failed %s intent must not report lost: %v", failType, rep.Lost)
			}
			if len(rep.Alerts) == 0 {
				t.Fatalf("failed %s intent must alert", failType)
			}
			view, err := l.View()
			if err != nil {
				t.Fatal(err)
			}
			if view.Runs["r1"].Terminal {
				t.Fatalf("run must stay non-terminal after failed %s intent", failType)
			}
		})
	}
}

// 缺席证明与 worker 同口径：destroy_issued 记录的卷清单即使不以 vm-<vmid>- 开头，
// 仍残留在 thin 上就必须算残留、不得写 lost。
func TestTickVMGoneChecksRecordedVolids(t *testing.T) {
	l, clk, dir := setup(t)
	key, _ := secrets.LoadOrCreate(filepath.Join(dir, "reap-hmac.key"))
	_ = l.Append(ledger.Event{Type: ledger.TypeDestroyIssued, RunID: "r1", OwnerEpoch: 1,
		Data: map[string]any{"vmid": 912, "volids": []any{"local-lvm:vm-913-disk-0"}}})
	clk.wall = clk.wall.Add(10 * time.Minute)
	w := &tinyWorld{key: key, thinContent: `[{"volid":"local-lvm:vm-913-disk-0"}]`}
	rep, err := Tick(context.Background(), Deps{T: w, L: l, Cfg: cfg(), StateDir: dir, Now: clk.Now, Key: key})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Lost) != 0 {
		t.Fatalf("recorded volid residue must block lost: %v", rep.Lost)
	}
	if len(rep.Alerts) == 0 {
		t.Fatal("recorded volid residue must alert")
	}
	view, _ := l.View()
	if view.Runs["r1"].Terminal || view.VMIDsAllocated[912] != "r1" {
		t.Fatalf("run/alloc must stay: terminal=%v alloc=%v", view.Runs["r1"].Terminal, view.VMIDsAllocated)
	}
}

// VM 已不在场但 thin 仍有该 vmid 的卷：supervisor 不得直接写 lost，须告警并保持非终态。
func TestTickVMGoneWithResidueKeepsRunNonTerminal(t *testing.T) {
	l, clk, dir := setup(t)
	w := &tinyWorld{key: nil}
	key, _ := secrets.LoadOrCreate(filepath.Join(dir, "reap-hmac.key"))
	w.key = key
	w.thinContent = `[{"volid":"local-lvm:vm-912-disk-0"}]`
	rep, err := Tick(context.Background(), Deps{T: w, L: l, Cfg: cfg(), StateDir: dir, Now: clk.Now, Key: key})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Lost) != 0 {
		t.Fatalf("residue must block lost: %v", rep.Lost)
	}
	if len(rep.Alerts) == 0 {
		t.Fatal("residue must alert")
	}
	view, _ := l.View()
	if view.Runs["r1"].Terminal || view.VMIDsAllocated[912] != "r1" {
		t.Fatalf("run/alloc must stay: terminal=%v alloc=%v", view.Runs["r1"].Terminal, view.VMIDsAllocated)
	}
}

// QmConfig 传输错误（非 not-found）不能当成「VM 不属于该 run」：不得写 abandon、不得销毁，
// 保持非终态与分配，只告警，下一轮继续收敛。
func TestTickConfigTransportErrorDoesNotAbandon(t *testing.T) {
	l, clk, dir := setup(t)
	w := mkWorld(t, dir, pvetransport.VMRow{VMID: 912, Status: "running"})
	w.configErr = errors.New("qm config: node timeout")
	rep, err := Tick(context.Background(), Deps{T: w, L: l, Cfg: cfg(), StateDir: dir, Now: clk.Now, Key: w.key})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Alerts) == 0 {
		t.Fatal("transport error must alert")
	}
	if len(w.destroyed) != 0 || len(rep.Lost) != 0 {
		t.Fatalf("transport error must not destroy/lose: destroyed=%v lost=%v", w.destroyed, rep.Lost)
	}
	view, _ := l.View()
	if view.Runs["r1"].Terminal || view.VMIDsAllocated[912] != "r1" {
		t.Fatalf("run/alloc must stay: terminal=%v alloc=%v", view.Runs["r1"].Terminal, view.VMIDsAllocated)
	}
	for _, ev := range view.Runs["r1"].Events {
		if ev.Type == ledger.TypeAbandon || ev.Type == ledger.TypeLost {
			t.Fatalf("transport error must not write %s", ev.Type)
		}
	}
}

// config 明确消失（not-found）走缺席证明：不调用 destroy；thin 无残留才写 lost。
func TestTickConfigGoneUsesAbsentProof(t *testing.T) {
	l, clk, dir := setup(t)
	w := mkWorld(t, dir, pvetransport.VMRow{VMID: 912, Status: "running"})
	w.configErr = errors.New("Configuration file 'nodes/pve-node-1/qemu-server/912.conf' does not exist")
	rep, err := Tick(context.Background(), Deps{T: w, L: l, Cfg: cfg(), StateDir: dir, Now: clk.Now, Key: w.key})
	if err != nil {
		t.Fatal(err)
	}
	if len(w.destroyed) != 0 {
		t.Fatalf("config gone: must not call destroy: %v", w.destroyed)
	}
	if len(rep.Lost) != 1 || rep.Lost[0] != "r1" {
		t.Fatalf("config gone + clean thin must be lost: %v (alerts=%v)", rep.Lost, rep.Alerts)
	}
	view, _ := l.View()
	if !view.Runs["r1"].Terminal {
		t.Fatal("lost must be terminal")
	}
}

// config 明确消失但 thin 有残留：不得写 lost，保持非终态并告警。
func TestTickConfigGoneWithResidueBlocksLost(t *testing.T) {
	l, clk, dir := setup(t)
	w := mkWorld(t, dir, pvetransport.VMRow{VMID: 912, Status: "running"})
	w.configErr = errors.New("Configuration file 'nodes/pve-node-1/qemu-server/912.conf' does not exist")
	w.thinContent = `[{"volid":"local-lvm:vm-912-disk-0"}]`
	rep, err := Tick(context.Background(), Deps{T: w, L: l, Cfg: cfg(), StateDir: dir, Now: clk.Now, Key: w.key})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Lost) != 0 {
		t.Fatalf("residue must block lost: %v", rep.Lost)
	}
	if len(rep.Alerts) == 0 {
		t.Fatal("must alert")
	}
	view, _ := l.View()
	if view.Runs["r1"].Terminal || view.VMIDsAllocated[912] != "r1" {
		t.Fatalf("run/alloc must stay")
	}
}

// 时钟偏移造出的倒序窗口（end < start）归一到 start：否则窗口永远覆盖不到任何会话，
// 该 run 期间的合法 root 会话全被误报。
func TestAuditReverseWindowNormalized(t *testing.T) {
	start := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	events := []ledger.Event{
		{Type: ledger.TypeRunCreated, RunID: "r1", TS: start},
		{Type: ledger.TypeVerdictFinal, RunID: "r1", TS: start.Add(-10 * time.Minute)},
	}
	sessions := []Session{
		{Begin: start.Add(30 * time.Second), End: start.Add(90 * time.Second), Who: "root"},
	}
	findings, err := RunAudit(sessions, events)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 0 {
		t.Fatalf("session inside the run window must not be reported: %+v", findings)
	}
}

// R2-CLI-6：无发现时 audit --json 必须打印 []，不能是 null（消费方按数组解析会炸）。
func TestAuditEmptyFindingsMarshalAsArray(t *testing.T) {
	findings, err := RunAudit(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(findings)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "[]" {
		t.Fatalf("empty findings marshal = %s, want []", b)
	}
}
