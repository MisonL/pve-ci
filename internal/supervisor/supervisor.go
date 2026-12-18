// Supervisor：launchd 分钟级 tick（与 run 无关的独立进程）。
// 规则：锁空闲 + 非终态 run + 租约失效 → 夺锁（epoch 单调抬升）→ 写 timeout_intent →
// 停 VM → 销毁 → 记 lost；幂等：已终态不再动作。锁被占但心跳停滞 → 只告警（设计已知限制）。
package supervisor

import (
	"context"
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
		_ = d.L.Append(ledger.Event{Type: ledger.TypeTimeoutIntent, RunID: runID, OwnerEpoch: tok.Epoch(),
			Data: map[string]any{"vmid": vmid}})
		rep.Fenced = append(rep.Fenced, runID)
		if vmid != 0 && live[vmid] {
			cfgOut, cerr := d.T.QmConfig(ctx, vmid)
			kind, id, ok := "", "", false
			if cerr == nil {
				kind, id, ok = pipeline.VerifyMarker(d.Key, descOfConfig(cfgOut), vmid)
			}
			if cerr != nil || !ok || kind != "run" || id != runID {
				// 文本里出现 run=<id> 不算数：只认绑定 vmid 的有效 HMAC 签名。
				rep.Alerts = append(rep.Alerts, fmt.Sprintf("vm %d does not belong to run %s; abandon", vmid, runID))
				_ = d.L.Append(ledger.Event{Type: ledger.TypeAbandon, RunID: runID, OwnerEpoch: tok.Epoch(),
					Data: map[string]any{"vmid": vmid, "by": "supervisor"}})
				continue
			}
			if ierr := d.intent(ledger.TypeDestroyIssued, runID, map[string]any{"vmid": vmid}, tok.Epoch()); ierr != nil {
				return rep, fmt.Errorf("destroy intent for %d: %w", vmid, ierr)
			}
			_, _ = d.T.QmStop(ctx, vmid)
			if _, derr := d.T.QmDestroy(ctx, pvetransport.QmDestroyParams{VMID: vmid}); derr == nil {
				rep.Destroyed = append(rep.Destroyed, vmid)
				_ = d.L.Append(ledger.Event{Type: ledger.TypeDestroyed, RunID: runID, OwnerEpoch: tok.Epoch(),
					Data: map[string]any{"vmid": vmid}})
			} else {
				rep.Alerts = append(rep.Alerts, fmt.Sprintf("destroy %d: %v", vmid, derr))
			}
		}
		_ = d.L.Append(ledger.Event{Type: ledger.TypeLost, RunID: runID, OwnerEpoch: tok.Epoch(),
			Data: map[string]any{"vmid": vmid, "by": "supervisor"}})
		rep.Lost = append(rep.Lost, runID)
	}
	return rep, nil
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
