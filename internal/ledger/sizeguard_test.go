package ledger

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 账本按设计不轮转（历史是 View 全量重放的唯一来源）；增长到需要人看一眼时必须
// 在 Open 打一条告警，不能静默变慢。
func TestOpenWarnsWhenLedgerExceedsSizeThreshold(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ledger.jsonl")
	ep := &fakeEpoch{e: 1}
	clk := &fakeClock{wall: time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC), mono: 1000 * int64(time.Second)}
	l, err := Open(path, ep, clk)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := l.Append(Event{Type: TypeRunCreated, RunID: runID, OwnerEpoch: 1}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	oldThreshold, oldOut := ledgerSizeWarnThreshold, ledgerWarnOut
	t.Cleanup(func() { ledgerSizeWarnThreshold, ledgerWarnOut = oldThreshold, oldOut })
	ledgerSizeWarnThreshold = 1
	var buf bytes.Buffer
	ledgerWarnOut = &buf

	l2, err := Open(path, ep, clk)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer l2.Close()
	got := buf.String()
	if !strings.Contains(got, "ledger") || !strings.Contains(got, path) {
		t.Fatalf("expected size warning naming the ledger path, got %q", got)
	}
	if !strings.Contains(got, "不轮转") {
		t.Fatalf("warning should say rotation is intentionally not implemented, got %q", got)
	}
}

func TestOpenSilentWhenLedgerUnderThreshold(t *testing.T) {
	oldThreshold, oldOut := ledgerSizeWarnThreshold, ledgerWarnOut
	t.Cleanup(func() { ledgerSizeWarnThreshold, ledgerWarnOut = oldThreshold, oldOut })
	var buf bytes.Buffer
	ledgerWarnOut = &buf

	l, _, _, _ := newTestLedger(t)
	defer l.Close()
	if buf.Len() != 0 {
		t.Fatalf("unexpected warning for small ledger: %q", buf.String())
	}
}
