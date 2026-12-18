// Supervisor：launchd 分钟级 tick（与 run 无关的独立进程）。
// 规则：锁空闲 + 非终态 run + 租约失效 → 夺锁（epoch 单调抬升）→ 写 timeout_intent →
// 停 VM → 销毁 → 记 lost；幂等：已终态不再动作。锁被占但心跳停滞 → 只告警（设计已知限制）。
package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/MisonL/pve-ci/internal/config"
	"github.com/MisonL/pve-ci/internal/journal"
	"github.com/MisonL/pve-ci/internal/ledger"
	"github.com/MisonL/pve-ci/internal/lock"
	"github.com/MisonL/pve-ci/internal/pipeline"
	"github.com/MisonL/pve-ci/internal/pvetransport"
	"github.com/MisonL/pve-ci/internal/secrets"
)

type Deps struct {
	T        pvetransport.Transport
	L        *ledger.Ledger
	Cfg      *config.Config
	StateDir string
	Now      func() time.Time
	// Key 是所有权标记 HMAC key；任何 destroy 前必须验签，nil/不匹配只告警不动 VM。
	Key *secrets.Key
	// J 是事件写入视界（v3 走 store）；nil 时回退到 L。
	J journal.View
}

func (d *Deps) intent(typ, runID string, data map[string]any, epoch uint64) error {
	if d.J != nil {
		return d.J.Append(context.Background(), typ, data)
	}
	return d.L.Append(ledger.Event{Type: typ, RunID: runID, OwnerEpoch: epoch, Data: data})
}

type Report struct {
	Fenced    []string `json:"fenced"`
	Destroyed []int    `json:"destroyed"`
	Lost      []string `json:"lost"`
	Alerts    []string `json:"alerts"`
}

func (d *Deps) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

func leaseStale(rs *ledger.RunState, now time.Time) bool {
	ttl := 90 * time.Second
	for _, ev := range rs.Events {
		if ev.Type == ledger.TypeRunCreated {
			if s, ok := ev.Data["ttl"].(string); ok {
				if parsed, err := time.ParseDuration(s); err == nil {
					ttl = parsed
				}
			}
		}
	}
	if len(rs.Events) == 0 {
		return false
	}
	return now.Sub(rs.Events[len(rs.Events)-1].TS) > 3*ttl
}

func vmidOf(view *ledger.View, runID string) int {
	for vmid, rid := range view.VMIDsAllocated {
		if rid == runID {
			return vmid
		}
	}
	return 0
}

