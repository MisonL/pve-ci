// Package journal 是 run 事件的统一写入视界：v1 走 JSONL 账本，v3 走 store。
// 写入前统一脱敏（spec §5.6-J）；journal_fail 故障注入也在这一层。
package journal

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/MisonL/pve-ci/internal/archive"
	"github.com/MisonL/pve-ci/internal/faults"
	"github.com/MisonL/pve-ci/internal/ledger"
	"github.com/MisonL/pve-ci/internal/store"
)

type View interface {
	Append(ctx context.Context, typ string, data any) error
	Events() ([]ledger.Event, error)
	CurrentEpoch() int
	RetainUntil() time.Time
}

func journalFault() error {
	if faults.Enabled("journal_fail") {
		return fmt.Errorf("journal: injected failure")
	}
	return nil
}

func toMap(data any) (map[string]any, error) {
	if data == nil {
		return nil, nil
	}
	if m, ok := data.(map[string]any); ok {
		return m, nil
	}
	b, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	return m, nil
}

type ledgerView struct {
	l     *ledger.Ledger
	runID string
}

// NewLedger 适配 v1 JSONL 账本（事件不带 runID，旧调用方自行筛选）。
func NewLedger(l *ledger.Ledger) View { return &ledgerView{l: l} }

// NewLedgerRun 适配 v3 的临时账本影子：事件必须携带 runID，
// 否则 mirrorEvidence 按 RunID 过滤时会得到空载荷。
func NewLedgerRun(l *ledger.Ledger, runID string) View { return &ledgerView{l: l, runID: runID} }

func (v *ledgerView) Append(_ context.Context, typ string, data any) error {
	if err := journalFault(); err != nil {
		return err
	}
	m, err := toMap(data)
	if err != nil {
		return err
	}
	// 与 storeView 同口径：写入前统一脱敏（spec §5.6-J），凭据不得进 JSONL 账本。
	if m != nil {
		raw, err := json.Marshal(m)
		if err != nil {
			return err
		}
		// UseNumber：默认 Unmarshal 会把数字转成 float64，>2^53 的整数（例如纳秒时间戳）
		// 往返会被静默改值；json.Number 保真并在落盘时按原文写回。
		dec := json.NewDecoder(bytes.NewReader(archive.Redact(raw)))
		dec.UseNumber()
		var redacted map[string]any
		if err := dec.Decode(&redacted); err != nil {
			return err
		}
		m = redacted
	}
	return v.l.Append(ledger.Event{Type: typ, RunID: v.runID, OwnerEpoch: v.l.CurrentEpoch(), Data: m})
}

func (v *ledgerView) Events() ([]ledger.Event, error) { return v.l.Events() }

func (v *ledgerView) CurrentEpoch() int { return int(v.l.CurrentEpoch()) }

func (v *ledgerView) RetainUntil() time.Time { return time.Time{} }

type storeView struct {
	st    *store.Store
	runID string
	epoch int
	now   func() time.Time
}

// NewStore 适配 v3 SQLite 事件表；写入前 redact。
func NewStore(st *store.Store, runID string, epoch int, now func() time.Time) View {
	if now == nil {
		now = time.Now
	}
	return &storeView{st: st, runID: runID, epoch: epoch, now: now}
}

func (v *storeView) Append(ctx context.Context, typ string, data any) error {
	if err := journalFault(); err != nil {
		return err
	}
	m, err := toMap(data)
	if err != nil {
		return err
	}
	raw := []byte("{}")
	if m != nil {
		raw, err = json.Marshal(m)
		if err != nil {
			return err
		}
	}
	_, err = v.st.AppendEvent(ctx, store.Event{
		RunID: v.runID, Epoch: v.epoch, Type: typ, At: v.now().UTC(), Data: archive.Redact(raw),
	})
	return err
}

func (v *storeView) Events() ([]ledger.Event, error) {
	evs, err := v.st.Events(context.Background(), v.runID, 0)
	if err != nil {
		return nil, err
	}
	out := make([]ledger.Event, 0, len(evs))
	for _, e := range evs {
		var data map[string]any
		if len(e.Data) > 0 {
			if err := json.Unmarshal(e.Data, &data); err != nil {
				return nil, err
			}
		}
		out = append(out, ledger.Event{
			Seq: uint64(e.Seq), TS: e.At, MonoNS: e.At.UnixNano(), Type: e.Type,
			RunID: e.RunID, OwnerEpoch: uint64(e.Epoch), Data: data,
		})
	}
	return out, nil
}

func (v *storeView) CurrentEpoch() int { return v.epoch }

func (v *storeView) RetainUntil() time.Time { return time.Time{} }
