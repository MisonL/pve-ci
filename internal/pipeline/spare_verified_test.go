package pipeline

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/ledger"
	"github.com/MisonL/pve-ci/internal/pvetransport"
)

// ReadySparesVerified 三分支：digest 命中计入；不符排除；传输失败按存在计入（保守防叠备）。
func TestReadySparesVerifiedBranches(t *testing.T) {
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name     string
		recorded string
		digest   string
		err      error
		wantLen  int
	}{
		{"digest-match", "dig-ok", "dig-ok", nil, 1},
		{"digest-mismatch", "dig-ok", "dig-other", nil, 0},
		{"transport-error-conservative", "dig-ok", "", errors.New("qga unavailable"), 1},
		// 记空指纹的 spare 无法做 digest CAS，既不能消费也不该占住 warm spare 名额
		{"no-recorded-digest", "", "dig-ok", nil, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l, _, clk := newLedger(t)
			_ = l.Append(ledger.Event{Type: ledger.TypeSpareProvisioned, OwnerEpoch: 1,
				Data: map[string]any{"vmid": 903, "state": "ready", "configDigest": tc.recorded}})
			_ = l.Append(ledger.Event{Type: ledger.TypeVMIDAllocated, OwnerEpoch: 1, Data: map[string]any{"vmid": 903}})
			clk.wall = now
			var f *pvetransport.Fake
			if tc.err != nil {
				f = pvetransport.NewFake().On("PveshGet", nil, tc.err)
			} else {
				f = pvetransport.NewFake().On("PveshGet", []byte(`{"digest":"`+tc.digest+`"}`), nil)
			}
			ids, err := ReadySparesVerified(context.Background(), f, l)
			if err != nil {
				t.Fatalf("ReadySparesVerified: %v", err)
			}
			if len(ids) != tc.wantLen {
				t.Fatalf("ids = %v, want len %d", ids, tc.wantLen)
			}
		})
	}
}