// Tick 执行一轮监督。锁被运行中的 run 持有时（ErrHeld）不做任何 PVE 写。
func Tick(ctx context.Context, d Deps) (Report, error) {
	var rep Report
	// 先读心跳再夺锁：Acquire 会覆盖 leader.json，之后就读不到死者的记录了
	prior, priorErr := lock.ReadLeaderInfo(d.StateDir)
	tok, err := lock.Acquire(d.StateDir, lock.LeaseSpec{PID: -1, TTL: 120 * time.Second})
	if err != nil {
		if held, ok := err.(*lock.ErrHeld); ok || strings.Contains(err.Error(), "lease held") {
			_ = held
			// 判据统一：锁被占时以 leader.json 心跳为准（新鲜则安静相位不误报；以心跳失效为 stale 信号）
			info, ierr := lock.ReadLeaderInfo(d.StateDir)
			if ierr == nil && info.TTL != "" {
				ttl, terr := time.ParseDuration(info.TTL)
				if terr == nil && d.now().Sub(info.HeartbeatAt) <= 3*ttl {
					return rep, nil // 心跳新鲜：安静相位（如长 build）不告警
				}
			}
			view, verr := d.L.View()
			if verr == nil {
				for runID, rs := range view.Runs {
					if !rs.Terminal {
						rep.Alerts = append(rep.Alerts, fmt.Sprintf("lease held but leader heartbeat/ledger stale (run %s)", runID))
					}
				}
			}
			return rep, nil
		}
		return rep, err
	}
	defer tok.Release()

	view, err := d.L.View()
	if err != nil {
		return rep, err
	}
	qmRows, err := d.T.QmList(ctx)
	if err != nil {
		return rep, err
	}
	live := map[int]bool{}
	for _, r := range qmRows {
		live[r.VMID] = true
	}
	ownerGone := ownerDied(prior, priorErr, d.now())
	for runID, rs := range view.Runs {
		if rs.Terminal || (!leaseStale(rs, d.now()) && !ownerGone) {
			continue
		}
		vmid := vmidOf(view, runID)
		_ = d.intent(ledger.TypeTimeoutIntent, runID, map[string]any{"vmid": vmid}, tok.Epoch())
		rep.Fenced = append(rep.Fenced, runID)
		if vmid != 0 && live[vmid] {
			cfgOut, cerr := d.T.QmConfig(ctx, vmid)
			if cerr != nil && !pipeline.ConfigGone(cerr) {
				// 传输/节点错误不代表 VM 不属于该 run：不写 abandon、不销毁，保持非终态等下一轮。
				rep.Alerts = append(rep.Alerts, fmt.Sprintf("vm %d config check for run %s failed: %v (kept non-terminal)", vmid, runID, cerr))
				continue
			}
			if cerr != nil {
				// config 明确 not-found：VM 已消失，与「不在场」同口径走缺席证明。
				if perr := d.absentProof(ctx, vmid, destroyIssuedVolids(rs, vmid)); perr != nil {
					rep.Alerts = append(rep.Alerts, fmt.Sprintf("vm %d config gone but residue unproven: %v (run %s kept non-terminal)", vmid, perr, runID))
					continue
				}
			} else {
				kind, id, ok := pipeline.VerifyMarker(d.Key, descOfConfig(cfgOut), vmid)
				if !ok || kind != "run" || id != runID {
					// 文本里出现 run=<id> 不算数：只认绑定 vmid 的有效 HMAC 签名。
					rep.Alerts = append(rep.Alerts, fmt.Sprintf("vm %d does not belong to run %s; abandon", vmid, runID))
					_ = d.intent(ledger.TypeAbandon, runID, map[string]any{"vmid": vmid, "by": "supervisor"}, tok.Epoch())
					continue
				}
				volids := pipeline.VolidsFromConfig(cfgOut)
				// 意图带卷清单：崩溃重启后 VM 已消失，下一轮靠它核 thin 残留。
				if ierr := d.intent(ledger.TypeDestroyIssued, runID, map[string]any{"vmid": vmid, "volids": volids}, tok.Epoch()); ierr != nil {
					return rep, fmt.Errorf("destroy intent for %d: %w", vmid, ierr)
				}
				_, _ = d.T.QmStop(ctx, vmid)
				if _, derr := d.T.QmDestroy(ctx, pvetransport.QmDestroyParams{VMID: vmid}); derr != nil {
					// 销毁未成功：不写 lost，run 保持非终态、分配保留，下一轮继续收敛。
					rep.Alerts = append(rep.Alerts, fmt.Sprintf("destroy %d: %v (run %s kept non-terminal)", vmid, derr, runID))
					continue
				}
				// 销毁必须被证明（config 消失 + 卷无残留）；未证实同样不写 lost。
				if perr := d.destroyProof(ctx, vmid, volids); perr != nil {
					rep.Alerts = append(rep.Alerts, fmt.Sprintf("destroy %d unproven: %v (run %s kept non-terminal)", vmid, perr, runID))
					continue
				}
				rep.Destroyed = append(rep.Destroyed, vmid)
				// destroyed 是销毁证明：写失败不得吞，保持非终态等下一轮。
				if ierr := d.intent(ledger.TypeDestroyed, runID, map[string]any{"vmid": vmid}, tok.Epoch()); ierr != nil {
					rep.Alerts = append(rep.Alerts, fmt.Sprintf("destroyed intent for %d: %v (run %s kept non-terminal)", vmid, ierr, runID))
					continue
				}
			}
		} else if vmid != 0 {
			// VM 不在场：仍须证明 thin 存储无该 vmid 的磁盘残留，否则不写 lost。
			// 与 worker 同口径：同时核对 destroy_issued 记录的卷清单与 vm-<vmid>-disk-* 命名。
			if perr := d.absentProof(ctx, vmid, destroyIssuedVolids(rs, vmid)); perr != nil {
				rep.Alerts = append(rep.Alerts, fmt.Sprintf("vm %d gone but residue unproven: %v (run %s kept non-terminal)", vmid, perr, runID))
				continue
			}
		}
		if ierr := d.intent(ledger.TypeLost, runID, map[string]any{"vmid": vmid, "by": "supervisor"}, tok.Epoch()); ierr != nil {
			rep.Alerts = append(rep.Alerts, fmt.Sprintf("lost intent for %s: %v", runID, ierr))
			continue
		}
		rep.Lost = append(rep.Lost, runID)
	}
	return rep, nil
}

