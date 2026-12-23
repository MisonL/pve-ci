// Package pipeline 是 run 编排与恢复逻辑。本文件的 Reconcile 以 PVE 实况为事实源，
// 与账本双向修正：lost/adopt/abandon、销毁证明（卷清单核对）与任务收敛检查（v3 §15.2 写前账本与恢复协议）。
package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/MisonL/pve-ci/internal/clock"
	"github.com/MisonL/pve-ci/internal/config"
	"github.com/MisonL/pve-ci/internal/journal"
	"github.com/MisonL/pve-ci/internal/ledger"
	"github.com/MisonL/pve-ci/internal/pvetransport"
	"github.com/MisonL/pve-ci/internal/secrets"
)

type Report struct {
	Adopted        []string
	Lost           []string
	Abandoned      []string
	Freed          []string
	Residues       map[string][]string
	WaitingForTask []string
}

func defaultLeaseTTL() time.Duration { return 90 * time.Second }

func leaseTTL(rs *ledger.RunState) time.Duration {
	for _, ev := range rs.Events {
		if ev.Type == ledger.TypeRunCreated {
			if s, ok := ev.Data["ttl"].(string); ok {
				if d, err := time.ParseDuration(s); err == nil {
					return d
				}
			}
		}
	}
	return defaultLeaseTTL()
}

func lastEventTS(rs *ledger.RunState) time.Time {
	if len(rs.Events) == 0 {
		return time.Time{}
	}
	return rs.Events[len(rs.Events)-1].TS
}

func leaseStale(rs *ledger.RunState, clk clock.Clock) bool {
	return clk.Now().UTC().Sub(lastEventTS(rs)) > 3*leaseTTL(rs)
}

func vmidOf(view *ledger.View, runID string) int {
	for vmid, rid := range view.VMIDsAllocated {
		if rid == runID {
			return vmid
		}
	}
	return 0
}

func destroyIssued(rs *ledger.RunState) (volids []string, upid string, vmid int, ok bool) {
	for i := range rs.Events {
		ev := &rs.Events[i]
		if ev.Type == ledger.TypeDestroyIssued {
			ok = true
			if n, k := dataIntAny(ev.Data, "vmid"); k {
				vmid = n
			}
			if s, k := ev.Data["upid"].(string); k {
				upid = s
			}
			if raw, k := ev.Data["volids"].([]any); k {
				for _, v := range raw {
					if s, k := v.(string); k {
						volids = append(volids, s)
					}
				}
			}
		}
	}
	return volids, upid, vmid, ok
}

// taskSettled 用 pvesh tasks/<upid>/status 证明销毁任务已收敛（非运行终态）。
func taskSettled(ctx context.Context, t pvetransport.Transport, node, upid string) (bool, error) {
	if upid == "" {
		return true, nil
	}
	out, err := t.TaskStatus(ctx, upid)
	if err != nil {
		return false, err
	}
	var st struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(out, &st); err != nil {
		return false, fmt.Errorf("reconcile: parse task status: %w", err)
	}
	return st.Status != "running", nil
}

// destroyResidueCheck：销毁后核对该 VM 的磁盘卷在所有相关存储上都不再存在
// （空卷清单也按 vm-<vmid>-disk-<digits> 兜底；非 thin 存储的卷同样要查）。
func destroyResidueCheck(ctx context.Context, t pvetransport.Transport, thin string, vmid int, volids []string) error {
	return ResidueProof(ctx, t, thin, vmid, volids)
}

