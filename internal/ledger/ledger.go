// Package ledger 是 append-only JSONL 写前账本（spec §5.4）：
// 每次 Append 前校验 owner epoch（旧 epoch 一律 ErrFenced 拒写）、写后 fdatasync；
// View 全量重放并容错半行；时间为墙钟 + 进程内单调双轨，deadline 判定只看单调。
package ledger

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/MisonL/pve-ci/internal/clock"
	"github.com/MisonL/pve-ci/internal/lock"
)

// 事件类型闭集（spec §5.4 序列 + 恢复/回收事件）。
const (
	TypeRunCreated           = "run_created"
	TypeQueueWait            = "queue_wait"
	TypeVMIDAllocated        = "vmid_allocated"
	TypeBuildStarted         = "build_started"
	TypeBuildDone            = "build_done"
	TypeISOBuilt             = "iso_built"
	TypeISOUploaded          = "iso_uploaded"
	TypeCloneStarted         = "clone_started"
	TypeCloneDone            = "clone_done"
	TypeProtectionCleared    = "protection_cleared"
	TypeCDAttached           = "cd_attached"
	TypeVMStarted            = "vm_started"
	TypeReadyProbe           = "ready_probe"
	TypeEvidence             = "evidence"
	TypeStaged               = "staged"
	TypePrechecks            = "prechecks"
	TypeStepStarted          = "step_started"
	TypeStepFinished         = "step_finished"
	TypeCollectDone          = "collect_done"
	TypeVerdictCandidate     = "verdict_candidate"
	TypeTeardownStarted      = "teardown_started"
	TypeVMStopped            = "vm_stopped"
	TypeStartIssued          = "start_issued"
	TypeStopIssued           = "stop_issued"
	TypeDestroyIssued        = "destroy_issued"
	TypeISODeleteIssued      = "iso_delete_issued"
	TypeSpareProvisionIssued = "spare_provision_issued"
	TypeSpareConsumeIssued   = "spare_consume_issued"
	TypeSpareDiscardIssued   = "spare_discard_issued"
	TypeDestroyed            = "destroyed"
	TypeISODeleted           = "iso_deleted"
	TypeVerdictFinal         = "verdict_final"
	TypeLedgerCommitted      = "ledger_committed"
	TypeRetainSet            = "retain_set"
	TypeTimeoutIntent        = "timeout_intent"
	TypeRequestReceived      = "request_received"
	TypeAdopt                = "adopt"
	TypeAbandon              = "abandon"
	TypeUnknownOp            = "unknown_op"
	TypeReapEvent            = "reap_event"
	TypeLost                 = "lost"
	TypeSpareProvisioned     = "spare_provisioned"
	TypeSpareConsumed        = "spare_consumed"
	TypeSpareDiscarded       = "spare_discarded"
)

type EpochSource interface{ Epoch() uint64 }

var ErrFenced = lock.ErrFenced

type Event struct {
	Seq        uint64         `json:"seq"`
	TS         time.Time      `json:"ts"`
	MonoNS     int64          `json:"monoNs"`
	Type       string         `json:"type"`
	RunID      string         `json:"runId,omitempty"`
	OwnerEpoch uint64         `json:"ownerEpoch"`
	OpID       string         `json:"opId,omitempty"`
	Data       map[string]any `json:"data,omitempty"`
}

type Ledger struct {
	mu      sync.Mutex
	path    string
	f       *os.File
	epoch   EpochSource
	clock   clock.Clock
	lastSeq uint64
}

func Open(path string, ep EpochSource, clk clock.Clock) (*Ledger, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("ledger: mkdir: %w", err)
	}
	l := &Ledger{path: path, epoch: ep, clock: clk}
	// 扫描已有内容：确定 lastSeq（半行/坏行容错）
	events, _, err := l.scan()
	if err != nil {
		return nil, err
	}
	for _, ev := range events {
		if ev.Seq > l.lastSeq {
			l.lastSeq = ev.Seq
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("ledger: open: %w", err)
	}
	l.f = f
	return l, nil
}

func (l *Ledger) Close() error { return l.f.Close() }