// eventInt 从事件 Data 里取整数（ledger scan 用 UseNumber 解码，值为 json.Number）。
func eventInt(v any) int {
	switch n := v.(type) {
	case json.Number:
		i, err := n.Int64()
		if err != nil {
			return 0
		}
		return int(i)
	case float64:
		return int(n)
	case int:
		return n
	}
	return 0
}

// destroyIssuedVolids 从 run 事件流里取 destroy_issued 记录的卷清单（按 vmid 过滤），
// 与 worker.absentVMProof 读 store 事件的口径一致。
func destroyIssuedVolids(rs *ledger.RunState, vmid int) []string {
	var out []string
	if rs == nil {
		return nil
	}
	for _, ev := range rs.Events {
		if ev.Type != ledger.TypeDestroyIssued {
			continue
		}
		if v := eventInt(ev.Data["vmid"]); v != 0 && v != vmid {
			continue
		}
		raw, _ := ev.Data["volids"].([]any)
		for _, x := range raw {
			if s, ok := x.(string); ok && s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

// absentProof：VM 已不在场（读不到 config）时证明 thin 存储无该 vmid 的磁盘残留。
// thin 未配置、查询失败或发现记录卷/ vm-<vmid>-disk-* 卷都算未证实。
func (d *Deps) absentProof(ctx context.Context, vmid int, volids []string) error {
	if d.Cfg == nil || d.Cfg.Storage.Thin == "" {
		return errors.New("thin storage not configured for residue check")
	}
	content, err := d.T.PveshGet(ctx,
		pvetransport.PveshPath{Kind: pvetransport.PStorageContent, Storage: d.Cfg.Storage.Thin})
	if err != nil {
		return fmt.Errorf("residue check: %w", err)
	}
	if r := pipeline.ThinResidue(content, vmid, volids); r != "" {
		return fmt.Errorf("residue: %s", r)
	}
	return nil
}

// destroyProof 核验销毁已落地：config 明确消失 + 原磁盘卷在 thin 存储中无残留。
// 传输错误、VM 仍在场、卷残留、存储未配置或查询失败一律按“未证实”处理。
// 空卷清单不跳过检查：按 vm-<vmid>-disk-* 命名兜底（与 absentProof/worker 同口径）。
func (d *Deps) destroyProof(ctx context.Context, vmid int, volids []string) error {
	if _, err := d.T.QmConfig(ctx, vmid); err == nil {
		return errors.New("VM still present")
	} else if !pipeline.ConfigGone(err) {
		return fmt.Errorf("config check: %w", err)
	}
	if d.Cfg == nil || d.Cfg.Storage.Thin == "" {
		return errors.New("thin storage not configured for residue check")
	}
	content, err := d.T.PveshGet(ctx,
		pvetransport.PveshPath{Kind: pvetransport.PStorageContent, Storage: d.Cfg.Storage.Thin})
	if err != nil {
		return fmt.Errorf("residue check: %w", err)
	}
	if r := pipeline.ThinResidue(content, vmid, volids); r != "" {
		return fmt.Errorf("residue: %s", r)
	}
	return nil
}

// descOfConfig 从 qm config 文本提取 description 字段（所有权标记所在处）。
func descOfConfig(cfg []byte) string {
	for _, line := range strings.Split(string(cfg), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "description:") {
			return strings.TrimSpace(strings.TrimPrefix(line, "description:"))
		}
	}
	return ""
}

// ownerDied：锁已空闲时判断上一个持锁进程是否已经不在了。
// SIGKILL 后 flock 由内核释放、心跳停在死亡时刻——此时离 deadline 可能还很远，
// 但现场必须收（spec：墙钟 + 心跳失效 + 锁实况）。PID 不可见时退回心跳年龄判据。
func ownerDied(prior lock.LeaderInfo, readErr error, now time.Time) bool {
	if readErr != nil || prior.PID <= 0 {
		return false
	}
	if !processAlive(prior.PID) {
		return true
	}
	if prior.TTL != "" {
		if ttl, err := time.ParseDuration(prior.TTL); err == nil && now.Sub(prior.HeartbeatAt) > 3*ttl {
			return true
		}
	}
	return false
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return p.Signal(syscall.Signal(0)) == nil
}
