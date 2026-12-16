package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/config"
	"github.com/MisonL/pve-ci/internal/ledger"
	"github.com/MisonL/pve-ci/internal/lock"
	"github.com/MisonL/pve-ci/internal/pvetransport"
)

type fakeEpoch struct{ e uint64 }

func (f *fakeEpoch) Epoch() uint64 { return f.e }

type fakeClock struct{ wall time.Time }

func (c *fakeClock) Now() time.Time { return c.wall }
func (c *fakeClock) MonoNS() int64  { return c.wall.UnixNano() }

// 只覆盖 Tick 用到的 QmList/QmStop/QmDestroy 的最小 fake。
type tinyWorld struct {
	pvetransport.Fake
	rows      []pvetransport.VMRow
	destroyed []int
	cfgText   string
}

func (w *tinyWorld) QmConfig(context.Context, int) ([]byte, error) {
	if w.cfgText != "" {
		return []byte(w.cfgText), nil
	}
	return []byte("description: pve-ci run=r1 tok=x ts=1\n"), nil
}
func (w *tinyWorld) QmList(context.Context) ([]pvetransport.VMRow, error) { return w.rows, nil }
func (w *tinyWorld) QmStop(context.Context, int) (pvetransport.TaskUPID, error) {
	return "UPID:pve-node-1:1:2:3:qmstop:900:root@pam:", nil
}
func (w *tinyWorld) QmDestroy(_ context.Context, p pvetransport.QmDestroyParams) (pvetransport.TaskUPID, error) {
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
	w := &tinyWorld{rows: []pvetransport.VMRow{{VMID: 912, Status: "running"}}}
	rep, err := Tick(context.Background(), Deps{T: w, L: l, Cfg: cfg(), StateDir: dir, Now: clk.Now})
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
	w := &tinyWorld{rows: []pvetransport.VMRow{{VMID: 912, Status: "running"}}}
	rep, err := Tick(context.Background(), Deps{T: w, L: l, Cfg: cfg(), StateDir: dir, Now: clk.Now})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Destroyed) != 1 || rep.Destroyed[0] != 912 {
		t.Fatalf("destroyed = %v, want the leaked VM collected", rep.Destroyed)
	}
}

func TestTickIdempotentAcrossSleep(t *testing.T) {
	l, clk, dir := setup(t)
	w := &tinyWorld{rows: []pvetransport.VMRow{{VMID: 912, Status: "running"}}}
	if _, err := Tick(context.Background(), Deps{T: w, L: l, Cfg: cfg(), StateDir: dir, Now: clk.Now}); err != nil {
		t.Fatal(err)
	}
	// 唤醒后再次 tick：run 已 lost（终态），不得二次销毁
	if _, err := Tick(context.Background(), Deps{T: w, L: l, Cfg: cfg(), StateDir: dir, Now: clk.Now}); err != nil {
		t.Fatal(err)
	}
	if len(w.destroyed) != 1 {
		t.Fatalf("destroy called %d times, want 1", len(w.destroyed))
	}
}

func TestSupervisorSkipsForeignVM(t *testing.T) {
	l, clk, dir := setup(t)
	w := &tinyWorld{rows: []pvetransport.VMRow{{VMID: 912, Status: "running"}},
		cfgText: "description: pve-ci run=OTHER tok=x ts=1\n"}
	rep, err := Tick(context.Background(), Deps{T: w, L: l, Cfg: cfg(), StateDir: dir, Now: clk.Now})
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
	w := &tinyWorld{rows: []pvetransport.VMRow{{VMID: 912, Status: "running"}}}
	_, err := Tick(context.Background(), Deps{T: w, L: l, Cfg: cfg(), StateDir: dir, Now: clk.Now,
		J: failJournal{typ: ledger.TypeDestroyIssued}})
	if err == nil {
		t.Fatal("a failed destroy intent must abort the tick")
	}
	if len(w.destroyed) != 0 {
		t.Fatalf("destroyed = %v, want none", w.destroyed)
	}
}
