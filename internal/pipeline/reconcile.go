// Package pipeline 是 run 编排与恢复逻辑。本文件的 Reconcile 以 PVE 实况为事实源，
// 与账本双向修正：lost/adopt/abandon、销毁证明（卷清单核对）与任务收敛检查（spec §5.4）。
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

func destroyIssued(rs *ledger.RunState) (volids []string, upid string, ok bool) {
	for _, ev := range rs.Events {
		if ev.Type == ledger.TypeDestroyIssued {
			ok = true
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
	return volids, upid, ok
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

// destroyResidueCheck：销毁后核对 thin 存储里不再有该 VM 的磁盘卷。
// 卷清单为空（无盘 VM）直接通过；thin 未配置/查询失败/仍有残留都返回错误。
func destroyResidueCheck(ctx context.Context, t pvetransport.Transport, thin string, volids []string) error {
	if len(volids) == 0 {
		return nil
	}
	if thin == "" {
		return fmt.Errorf("thin storage not configured for residue check")
	}
	content, err := t.PveshGet(ctx, pvetransport.PveshPath{Kind: pvetransport.PStorageContent, Storage: thin})
	if err != nil {
		return fmt.Errorf("residue-check: %w", err)
	}
	for _, v := range volids {
		if strings.Contains(string(content), v) {
			return fmt.Errorf("residue:%s", v)
		}
	}
	return nil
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
				if _, upid, issued := destroyIssued(rs); issued {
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
						if rerr := destroyResidueCheck(ctx, t, cfg.Storage.Thin, volids); rerr == nil {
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
		volids, upid, issued := destroyIssued(rs)
		if issued {
			settled, err := taskSettled(ctx, t, cfg.Node, upid)
			if err != nil {
				return rep, err
			}
			if !settled {
				rep.WaitingForTask = append(rep.WaitingForTask, runID)
				continue
			}
			// 销毁证明：本轮卷必须从存储列表消失
			contentOut, err := t.PveshGet(ctx, pvetransport.PveshPath{Kind: pvetransport.PStorageContent, Storage: cfg.Storage.Thin})
			if err != nil {
				return rep, fmt.Errorf("reconcile: storage content: %w", err)
			}
			remaining := string(contentOut)
			var residue []string
			for _, v := range volids {
				if strings.Contains(remaining, v) {
					residue = append(residue, v)
				}
			}
			if len(residue) > 0 {
				rep.Residues[runID] = residue
				continue
			}
			if err := appendEvent(ledger.TypeDestroyed, map[string]any{"vmid": vmid}); err != nil {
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
	return rep, nil
}
