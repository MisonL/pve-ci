// Package ledger 是 append-only JSONL 写前账本（v3 §15.2 写前账本与恢复协议）：
// 每次 Append 前校验 owner epoch（旧 epoch 一律 ErrFenced 拒写）、写后 fdatasync；
// View 全量重放并容错半行；时间为墙钟 + 进程内单调双轨，deadline 判定只看单调。
//
// 轮转是有意不做的，不是漏掉：账本是 View 全量重放的唯一来源，删历史 = 删事实，
// 重放会给出错误的 run 状态；server 模式（v3）不用这个文件，状态在 SQLite ci.db，
// 只有本地 `pve-ci run` 还在写，实测增速约 20 KiB/run（2026-12-21 本地账本两周累计
// 292 KiB），而 scan 已是流式、峰值内存 = 单行。真要瘦身只能"分段 + 跨段重放"，
// 即在 Open 时按顺序读 ledger.jsonl.<n> 旧段并保留链尾，绝不能在原地删行。
// 为了让增长不静默，Open 遇到超过 ledgerSizeWarnThreshold 的账本会往 stderr 告警。
package ledger

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MisonL/pve-ci/internal/clock"
	"github.com/MisonL/pve-ci/internal/lock"
)

// 事件类型闭集（v3 §15.2 序列 + 附录 A + 恢复/回收事件）。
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

// seamBeforeHeadCheck 是测试缝：scan 读完事件文件、读锚点之前调用（生产为 nil）。
// 用于构造「两次读取之间写者又追加了一条事件」的并发窗口。
var seamBeforeHeadCheck func(path string)

var ErrFenced = lock.ErrFenced

// ledgerSizeWarnThreshold 是「账本大到该有人看一眼」的告警线，默认 16 MiB
// （约 80 万行；本地账本实测两周 292 KiB，触发即说明写入侧或保留策略异常）。
var ledgerSizeWarnThreshold int64 = 16 << 20

// ledgerWarnOut 是告警出口（测试可替换）。
var ledgerWarnOut io.Writer = os.Stderr

type Event struct {
	Seq        uint64         `json:"seq"`
	Prev       string         `json:"prev,omitempty"`
	TS         time.Time      `json:"ts"`
	MonoNS     int64          `json:"monoNs"`
	Type       string         `json:"type"`
	RunID      string         `json:"runId,omitempty"`
	OwnerEpoch uint64         `json:"ownerEpoch"`
	OpID       string         `json:"opId,omitempty"`
	Data       map[string]any `json:"data,omitempty"`
}

type Ledger struct {
	mu       sync.Mutex
	path     string
	f        *os.File
	epoch    EpochSource
	clock    clock.Clock
	lastSeq  uint64
	lastHash string // 最后一条可解析事件行的 sha256（哈希链尾）
	chained  bool   // 已有事件带 prev：此后每条都必须接链
}

func Open(path string, ep EpochSource, clk clock.Clock) (*Ledger, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("ledger: mkdir: %w", err)
	}
	l := &Ledger{path: path, epoch: ep, clock: clk}
	// 账本不做轮转（见包注释），所以增长要可见：越过阈值就在 stderr 说一次。
	if fi, err := os.Stat(path); err == nil && fi.Size() >= ledgerSizeWarnThreshold {
		fmt.Fprintf(ledgerWarnOut, "ledger: %s 已达 %d KiB，超过告警线 %d KiB；账本按设计不轮转（历史是 View 重放的唯一来源，不要原地删行），请核对写入量与保留策略\n",
			path, fi.Size()>>10, ledgerSizeWarnThreshold>>10)
	}
	// 扫描已有内容：确定 lastSeq/lastHash（半行/坏行容错）；扫描同时校验哈希链与 seq 单调。
	if _, err := l.scan(func(ev *Event) error {
		if ev.Seq > l.lastSeq {
			l.lastSeq = ev.Seq
		}
		return nil
	}); err != nil {
		return nil, err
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
	// 哈希链：每条事件带上一行的摘要，读路径据此发现历史被改。
	ev.Prev = l.lastHash
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(b)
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
	l.lastHash = hex.EncodeToString(sum[:])
	if ev.Prev != "" {
		l.chained = true
	}
	// 链尾锚点：把最后一条事件的 seq+摘要单独记在 <ledger>.head，读路径据此发现
	// 「最后一行被改写或截掉」——纯哈希链只能保证中间行可验。锚点写失败时删掉它、
	// 降级为无锚点模式（不能因为辅助事实写不进去就把已落盘的事件报成失败）。
	if err := writeHead(l.path, ev.Seq, l.lastHash); err != nil {
		_ = os.Remove(headPath(l.path))
	}
	return nil
}

