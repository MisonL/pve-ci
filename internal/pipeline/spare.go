// Warm spare 与请求合并（v3 §13.3 合并；一期不做 warm spare，见 §25.8）。
// spare 消费 = ledger 内 CAS + PVE 侧 --digest CAS 双重防护；任何一步失败弃用走冷启动。
// 请求合并 = 按 fullKey 的进程间 flock 选主；follower flags 不一致时独立排队。
package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/MisonL/pve-ci/internal/config"
	"github.com/MisonL/pve-ci/internal/journal"
	"github.com/MisonL/pve-ci/internal/ledger"
	"github.com/MisonL/pve-ci/internal/pvetransport"
	"github.com/MisonL/pve-ci/internal/secrets"
)

// markerStillOurs：config 的 description 标记 HMAC 有效且 accept(kind,id) 认可。
func markerStillOurs(cfgText string, key *secrets.Key, vmid int, accept func(kind, id string) bool) bool {
	for _, line := range strings.Split(cfgText, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "description:") {
			continue
		}
		desc := strings.TrimSpace(strings.TrimPrefix(line, "description:"))
		m := reMarker.FindStringSubmatch(desc)
		if m == nil || !accept(m[1], m[2]) {
			return false
		}
		unix, err := strconv.ParseInt(m[4], 10, 64)
		if err != nil {
			return false
		}
		purpose := m[1] + "=" + m[2] + ":" + strconv.Itoa(vmid) + ":" + strconv.FormatInt(unix, 10)
		return key.Verify(purpose, m[3])
	}
	return false
}

// ---------- 请求合并 ----------

type FlagSet struct {
	KeepOnFailure bool `json:"keepOnFailure"`
	NoDestroy     bool `json:"noDestroy"`
	Force         bool `json:"force"`
}

type Coalesce struct {
	dir  string
	mu   sync.Mutex
	held map[string]*os.File
}

func NewCoalesce(dir string) *Coalesce { return &Coalesce{dir: dir, held: map[string]*os.File{}} }

type leaderFile struct {
	RunID string  `json:"runId"`
	Flags FlagSet `json:"flags"`
}

