package ledger

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// fakeEpoch 是可注入的 epoch 源（生产中是 lock.Token）。
type fakeEpoch struct{ e uint64 }

func (f *fakeEpoch) Epoch() uint64 { return f.e }

// fakeClock 让 deadline 判定基于单调流逝量；墙钟可随意跳变（Review Focus：时钟跳变）。
type fakeClock struct {
	wall time.Time
	mono int64 // ns
}

func (c *fakeClock) Now() time.Time { return c.wall }
func (c *fakeClock) MonoNS() int64  { return c.mono }

func newTestLedger(t *testing.T) (*Ledger, *fakeEpoch, *fakeClock, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "ledger.jsonl")
	ep := &fakeEpoch{e: 1}
	clk := &fakeClock{wall: time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC), mono: 1000 * int64(time.Second)}
	l, err := Open(path, ep, clk)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return l, ep, clk, path
}

const runID = "20261213T023000-demoapp-e5f6"

func TestAppendDurabilityCrashHalfLine(t *testing.T) {
	l, _, _, path := newTestLedger(t)
	for _, typ := range []string{TypeRunCreated, TypeBuildStarted, TypeBuildDone} {
		if err := l.Append(Event{Type: typ, RunID: runID, OwnerEpoch: 1}); err != nil {
			t.Fatalf("Append(%s): %v", typ, err)
		}
	}
	// 模拟崩溃留下半行
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"seq":4,"type":"verdict_fi`); err != nil {
		t.Fatal(err)
	}
	f.Close()

	v, err := l.View()
	if err != nil {
		t.Fatalf("View: %v", err)
	}
	rs := v.Runs[runID]
	if rs == nil || len(rs.Events) != 3 {
		t.Fatalf("run events = %+v, want 3 (half line ignored)", rs)
	}
	// 半行之后继续追加不得破坏解析
	if err := l.Append(Event{Type: TypeVerdictFinal, RunID: runID, OwnerEpoch: 1}); err != nil {
		t.Fatalf("Append after half line: %v", err)
	}
	if v, err = l.View(); err != nil || !v.Runs[runID].Terminal {
		t.Fatalf("view after append: %v terminal=%v", err, v != nil && v.Runs[runID].Terminal)
	}
}