// headPath 是账本链尾锚点文件。
func headPath(ledgerPath string) string { return ledgerPath + ".head" }

// writeHead 原子更新链尾锚点（tmp 写出并 fsync → rename → fsync 目录）。
// 不 fsync 的话掉电后锚点可能停在旧事件上；读路径把"锚点落后"当良性，见 scan。
func writeHead(ledgerPath string, seq uint64, hash string) error {
	p := headPath(ledgerPath)
	// 唯一临时名：两个进程同时写锚点（Append 与 scan 自愈）时，固定 .tmp 会互相
	// O_TRUNC，极端情况下 rename 发布一个空锚点。
	f, err := os.CreateTemp(filepath.Dir(p), ".head-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()
	if _, werr := fmt.Fprintf(f, "%d %s\n", seq, hash); werr != nil {
		f.Close()
		return werr
	}
	if serr := f.Sync(); serr != nil {
		f.Close()
		return serr
	}
	if cerr := f.Close(); cerr != nil {
		return cerr
	}
	if rerr := os.Rename(tmp, p); rerr != nil {
		return rerr
	}
	cleanup = false
	if d, derr := os.Open(filepath.Dir(p)); derr == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// scan 流式解析全部能解析的行（不把整个文件读进内存）；坏行（含结尾半行）跳过并计数。
// 同时校验两条账本不变量，违反即失败关闭：
//   - seq 严格递增：seq 由进程内分配，两个写者或手工拼接会写出重复/回退的 seq，
//     静默接受时 View 里后一条会覆盖前一条；
//   - 哈希链：新写的事件带 prev（上一行的 sha256）；出现带链事件之后，每条都必须接链。
//     旧文件（全部不带 prev）保持可读，从下一次追加开始接链。
//     局限：链尾（最后一条事件）自身没有后续事件锚定，单独改写/截断它无法被链发现；
//     这属于无签名哈希链的固有边界，防的是「改历史中间行」，不是「改最后一行」。
func (l *Ledger) scan(fn func(ev *Event) error) (int, error) {
	f, err := os.Open(l.path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("ledger: read: %w", err)
	}
	defer f.Close()
	var (
		bad      int
		lastSeq  uint64
		lastHash string
		chained  bool
		first    = true
	)
	sc := bufio.NewScanner(f)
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
		if !first && ev.Seq <= lastSeq {
			return bad, fmt.Errorf("ledger: seq not increasing at seq %d (%s)", ev.Seq, ev.Type)
		}
		if ev.Prev != "" {
			if ev.Prev != lastHash {
				return bad, fmt.Errorf("ledger: hash chain broken at seq %d (%s)", ev.Seq, ev.Type)
			}
			chained = true
		} else if chained {
			return bad, fmt.Errorf("ledger: unchained event seq %d (%s) after chained events", ev.Seq, ev.Type)
		}
		sum := sha256.Sum256(line)
		lastHash = hex.EncodeToString(sum[:])
		first = false
		if ev.Seq > lastSeq {
			lastSeq = ev.Seq
		}
		if fn != nil {
			if err := fn(&ev); err != nil {
				return bad, err
			}
		}
	}
	if err := sc.Err(); err != nil {
		// 超长行/读错误：不能当成「文件到此为止」静默截断。
		return bad, fmt.Errorf("ledger: scan: %w", err)
	}
	// 有锚点时校验链尾：最后一条事件被改写（摘要不符）或被截掉（seq 回退）都会报错。
	if seamBeforeHeadCheck != nil {
		seamBeforeHeadCheck(l.path)
	}
	if b, err := os.ReadFile(headPath(l.path)); err == nil {
		fields := strings.Fields(string(b))
		if len(fields) != 2 {
			return bad, fmt.Errorf("ledger: malformed head anchor %s", headPath(l.path))
		}
		wantSeq, serr := strconv.ParseUint(fields[0], 10, 64)
		switch {
		case serr != nil:
			return bad, fmt.Errorf("ledger: malformed head anchor seq %q", fields[0])
		case wantSeq > lastSeq:
			// 读到文件与读到锚点之间可能有别的进程刚 Append：重读一次文件再判定，
			// 否则并发写者的正常窗口会被误报成篡改。
			seq2, hash2, ok2 := lastEventOf(l.path)
			switch {
			case ok2 && seq2 > wantSeq:
				lastSeq, lastHash = seq2, hash2
				_ = writeHead(l.path, seq2, hash2)
			case ok2 && seq2 == wantSeq && hash2 == fields[1]:
				lastSeq, lastHash = seq2, hash2
			case ok2 && seq2 >= wantSeq:
				return bad, fmt.Errorf("ledger: head anchor mismatch (last event modified: anchor seq %d, file seq %d)", wantSeq, seq2)
			default:
				return bad, fmt.Errorf("ledger: head anchor is ahead of the file (anchor seq %d, file seq %d)", wantSeq, lastSeq)
			}
		case wantSeq == lastSeq && fields[1] != lastHash:
			return bad, fmt.Errorf("ledger: head anchor mismatch (last event modified: anchor seq %d)", wantSeq)
		case wantSeq < lastSeq:
			// 锚点落后是良性窗口（事件已 fsync、锚点 rename/fsync 尚未完成，或掉电丢锚点）：
			// 失败关闭会让账本永久打不开。这里接受并顺手把锚点修到当前链尾。
			_ = writeHead(l.path, lastSeq, lastHash)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return bad, fmt.Errorf("ledger: read head anchor: %w", err)
	}
	// 链尾同步回账本对象：Open 之后的下一次 Append 要接在这条链上。
	// lastSeq 一并同步（自愈/重读可能已把链尾前移），否则 Append 会撞 seq。
	l.lastSeq, l.lastHash, l.chained = lastSeq, lastHash, chained
	return bad, nil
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
	var evs []Event
	_, err := l.scan(func(ev *Event) error {
		evs = append(evs, *ev)
		return nil
	})
	return evs, err
}

// View 全量重放生成派生视图（v1 规模下线性扫描足够，不做增量缓存）。
func (l *Ledger) View() (*View, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.viewLocked()
}

func (l *Ledger) viewLocked() (*View, error) {
	v := &View{Runs: map[string]*RunState{}, VMIDsAllocated: map[int]string{}}
	if _, err := l.scan(func(ev *Event) error {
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
		return nil
	}); err != nil {
		return nil, err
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

// lastEventOf 重新流式读取文件，返回最后一条可解析事件的 seq 与行摘要。
// 只用于「锚点领先文件」时的复核：并发写者可能在两次读取之间落了一条事件。
func lastEventOf(path string) (uint64, string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", false
	}
	defer f.Close()
	var (
		seq  uint64
		hash string
		ok   bool
	)
	sc := bufio.NewScanner(f)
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
			continue
		}
		sum := sha256.Sum256(line)
		seq, hash, ok = ev.Seq, hex.EncodeToString(sum[:]), true
	}
	return seq, hash, ok
}