// Acquire 返回 role：leader | follower | queued。follower 附带 leader 的 runID。
func (c *Coalesce) Acquire(key, runID string, flags FlagSet) (string, string, error) {
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return "", "", err
	}
	lockPath := filepath.Join(c.dir, key+".lock")
	leaderPath := filepath.Join(c.dir, key+".leader.json")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return "", "", err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
		b, _ := json.Marshal(leaderFile{RunID: runID, Flags: flags})
		_ = os.WriteFile(leaderPath, b, 0o600)
		c.mu.Lock()
		c.held[key] = f // holder 持有 fd 直到 Release（flock 随 fd 关闭释放）
		c.mu.Unlock()
		return "leader", "", nil
	}
	f.Close()
	// follower：leader 文件可能尚未落盘（竞争窗口），短暂重试
	var lf leaderFile
	for i := 0; i < 100; i++ {
		if b, err := os.ReadFile(leaderPath); err == nil {
			if err := json.Unmarshal(b, &lf); err == nil && lf.RunID != "" {
				break
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
	if lf.RunID == "" {
		return "queued", "", nil
	}
	if lf.Flags != flags {
		return "queued", lf.RunID, nil
	}
	return "follower", lf.RunID, nil
}

// Release 由 leader 在 run 结束时调用（删除 leader 文件并释放 flock）。
func (c *Coalesce) Release(key string) {
	_ = os.Remove(filepath.Join(c.dir, key+".leader.json"))
	c.mu.Lock()
	defer c.mu.Unlock()
	if f := c.held[key]; f != nil {
		_ = f.Close()
		delete(c.held, key)
	}
}

// ---------- warm spare ----------

// ProvisionSpare 一次性短命令：克隆 spare、打 HMAC 标记、记账后返回（无后台常驻写者）。
func ProvisionSpare(ctx context.Context, t pvetransport.Transport, l *ledger.Ledger, key *secrets.Key,
	vmid, templateID int, now time.Time, js ...journal.View) error {
	j := firstJournal(js)

	sid := fmt.Sprintf("s%d", now.Unix())
	ts := strconv.FormatInt(now.Unix(), 10)
	desc := "pve-ci spare=" + sid + " tok=" + key.Sign("spare="+sid+":"+strconv.Itoa(vmid)+":"+ts) + " ts=" + ts
	if err := writeJournal(l, j, "", ledger.TypeSpareProvisionIssued, map[string]any{"vmid": vmid}); err != nil {
		return fmt.Errorf("provision spare intent: %w", err)
	}
	if _, err := t.QmClone(ctx, pvetransport.CloneParams{
		TemplateID: templateID, VMID: vmid, Name: "ci-spare-" + sid, Description: desc,
	}); err != nil {
		return fmt.Errorf("provision spare clone: %w", err)
	}
	zero, tags := 0, "pve-ci"
	if err := t.QmSet(ctx, pvetransport.SetParams{VMID: vmid, Protection: &zero, Tags: &tags}); err != nil {
		return fmt.Errorf("provision spare set: %w", err)
	}
	// 配置指纹：消费时作 --digest CAS 的期望值。
	// PVE 9 的 status/current 不含 digest，只有 /config 有。
	digest, _ := vmConfigDigest(ctx, t, vmid)
	if err := l.Append(ledger.Event{
		Type: ledger.TypeSpareProvisioned, OwnerEpoch: l.CurrentEpoch(),
		Data: map[string]any{"vmid": vmid, "state": "ready", "configDigest": digest},
	}); err != nil {
		return err
	}
	// vmid 预留覆盖 spare（RunID 为空，不生成伪 run）
	return l.Append(ledger.Event{
		Type: ledger.TypeVMIDAllocated, OwnerEpoch: l.CurrentEpoch(),
		Data: map[string]any{"vmid": vmid, "spare": true},
	})
}

// ConsumeSpare 以 PVE --digest CAS 抢占 spare：不符/读回失败 → 销毁弃用，返回 false 走冷启动。
func ConsumeSpare(ctx context.Context, t pvetransport.Transport, l *ledger.Ledger, key *secrets.Key, pcfg *config.Config,
	runID string, vmid int, expectedDigest, runDesc string, js ...journal.View) (bool, error) {
	j := firstJournal(js)
	if err := writeJournal(l, j, "", ledger.TypeSpareConsumeIssued, map[string]any{"vmid": vmid, "runId": runID}); err != nil {
		return false, fmt.Errorf("consume spare intent: %w", err)
	}

	// noteUnknown 记录「弃用未证实」并保留预留；连记录都写不进时把错误交给调用方（不吞）。
	noteUnknown := func(msg string) error {
		if aerr := l.Append(ledger.Event{Type: ledger.TypeUnknownOp, OwnerEpoch: l.CurrentEpoch(),
			Data: map[string]any{"vmid": vmid, "op": "spare_discard", "err": msg}}); aerr != nil {
			return fmt.Errorf("spare discard record (%s): %w", msg, aerr)
		}
		return nil
	}
	discard := func(reason string) error {
		// 归属复核：标记必须仍是本 spare 的有效 HMAC，才允许销毁（与 reap 同一纪律）
		cfgText := ""
		if cfgOut, cerr := t.QmConfig(ctx, vmid); cerr == nil {
			cfgText = string(cfgOut)
		}
		if !markerStillOurs(cfgText, key, vmid, func(kind, id string) bool {
			return kind == "spare" || (kind == "run" && id == runID)
		}) {
			return noteUnknown("ownership-unconfirmed")
		}
		if err := writeJournal(l, j, "", ledger.TypeSpareDiscardIssued, map[string]any{"vmid": vmid, "reason": reason}); err != nil {
			return noteUnknown(err.Error())
		}
		// 销毁证明纪律：destroy 成功、config 真消失、卷在所有相关存储无残留才记 discarded/destroyed；
		// 否则记 unknown 保预留。备机原则上已停机，但若它正在运行 qm destroy 会拒绝——先强制停机。
		_, _ = t.QmStop(ctx, vmid)
		if _, derr := t.QmDestroy(ctx, pvetransport.QmDestroyParams{VMID: vmid}); derr != nil {
			return noteUnknown(derr.Error())
		}
		if _, cerr := t.QmConfig(ctx, vmid); cerr == nil || !isConfigGone(cerr) {
			return noteUnknown("config-verify-unresolved")
		}
		thin := ""
		if pcfg != nil {
			thin = pcfg.Storage.Thin
		}
		if rerr := ResidueProof(ctx, t, thin, vmid, volidsFromConfig([]byte(cfgText))); rerr != nil {
			return noteUnknown(rerr.Error())
		}
		if aerr := l.Append(ledger.Event{Type: ledger.TypeSpareDiscarded, OwnerEpoch: l.CurrentEpoch(),
			Data: map[string]any{"vmid": vmid, "reason": reason}}); aerr != nil {
			return fmt.Errorf("spare discarded event: %w", aerr)
		}
		if aerr := l.Append(ledger.Event{Type: ledger.TypeDestroyed, OwnerEpoch: l.CurrentEpoch(),
			Data: map[string]any{"vmid": vmid}}); aerr != nil {
			return fmt.Errorf("spare destroyed event: %w", aerr)
		}
		return nil
	}
	if err := t.QmSet(ctx, pvetransport.SetParams{VMID: vmid, Digest: &expectedDigest, Description: &runDesc}); err != nil {
		if derr := discard(err.Error()); derr != nil {
			return false, derr
		}
		return false, nil
	}
	cfg, cerr := t.QmConfig(ctx, vmid)
	if cerr != nil || !strings.Contains(string(cfg), "run="+runID) {
		if derr := discard("readback-mismatch"); derr != nil {
			return false, derr
		}
		return false, nil
	}
	// 预留转移：vmid 现在归 run（此前极短崩溃窗内 vmid 预留 RunID 为空，
	// 由 reconcile lost→reap 收敛，不会与冷克隆撞号）
	if err := l.Append(ledger.Event{Type: ledger.TypeVMIDAllocated, OwnerEpoch: l.CurrentEpoch(),
		Data: map[string]any{"vmid": vmid, "runId": runID}}); err != nil {
		return false, err
	}
	if err := l.Append(ledger.Event{Type: ledger.TypeSpareConsumed, OwnerEpoch: l.CurrentEpoch(),
		Data: map[string]any{"vmid": vmid, "runId": runID}}); err != nil {
		return false, err
	}
	return true, nil
}

// ReadySpares：账本里当前 ready（未消费/未弃用/未销毁）的 spare vmid 列表。
func ReadySpares(l *ledger.Ledger) ([]int, error) {
	evs, err := l.Events()
	if err != nil {
		return nil, err
	}
	ready := map[int]bool{}
	for _, e := range evs {
		vmid, ok := dataIntAny(e.Data, "vmid")
		if !ok {
			continue
		}
		switch e.Type {
		case ledger.TypeSpareProvisioned:
			ready[vmid] = true
		case ledger.TypeSpareConsumed, ledger.TypeSpareDiscarded, ledger.TypeDestroyed:
			delete(ready, vmid)
		}
	}
	ids := make([]int, 0, len(ready))
	for v := range ready {
		ids = append(ids, v)
	}
	sort.Ints(ids)
	return ids, nil
}

// ReadySparesVerified：ReadySpares 基础上校验 PVE status/current digest 与记录一致；
// 传输失败按"存在"计入（保守防叠备机），仅 digest 明确不符才排除。
func ReadySparesVerified(ctx context.Context, t pvetransport.Transport, l *ledger.Ledger) ([]int, error) {
	ids, err := ReadySpares(l)
	if err != nil {
		return nil, err
	}
	evs, err := l.Events()
	if err != nil {
		return nil, err
	}
	recorded := map[int]string{}
	for _, e := range evs {
		if e.Type == ledger.TypeSpareProvisioned {
			if vmid, ok := dataIntAny(e.Data, "vmid"); ok {
				if dg, ok := e.Data["configDigest"].(string); ok {
					recorded[vmid] = dg
				}
			}
		}
	}
	var out []int
	for _, vmid := range ids {
		want := recorded[vmid]
		if want == "" {
			// 记空指纹的 spare 无法做 digest CAS：既不能安全消费，也不能占住名额
			continue
		}
		got, gerr := vmConfigDigest(ctx, t, vmid)
		if gerr != nil {
			out = append(out, vmid) // 传输失败按存在计，保守防叠备机
			continue
		}
		if got == want {
			out = append(out, vmid)
		}
	}
	return out, nil
}

// vmConfigDigest 读 VM 配置的 digest（CAS 期望值）。
// PVE 9 的 status/current 不含 digest；调用方按 err 区分“传输失败”与“指纹为空”。
func vmConfigDigest(ctx context.Context, t pvetransport.Transport, vmid int) (string, error) {
	out, err := t.PveshGet(ctx, pvetransport.PveshPath{Kind: pvetransport.PQemuConfig, VMID: vmid})
	if err != nil {
		return "", err
	}
	var st struct {
		Digest string `json:"digest"`
	}
	_ = json.Unmarshal(out, &st)
	return st.Digest, nil
}