func TestFencedEpochAppendRejected(t *testing.T) {
	l, ep, _, path := newTestLedger(t)
	if err := l.Append(Event{Type: TypeRunCreated, RunID: runID, OwnerEpoch: 1}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	st, _ := os.Stat(path)
	ep.e = 2 // 新 leader 接管
	if err := l.Append(Event{Type: TypeBuildStarted, RunID: runID, OwnerEpoch: 1}); err == nil {
		t.Fatal("expected ErrFenced for stale epoch")
	}
	st2, _ := os.Stat(path)
	if st2.Size() != st.Size() {
		t.Errorf("fenced append must not write (size %d -> %d)", st.Size(), st2.Size())
	}
}

func TestVMIDAllocReleasedAfterDestroyed(t *testing.T) {
	l, _, _, _ := newTestLedger(t)
	_ = l.Append(Event{Type: TypeRunCreated, RunID: runID, OwnerEpoch: 1})
	_ = l.Append(Event{Type: TypeVMIDAllocated, RunID: runID, OwnerEpoch: 1, Data: map[string]any{"vmid": 912}})
	v, err := l.View()
	if err != nil {
		t.Fatal(err)
	}
	if v.VMIDsAllocated[912] != runID {
		t.Fatalf("vmid 912 should be allocated to run, got %+v", v.VMIDsAllocated)
	}
	_ = l.Append(Event{Type: TypeDestroyed, RunID: runID, OwnerEpoch: 1, Data: map[string]any{"vmid": 912}})
	v, _ = l.View()
	if _, still := v.VMIDsAllocated[912]; still {
		t.Fatal("vmid 912 must be released after destroyed")
	}
}

// lost/abandoned 是终态：VM 已经不存在（或不再属于本 run），预留必须释放，
// 否则一个从未克隆成功的 phantom run 会永久占住一个 vmid。
func TestVMIDAllocReleasedAfterLostOrAbandoned(t *testing.T) {
	for _, typ := range []string{TypeLost, TypeAbandon} {
		l, _, _, _ := newTestLedger(t)
		_ = l.Append(Event{Type: TypeRunCreated, RunID: runID, OwnerEpoch: 1})
		_ = l.Append(Event{Type: TypeVMIDAllocated, RunID: runID, OwnerEpoch: 1, Data: map[string]any{"vmid": 950}})
		_ = l.Append(Event{Type: typ, RunID: runID, OwnerEpoch: 1, Data: map[string]any{"vmid": 950}})
		v, err := l.View()
		if err != nil {
			t.Fatal(err)
		}
		if _, still := v.VMIDsAllocated[950]; still {
			t.Fatalf("%s must release the vmid, got %+v", typ, v.VMIDsAllocated)
		}
	}
}

func TestUnknownOpNotTerminal(t *testing.T) {
	l, _, _, _ := newTestLedger(t)
	_ = l.Append(Event{Type: TypeRunCreated, RunID: runID, OwnerEpoch: 1})
	_ = l.Append(Event{Type: TypeUnknownOp, RunID: runID, OwnerEpoch: 1, Data: map[string]any{"op": "destroy_issued"}})
	v, err := l.View()
	if err != nil {
		t.Fatal(err)
	}
	if v.Runs[runID].Terminal {
		t.Fatal("unknown_op run must not be terminal (no green, no cache)")
	}
}

func TestMonotonicDeadlineSurvivesWallClockJump(t *testing.T) {
	l, _, clk, _ := newTestLedger(t)
	_ = l.Append(Event{Type: TypeRunCreated, RunID: runID, OwnerEpoch: 1})
	deadline, err := l.DeadlineMonoNS(runID, 90*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	// 墙钟回拨 1 小时，但单调时间只走了 5 分钟 → 未超时
	clk.wall = clk.wall.Add(-time.Hour)
	clk.mono += int64(5 * time.Minute)
	if l.Exceeded(deadline) {
		t.Fatal("wall clock jump must not trip deadline")
	}
	// 单调时间前进 91 分钟 → 超时（即便墙钟仍被回拨）
	clk.mono += int64(86 * time.Minute)
	if !l.Exceeded(deadline) {
		t.Fatal("monotonic deadline must be exceeded after 91m")
	}
}

func TestSetRetainUntil(t *testing.T) {
	l, _, _, _ := newTestLedger(t)
	_ = l.Append(Event{Type: TypeRunCreated, RunID: runID, OwnerEpoch: 1})
	until := time.Date(2026, 12, 13, 11, 30, 0, 0, time.UTC)
	if err := l.SetRetainUntil(runID, until); err != nil {
		t.Fatalf("SetRetainUntil: %v", err)
	}
	v, _ := l.View()
	if v.Runs[runID].RetainUntil == nil || !v.Runs[runID].RetainUntil.Equal(until) {
		t.Errorf("RetainUntil = %v, want %v", v.Runs[runID].RetainUntil, until)
	}
}

func TestSeqMonotonicAcrossReopen(t *testing.T) {
	l, ep, clk, path := newTestLedger(t)
	_ = l.Append(Event{Type: TypeRunCreated, RunID: runID, OwnerEpoch: 1})
	_ = l.Append(Event{Type: TypeBuildStarted, RunID: runID, OwnerEpoch: 1})
	l2, err := Open(path, ep, clk)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if err := l2.Append(Event{Type: TypeBuildDone, RunID: runID, OwnerEpoch: 1}); err != nil {
		t.Fatalf("append after reopen: %v", err)
	}
	v, _ := l2.View()
	last := v.Runs[runID].Events[len(v.Runs[runID].Events)-1]
	if last.Seq != 3 {
		t.Errorf("seq after reopen = %d, want 3", last.Seq)
	}
}

// 已终态 run 之后补写的销毁证据（reap 的 destroy_issued）不得把 run 翻回非终态，
// 但事件必须进入该 run 的事件流（reconcile 的 destroyIssued 要读得到）。
func TestTerminalRunStaysTerminalAfterLateEvidence(t *testing.T) {
	l, _, _, _ := newTestLedger(t)
	_ = l.Append(Event{Type: TypeRunCreated, RunID: runID, OwnerEpoch: 1})
	_ = l.Append(Event{Type: TypeVerdictFinal, RunID: runID, OwnerEpoch: 1, Data: map[string]any{"status": "passed"}})
	_ = l.Append(Event{Type: TypeDestroyIssued, RunID: runID, OwnerEpoch: 1,
		Data: map[string]any{"vmid": 912, "volids": []string{"local-lvm:vm-912-disk-0"}}})
	v, err := l.View()
	if err != nil {
		t.Fatal(err)
	}
	rs := v.Runs[runID]
	if !rs.Terminal {
		t.Fatalf("terminal run flipped non-terminal: status=%s", rs.Status)
	}
	if rs.Status != "finished" {
		t.Fatalf("status = %s, want finished", rs.Status)
	}
	found := false
	for _, ev := range rs.Events {
		if ev.Type == TypeDestroyIssued {
			found = true
		}
	}
	if !found {
		t.Fatal("late destroy_issued missing from run events")
	}
}
