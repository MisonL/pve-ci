package journal

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/clock"
	"github.com/MisonL/pve-ci/internal/ledger"
	"github.com/MisonL/pve-ci/internal/store"
	"github.com/MisonL/pve-ci/internal/testutil"
)

type epochOne struct{}

func (epochOne) Epoch() uint64 { return 1 }

func TestLedgerAdapterRoundTrip(t *testing.T) {
	l, err := ledger.Open(t.TempDir()+"/ledger.jsonl", epochOne{}, clock.System())
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	v := NewLedger(l)
	if err := v.Append(context.Background(), ledger.TypeRunCreated, map[string]any{"identity": "id1"}); err != nil {
		t.Fatal(err)
	}
	if v.CurrentEpoch() != 1 {
		t.Fatalf("epoch = %d", v.CurrentEpoch())
	}
	evs, err := v.Events()
	if err != nil || len(evs) != 1 || evs[0].Type != ledger.TypeRunCreated {
		t.Fatalf("events = %+v %v", evs, err)
	}
	if evs[0].Data["identity"] != "id1" {
		t.Fatalf("data = %+v", evs[0].Data)
	}
}

// v1 账本路径与 v3 同口径：写入前统一脱敏（spec §5.6-J）。
// 此前 ledgerView.Append 原样落盘，凭据进了 JSONL 账本。
func TestLedgerAdapterRedactsBeforeWrite(t *testing.T) {
	path := t.TempDir() + "/ledger.jsonl"
	l, err := ledger.Open(path, epochOne{}, clock.System())
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	v := NewLedger(l)
	if err := v.Append(context.Background(), ledger.TypeEvidence, map[string]any{
		"log": "PVEAPIToken=root@pam!ci=secret 198.51.100.19",
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "secret") || strings.Contains(string(raw), "198.51.100.19") {
		t.Fatalf("secret leaked into ledger file: %s", raw)
	}
	evs, err := v.Events()
	if err != nil || len(evs) != 1 {
		t.Fatalf("events = %+v %v", evs, err)
	}
	if got, _ := evs[0].Data["log"].(string); !strings.Contains(got, "REDACTED") {
		t.Fatalf("event data not redacted: %+v", evs[0].Data)
	}
}

func TestStoreAdapterRedactsAndRoundTrips(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir()+"/state.db", store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1781000000, 0)
	run, _, err := st.CreateRun(ctx, store.CreateRunParams{
		ID: "20261216T010203-demo-abcd", Project: "demo", Actor: "a", Cluster: "c1", PreKey: "pk",
		TarSHA: testutil.Hex64("t"), ContentSHA: testutil.Hex64("c"), ConfigSHA: testutil.Hex64("g"),
		FlagsJSON: "{}", IdempotencyKey: "k1", RequestHash: "rh", Priority: 1, Deadline: now.Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	v := NewStore(st, run.ID, 1, func() time.Time { return now })
	if err := v.Append(ctx, "evidence", map[string]any{"log": "PVEAPIToken=root@pam!ci=secret"}); err != nil {
		t.Fatal(err)
	}
	evs, err := st.Events(ctx, run.ID, 0)
	if err != nil || len(evs) != 1 {
		t.Fatalf("events = %+v %v", evs, err)
	}
	if strings.Contains(string(evs[0].Data), "secret") {
		t.Fatalf("secret must be redacted before write: %s", evs[0].Data)
	}
	view, err := v.Events()
	if err != nil || len(view) != 1 || view[0].OwnerEpoch != 1 {
		t.Fatalf("view = %+v %v", view, err)
	}
}

func TestFaultJournalFail(t *testing.T) {
	t.Setenv("PVE_CI_FAULT_ALLOW", "1")
	t.Setenv("PVE_CI_FAULT", "journal_fail")
	l, err := ledger.Open(t.TempDir()+"/ledger.jsonl", epochOne{}, clock.System())
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err := NewLedger(l).Append(context.Background(), ledger.TypeRunCreated, nil); err == nil {
		t.Fatal("journal_fail must fail the write")
	}
}

// 脱敏往返不能改数值：float64 会静默改写 >2^53 的整数（例如纳秒时间戳）。
func TestLedgerAdapterPreservesLargeInts(t *testing.T) {
	path := t.TempDir() + "/ledger.jsonl"
	l, err := ledger.Open(path, epochOne{}, clock.System())
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	v := NewLedger(l)
	const big = int64(9007199254740993)
	if err := v.Append(context.Background(), ledger.TypeEvidence, map[string]any{"n": big, "note": "x"}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "9007199254740993") {
		t.Fatalf("large int altered on disk: %s", raw)
	}
	evs, err := v.Events()
	if err != nil || len(evs) != 1 {
		t.Fatalf("events: %v %d", err, len(evs))
	}
	n, ok := evs[0].Data["n"].(json.Number)
	if !ok || n.String() != "9007199254740993" {
		t.Fatalf("value = %#v, want exact json.Number", evs[0].Data["n"])
	}
}