func (l *Ledger) endsWithNewline() (bool, error) {
	fi, err := l.f.Stat()
	if err != nil {
		return false, err
	}
	if fi.Size() == 0 {
		return true, nil
	}
	var last [1]byte
	if _, err := l.f.ReadAt(last[:], fi.Size()-1); err != nil {
		return false, err
	}
	return last[0] == '\n', nil
}

// Append 写前校验 epoch；fdatasync 落盘后才返回。
func (l *Ledger) Append(ev Event) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.epoch != nil && ev.OwnerEpoch != l.epoch.Epoch() {
		return fmt.Errorf("%w: event epoch %d != lease epoch %d", ErrFenced, ev.OwnerEpoch, l.epoch.Epoch())
	}
	ev.Seq = l.lastSeq + 1
	ev.TS = l.clock.Now().UTC()
	ev.MonoNS = l.clock.MonoNS()
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	// 崩溃可能留下无换行的残行：先补换行，避免新事件粘进残行。
	if ok, err := l.endsWithNewline(); err != nil {
		return fmt.Errorf("ledger: stat: %w", err)
	} else if !ok {
		b = append([]byte{'\n'}, b...)
	}
	b = append(b, '\n')
	if _, err := l.f.Write(b); err != nil {
		return fmt.Errorf("ledger: write: %w", err)
	}
	if err := l.f.Sync(); err != nil {
		return fmt.Errorf("ledger: sync: %w", err)
	}
	l.lastSeq = ev.Seq
	return nil
}

// scan 解析全部能解析的行；返回事件与坏行数（坏行含结尾半行）。
func (l *Ledger) scan() ([]Event, int, error) {
	b, err := os.ReadFile(l.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("ledger: read: %w", err)
	}
	var events []Event
	bad := 0
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 0, 1<<20), 8<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var ev Event
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.UseNumber()
		if err := dec.Decode(&ev); err != nil || ev.Type == "" {
			bad++
			continue
		}
		events = append(events, ev)
	}
	return events, bad, nil
}

type RunState struct {
	RunID         string
	Status        string
	Terminal      bool
	OwnerEpoch    uint64
	CreatedWall   time.Time
	CreatedMonoNS int64
	RetainUntil   *time.Time
	UnknownOps    int
	Events        []Event
}

type View struct {
	Runs           map[string]*RunState
	VMIDsAllocated map[int]string
	ReapEvents     []Event
}

var terminalStatuses = map[string]bool{"finished": true, "lost": true, "abandoned": true, "cancelled": true}

// CurrentEpoch 供 reconciliation 等系统事件取当前租约 epoch。
func (l *Ledger) CurrentEpoch() uint64 {
	if l.epoch == nil {
		return 0
	}
	return l.epoch.Epoch()
}

var statusByType = map[string]string{
	TypeRunCreated:           "created",
	TypeBuildStarted:         "building",
	TypeBuildDone:            "built",
	TypeISOBuilt:             "iso_built",
	TypeISOUploaded:          "iso_uploaded",
	TypeCloneStarted:         "cloning",
	TypeCloneDone:            "cloned",
	TypeProtectionCleared:    "prepared",
	TypeCDAttached:           "cd_attached",
	TypeVMStarted:            "booting",
	TypeReadyProbe:           "ready",
	TypeStaged:               "staged",
	TypePrechecks:            "prechecked",
	TypeStepStarted:          "running_step",
	TypeStepFinished:         "step_done",
	TypeCollectDone:          "collected",
	TypeVerdictCandidate:     "candidate",
	TypeTeardownStarted:      "tearing_down",
	TypeVMStopped:            "vm_stopped",
	TypeStartIssued:          "starting",
	TypeStopIssued:           "stopping",
	TypeDestroyIssued:        "destroying",
	TypeISODeleteIssued:      "deleting_iso",
	TypeSpareProvisionIssued: "spare_provisioning",
	TypeSpareConsumeIssued:   "spare_consuming",
	TypeSpareDiscardIssued:   "spare_discarding",
	TypeDestroyed:            "destroyed",
	TypeISODeleted:           "iso_deleted",
	TypeVerdictFinal:         "finished",
	TypeLost:                 "lost",
	TypeAdopt:                "adopted",
	TypeAbandon:              "abandoned",
}