func Reconcile(ctx context.Context, t pvetransport.Transport, l *ledger.Ledger, clk clock.Clock, cfg *config.Config, key *secrets.Key, js ...journal.View) (Report, error) {
	j := firstJournal(js)
	rep := Report{Residues: map[string][]string{}}
	view, err := l.View()
	if err != nil {
		return rep, err
	}
	rows, err := t.QmList(ctx)
	if err != nil {
		return rep, fmt.Errorf("reconcile: qm list: %w", err)
	}
	live := map[int]pvetransport.VMRow{}
	for _, r := range rows {
		live[r.VMID] = r
	}

	for runID, rs := range view.Runs {
		if rs.Terminal || !leaseStale(rs, clk) {
			continue
		}
		appendEvent := func(typ string, data map[string]any) error {
			return writeJournal(l, j, runID, typ, data)
		}
		vmid := vmidOf(view, runID)

		if row, alive := live[vmid]; alive && vmid != 0 {
			_ = row
			cfgOut, err := t.QmConfig(ctx, vmid)
			if err != nil {
				return rep, fmt.Errorf("reconcile: read config %d: %w", vmid, err)
			}
			kind, id, marked := VerifyMarker(key, descOfConfig(cfgOut), vmid)
			if marked && kind == "run" && id == runID {
				if _, upid, _, issued := destroyIssued(rs); issued {
					settled, err := taskSettled(ctx, t, cfg.Node, upid)
					if err != nil {
						return rep, err
					}
					if !settled {
						rep.WaitingForTask = append(rep.WaitingForTask, runID)
						continue
					}
				}
				if err := appendEvent(ledger.TypeAdopt, map[string]any{"vmid": vmid, "action": "adopt_teardown"}); err != nil {
					return rep, err
				}
				// 认领 = 执行收尾：stop → destroy → config-gone + 卷残留证明；失败留待下一轮/人工。
				// 意图必须先落账（带卷清单）：残留未证实时下一轮 VM 已消失，只能靠这里记下的
				// destroy_issued + volids 继续核卷，否则会被当成无证明的 lost 收口。
				volids := volidsFromConfig(cfgOut)
				if err := appendEvent(ledger.TypeDestroyIssued, map[string]any{
					"vmid": vmid, "volids": toAny(volids), "by": "adopt",
				}); err != nil {
					return rep, err
				}
				_, _ = t.QmStop(ctx, vmid)
				if _, derr := t.QmDestroy(ctx, pvetransport.QmDestroyParams{VMID: vmid}); derr == nil {
					if _, cerr := t.QmConfig(ctx, vmid); cerr != nil && isConfigGone(cerr) {
						if rerr := destroyResidueCheck(ctx, t, cfg.Storage.Thin, vmid, volids); rerr == nil {
							if err := appendEvent(ledger.TypeDestroyed, map[string]any{"vmid": vmid}); err != nil {
								return rep, err
							}
							if err := appendEvent(ledger.TypeLost, map[string]any{"vmid": vmid, "by": "adopt"}); err != nil {
								return rep, err
							}
						} else {
							_ = appendEvent(ledger.TypeUnknownOp, map[string]any{"vmid": vmid, "op": "adopt_residue", "err": rerr.Error()})
						}
					} else {
						_ = appendEvent(ledger.TypeUnknownOp, map[string]any{"vmid": vmid, "op": "adopt_verify"})
					}
				} else {
					_ = appendEvent(ledger.TypeUnknownOp, map[string]any{"vmid": vmid, "op": "adopt_destroy", "err": derr.Error()})
				}
				rep.Adopted = append(rep.Adopted, runID)
			} else {
				if err := appendEvent(ledger.TypeAbandon, map[string]any{"vmid": vmid}); err != nil {
					return rep, err
				}
				rep.Abandoned = append(rep.Abandoned, runID)
			}
			continue
		}

		// VM 不在实况中
		volids, upid, evVMID, issued := destroyIssued(rs)
		if vmid == 0 {
			// 上一轮 destroyed 已释放分配：vmid 从销毁意图里取回，残留核对与 lost 仍需它。
			vmid = evVMID
		}
		if issued {
			settled, err := taskSettled(ctx, t, cfg.Node, upid)
			if err != nil {
				return rep, err
			}
			if !settled {
				rep.WaitingForTask = append(rep.WaitingForTask, runID)
				continue
			}
			// 销毁证明：本轮卷必须从所有相关存储列表消失
			if rerr := destroyResidueCheck(ctx, t, cfg.Storage.Thin, vmid, volids); rerr != nil {
				if msg := rerr.Error(); strings.HasPrefix(msg, "residue:") {
					rep.Residues[runID] = append(rep.Residues[runID], strings.TrimPrefix(msg, "residue:"))
					continue
				}
				return rep, fmt.Errorf("reconcile: %w", rerr)
			}
			// destroyed 不是终态：已写过（崩溃窗）就不重复写，但必须补 lost 收口，
			// 否则该 run 每轮都会被重新判成待收敛。
			if rs.Status != "destroyed" {
				if err := appendEvent(ledger.TypeDestroyed, map[string]any{"vmid": vmid}); err != nil {
					return rep, err
				}
			}
			if err := appendEvent(ledger.TypeLost, map[string]any{"vmid": vmid, "by": "reconcile"}); err != nil {
				return rep, err
			}
			rep.Freed = append(rep.Freed, runID)
			continue
		}

		if err := appendEvent(ledger.TypeLost, map[string]any{"vmid": vmid}); err != nil {
			return rep, err
		}
		rep.Lost = append(rep.Lost, runID)
	}

	// 终态 run 的剩余销毁：reap 可以把 destroy_issued 归属到已终态的 run，若在 destroy 落地后、
	// 写 destroyed 之前崩溃，该 vmid 会永远占着分配且 thin 残留再没人核（主循环跳过终态 run）。
	// VM 确认不在场时补核残留：无残留则补写 destroyed 释放 vmid；有残留/未证实则报告并保留分配。
	for runID, rs := range view.Runs {
		if !rs.Terminal {
			continue
		}
		vmid := vmidOf(view, runID)
		if vmid == 0 {
			continue
		}
		volids, upid, _, issued := destroyIssued(rs)
		if !issued {
			continue
		}
		if _, alive := live[vmid]; alive {
			continue // VM 还在：终态 run 的销毁交给 reap/人工，不在这里动手
		}
		settled, err := taskSettled(ctx, t, cfg.Node, upid)
		if err != nil {
			return rep, err
		}
		if !settled {
			rep.WaitingForTask = append(rep.WaitingForTask, runID)
			continue
		}
		if rerr := destroyResidueCheck(ctx, t, cfg.Storage.Thin, vmid, volids); rerr != nil {
			if msg := rerr.Error(); strings.HasPrefix(msg, "residue:") {
				rep.Residues[runID] = append(rep.Residues[runID], strings.TrimPrefix(msg, "residue:"))
				continue
			}
			return rep, fmt.Errorf("reconcile: %w", rerr)
		}
		if err := writeJournal(l, j, runID, ledger.TypeDestroyed, map[string]any{"vmid": vmid}); err != nil {
			return rep, err
		}
		rep.Freed = append(rep.Freed, runID)
	}
	return rep, nil
}