func dataInt(ev *Event, key string) (int, bool) {
	v, ok := ev.Data[key]
	if !ok {
		return 0, false
	}
	switch n := v.(type) {
	case json.Number:
		i, err := n.Int64()
		if err != nil {
			return 0, false
		}
		return int(i), true
	case float64:
		return int(n), true
	case int:
		return n, true
	}
	return 0, false
}

// Events 返回全部可解析事件（含无 RunID 的系统事件，供 spare/审计使用）。
func (l *Ledger) Events() ([]Event, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	evs, _, err := l.scan()
	return evs, err
}

// View 全量重放生成派生视图（v1 规模下线性扫描足够，不做增量缓存）。
func (l *Ledger) View() (*View, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.viewLocked()
}

func (l *Ledger) viewLocked() (*View, error) {
	events, _, err := l.scan()
	if err != nil {
		return nil, err
	}
	v := &View{Runs: map[string]*RunState{}, VMIDsAllocated: map[int]string{}}
	for i := range events {
		ev := &events[i]
		if ev.RunID != "" {
			rs := v.Runs[ev.RunID]
			if rs == nil {
				rs = &RunState{RunID: ev.RunID}
				v.Runs[ev.RunID] = rs
			}
			rs.Events = append(rs.Events, *ev)
			rs.OwnerEpoch = ev.OwnerEpoch
			if ev.Type == TypeRunCreated {
				rs.CreatedWall = ev.TS
				rs.CreatedMonoNS = ev.MonoNS
			}
			if st, ok := statusByType[ev.Type]; ok && !rs.Terminal {
				// 终态是吸收态：reap/崩溃恢复之后补写的销毁证据（destroy_issued 等）
				// 必须留在该 run 的事件流里供 reconcile 读，但不得把已终态 run 翻回非终态，
				// 否则 supervisor/reconcile 会再次接管一个已经结束的 run。
				rs.Status = st
				rs.Terminal = terminalStatuses[st]
			}
			switch ev.Type {
			case TypeUnknownOp:
				rs.UnknownOps++
			case TypeRetainSet:
				if s, ok := ev.Data["until"].(string); ok {
					if t, err := time.Parse(time.RFC3339, s); err == nil {
						rs.RetainUntil = &t
					}
				}
			case TypeSpareConsumed:
				rs.Status = "finished"
				rs.Terminal = true
			}
		}
		switch ev.Type {
		case TypeVMIDAllocated:
			if vmid, ok := dataInt(ev, "vmid"); ok {
				v.VMIDsAllocated[vmid] = ev.RunID
			}
		case TypeDestroyed, TypeLost, TypeAbandon:
			// lost/abandoned 是终态：VM 已不存在或不再属于本 run，预留一并释放
			if vmid, ok := dataInt(ev, "vmid"); ok {
				delete(v.VMIDsAllocated, vmid)
			}
		case TypeReapEvent:
			v.ReapEvents = append(v.ReapEvents, *ev)
		}
	}
	return v, nil
}

// SetRetainUntil 记录保现场截止时间（墙钟；由 reaper 周期复核）。
func (l *Ledger) SetRetainUntil(runID string, until time.Time) error {
	epoch := uint64(0)
	if l.epoch != nil {
		epoch = l.epoch.Epoch()
	}
	return l.Append(Event{Type: TypeRetainSet, RunID: runID, OwnerEpoch: epoch,
		Data: map[string]any{"until": until.UTC().Format(time.RFC3339)}})
}

// DeadlineMonoNS 返回 run 创建时刻（单调轨）+ 给定时长后的截止单调值。
func (l *Ledger) DeadlineMonoNS(runID string, dur time.Duration) (int64, error) {
	v, err := l.View()
	if err != nil {
		return 0, err
	}
	rs, ok := v.Runs[runID]
	if !ok {
		return 0, fmt.Errorf("ledger: run %s not found", runID)
	}
	return rs.CreatedMonoNS + dur.Nanoseconds(), nil
}

// Exceeded 只按单调时钟比较 deadline。
func (l *Ledger) Exceeded(deadlineMonoNS int64) bool {
	return l.clock.MonoNS() > deadlineMonoNS
}
