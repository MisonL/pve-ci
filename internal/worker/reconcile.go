// Reconcile 以租约 + PVE 实况收敛崩溃现场：owner 死后接管或放弃，绝不叠 VM。
package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/MisonL/pve-ci/internal/pipeline"
	"github.com/MisonL/pve-ci/internal/pvetransport"
	"github.com/MisonL/pve-ci/internal/schema"
	"github.com/MisonL/pve-ci/internal/store"
	"github.com/MisonL/pve-ci/internal/verdict"
)

type Report struct {
	Aborted    []string
	Reaped     []string
	Lost       []string
	OrphanISOs []string
}

// finalizeUnreachable 用 CAS 收口一条 unreachable run；只有本次调用真正完成转移
// （fin=true）才复制终态给 follower、释放分配。此前内层 CAS 结果被外层分配存在性
// 遮蔽，CAS 失败也会释放分配并把 run 记成已收口。
func (w *Worker) finalizeUnreachable(ctx context.Context, runID string, epoch int, raw []byte, hasAlloc bool, vmid int) (bool, error) {
	if _, fin, serr := w.d.Store.FinalizeRun(ctx, runID, "unreachable", epoch, raw); serr != nil {
		return false, serr
	} else if !fin {
		return false, nil
	}
	w.copyToFollowers(ctx, runID, raw)
	if hasAlloc {
		_ = w.d.Store.ReleaseVMID(ctx, w.cfg.Cluster, vmid, runID)
	}
	return true, nil
}

// Reconcile 处理四类现场：
//  1. running + 租约仍有效 → 跳过；
//  2. running + 租约过期/缺失 + VM 存在且标记有效 → 先 unreachable，再接管 teardown，置 done+lost；
//  3. running + 租约过期/缺失 + VM 不存在 → aborted（不再 clone）；
//  4. queued + 截止时间已过 → queue_refused。
func (w *Worker) Reconcile(ctx context.Context) (Report, error) {
	// 与管理员 Reap 串行：避免两边同时对同一 VM 做销毁（后到的 QmDestroy 报错会把服务带崩）。
	w.opMu.Lock()
	defer w.opMu.Unlock()
	return w.reconcile(ctx)
}

func (w *Worker) reconcile(ctx context.Context) (Report, error) {
	var rep Report
	now := w.d.Now()
	vms, err := w.d.Transport.QmList(ctx)
	if err != nil {
		return rep, err
	}
	w.storeVMCache(now, vms)
	present := map[int]pvetransport.VMRow{}
	for _, vm := range vms {
		present[vm.VMID] = vm
	}
	allocs, err := w.d.Store.Allocations(ctx, w.cfg.Cluster)
	if err != nil {
		return rep, err
	}
	allocOf := map[string]store.Allocation{}
	for _, a := range allocs {
		allocOf[a.RunID] = a
	}
	// 直接扫全部非终态 run：按项目列表 + 每项目 500 条上限会漏掉项目已删/历史很长的 run。
	runs, err := w.d.Store.NonTerminalRuns(ctx)
	if err != nil {
		return rep, err
	}
	for _, run := range runs {
		switch run.State {
		case "running":
			if w.leaseAlive(ctx, run.ID, now) {
				continue
			}
			rid, lost, aerr := w.adoptOrAbort(ctx, run, present, allocOf)
			if aerr != nil {
				return rep, aerr
			}
			if rid == "" {
				continue // 未能定论（如残留未证实）：保留非终态与分配
			}
			if lost {
				rep.Lost = append(rep.Lost, rid)
			} else {
				rep.Aborted = append(rep.Aborted, rid)
			}
		case "unreachable":
			// 崩溃遗留在 unreachable（adoptOrAbort/Reap 中途退出）：VM 不在场且证明无卷残留后才收口；
			// VM 还在的交给本轮后面的 reapListed 销毁并收敛。
			if w.leaseAlive(ctx, run.ID, now) {
				continue
			}
			alloc, ok := allocOf[run.ID]
			if ok {
				if _, exists := present[alloc.VMID]; exists {
					continue
				}
				if perr := w.absentVMProof(ctx, run.ID, alloc.VMID); perr != nil {
					w.noteUnproven(ctx, run.ID, run.Epoch, alloc.VMID, "reconcile", perr)
					continue // 残留未证实：保留非终态与分配，留给下一轮/人工
				}
			}
			// 此前写过 destroy_issued（我们确实下过销毁意图）且缺席证明已通过：
			// 补写 destroyed 事件并带 cleanup.destroyed=true。此前这条路径直接收口，
			// 终态说「没销毁」、审计里也没有销毁证明——adoptOrAbort 写 destroyed 失败后
			// 「下一轮 absent 证明通过后收口」就落在这里。
			cu := verdict.Cleanup{}
			if ok && w.destroyIntentRecorded(ctx, run.ID) {
				if _, aerr := w.d.Store.AppendEvent(ctx, store.Event{RunID: run.ID, Epoch: run.Epoch,
					Type: "destroyed", Data: mustJSON(map[string]any{"vmid": alloc.VMID, "by": "reconcile"})}); aerr != nil {
					w.noteUnproven(ctx, run.ID, run.Epoch, alloc.VMID, "reconcile", fmt.Errorf("destroyed event: %w", aerr))
					continue // 证据写不进：保留非终态与分配，下一轮再收口
				}
				cu.Destroyed = true
			} else if w.hasEvent(ctx, run.ID, "destroyed") {
				// reap 已经销毁 VM 并写下 destroyed 事件（分配也释放了）：终态必须与证据一致，
				// 不能一边有销毁证据、一边在终态里说「没销毁」。
				cu.Destroyed = true
			}
			raw := lostVerdict(verdict.FCAborted, "lost: adopted teardown (reconcile)", cu)
			fin, ferr := w.finalizeUnreachable(ctx, run.ID, run.Epoch, raw, ok, alloc.VMID)
			if ferr != nil {
				return rep, ferr
			}
			if fin {
				// CAS 失败说明另一个 owner 已经收口：不释放分配、也不把这条 run 记成本轮收口。
				rep.Aborted = append(rep.Aborted, run.ID)
			}
		}
	}
	// 挂在已终态/丢失 leader 上的 follower 每轮都收敛一次（attach 竞态与等待上限）。
	if ferr := w.settleQueuedFollowers(ctx, now); ferr != nil {
		return rep, ferr
	}
	// 终态 run 的残留 VM / 分配由 Reap 收口；这里只汇总。
	acts, aerr := w.reapListed(ctx, false, vms)
	if aerr != nil {
		return rep, aerr
	}
	for _, a := range acts {
		rep.Reaped = append(rep.Reaped, a.RunID)
	}
	// 终态（或 run 行已不存在）的分配如果 VM 不在场且无卷残留，直接释放：
	// clone/ISO 早失败的 run 会带着 vm.vmid 但从未建出 VM，不释放就会耗尽号段。
	// 残留未证实（thin 查询失败/仍有 vm-<vmid>-disk-* 卷）时保留分配——否则 vmid 复用会撞卷名。
	for _, al := range allocs {
		if _, ok := present[al.VMID]; ok {
			continue
		}
		run, rerr := w.d.Store.GetRun(ctx, al.RunID)
		if rerr != nil && !errors.Is(rerr, store.ErrNotFound) {
			continue // 读失败不下结论，等下一轮
		}
		if rerr == nil && run.State != "done" {
			// 活跃或尚未收敛的 run（unreachable）：分配留给它自己——
			// unreachable 由上面的分支收口（终态）后释放。提前释放会让下一轮
			// 失去 vmid，销毁证明（destroyed 事件）就补不上了。
			continue
		}
		if perr := w.absentVMProof(ctx, al.RunID, al.VMID); perr != nil {
			if rerr == nil {
				w.noteUnproven(ctx, al.RunID, run.Epoch, al.VMID, "reconcile", perr)
			}
			continue
		}
		_ = w.d.Store.ReleaseVMID(ctx, w.cfg.Cluster, al.VMID, al.RunID)
	}
	// 4. ISO 残留（v3 §25.6 进程内 reconcile）：终态且不在保留期的 run，其 ci-<runID>.iso 必须回收。
	//    失败不外抛：reconcile 的报错会让 worker 退出并连带关停 server，
	//    而「ISO 删不掉」是可重试的现场问题，不是让控制面下线的理由。
	swept, isoErr := w.sweepOrphanISOs(ctx, present, allocOf)
	rep.OrphanISOs = append(rep.OrphanISOs, swept...)
	if isoErr != nil {
		_ = w.d.Store.AppendAudit(ctx, "system", "reconcile_iso_sweep", w.cfg.Cluster, "failed",
			map[string]any{"error": isoErr.Error()})
	}
	// 5. 本地残留（ci-<runID>.iso、staging-<runID>-*、work/<runID>）：口径与远程 ISO 一致，
	//    只清终态且不在保留期的 run；莫名归属的文件（认不出 runID）不猜、不删。
	w.sweepLocalArtifacts(ctx)
	return rep, nil
}

// sweepLocalArtifacts 清理终态 run 留在状态目录里的 staging 产物。
// 同一 run 的本地产物没有远端那么强的一致性证明，但都是本 run 私有临时物；
// 只有「run 行终态或 unreachable + 保留期已过」才删，活动 run、保留现场、认不出归属的一律保留。
// unreachable 的 run 没有活着的执行者（租约过期才会进入该状态），本地产物同样可清：
// 等它收敛到 done 才清，会让长期收不了口的现场（VM 还在场/缺席证明失败）把状态目录越积越多。
func (w *Worker) sweepLocalArtifacts(ctx context.Context) {
	stateDir := w.d.StateDir
	if stateDir == "" {
		return
	}
	terminal := func(runID string) bool {
		run, err := w.d.Store.GetRun(ctx, runID)
		if err != nil {
			return false
		}
		if run.State != "done" && run.State != "unreachable" {
			return false
		}
		if until, keep := retainedUntil(run.VerdictJSON); keep && until.After(w.d.Now()) {
			return false
		}
		return true
	}
	entries, err := os.ReadDir(stateDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		switch {
		case strings.HasPrefix(name, "ci-") && strings.HasSuffix(name, ".iso"):
			runID := strings.TrimSuffix(strings.TrimPrefix(name, "ci-"), ".iso")
			if schema.ValidRunID(runID) && terminal(runID) {
				_ = os.Remove(filepath.Join(stateDir, name))
			}
		case strings.HasPrefix(name, "staging-"):
			// 新格式带 runID（staging-<runID>-<rand>）；老格式无从归属，保留。
			runID := strings.TrimPrefix(name, "staging-")
			if idx := strings.LastIndex(runID, "-"); idx > 0 {
				runID = runID[:idx]
			}
			if schema.ValidRunID(runID) && terminal(runID) {
				_ = os.RemoveAll(filepath.Join(stateDir, name))
			}
		}
	}
	if workEntries, werr := os.ReadDir(filepath.Join(stateDir, "work")); werr == nil {
		for _, e := range workEntries {
			if schema.ValidRunID(e.Name()) && terminal(e.Name()) {
				_ = os.RemoveAll(filepath.Join(stateDir, "work", e.Name()))
			}
		}
	}
}

// sweepOrphanISOs 回收「runID 对得上、且该 run 已终态又不在保留期」的 ISO。
// 三类一律不动：没有 run 行的（归属无从核对）、仍在 queued/running/unreachable 的、
// 保留期未到的。VM 还在场时也不动（unreachable 交给 adopt，ISO 仍挂在光驱上）。
func (w *Worker) sweepOrphanISOs(ctx context.Context, present map[int]pvetransport.VMRow, allocOf map[string]store.Allocation) ([]string, error) {
	if w.d.Cfg == nil || w.d.Cfg.Storage.ISO == "" {
		return nil, nil
	}
	content, err := w.d.Transport.PveshGet(ctx,
		pvetransport.PveshPath{Kind: pvetransport.PStorageContent, Storage: w.d.Cfg.Storage.ISO})
	if err != nil {
		return nil, fmt.Errorf("iso storage content: %w", err)
	}
	vols, err := pipeline.ISOVols(content)
	if err != nil {
		return nil, err
	}
	var swept []string
	var errs []error
	for _, v := range vols {
		run, rerr := w.d.Store.GetRun(ctx, v.RunID)
		if errors.Is(rerr, store.ErrNotFound) {
			continue // 归属无从核对：外来 ISO 不猜、不删
		}
		if rerr != nil {
			errs = append(errs, rerr)
			continue
		}
		if run.State != "done" {
			continue // 活动现场留给 RunOnce/Reconcile
		}
		if until, keep := retainedUntil(run.VerdictJSON); keep && until.After(w.d.Now()) {
			continue // 保留期内留证
		}
		if al, ok := allocOf[run.ID]; ok {
			if _, exists := present[al.VMID]; exists {
				continue // VM 仍在场（如 marker 不符留待人工检查）：ISO 仍可能挂载，不动
			}
		}
		ok, derr := w.deleteRunISO(ctx, run.ID, run.Epoch)
		if derr != nil {
			errs = append(errs, fmt.Errorf("%s: %w", v.VolID, derr))
		}
		if ok {
			swept = append(swept, v.VolID)
		}
	}
	return swept, errors.Join(errs...)
}

// deleteRunISO：接管/巡检路径的 ISO 清理，沿用 teardown 的「意图先写 → 删除 → 证明 GONE」。
// 意图事件写不下去就不删（v3 §25.6：Journal 写入失败时不得执行破坏性操作）。
func (w *Worker) deleteRunISO(ctx context.Context, runID string, epoch int) (bool, error) {
	if w.d.Cfg == nil || w.d.Cfg.Storage.ISO == "" {
		return false, nil
	}
	volid := w.d.Cfg.Storage.ISO + ":iso/ci-" + runID + ".iso"
	resolved, err := w.d.Transport.ISOPath(ctx, volid)
	if err != nil {
		return false, err
	}
	path := strings.TrimSpace(string(resolved))
	if _, err := w.d.Store.AppendEvent(ctx, store.Event{RunID: runID, Epoch: epoch,
		Type: "iso_delete_issued", Data: mustJSON(map[string]any{"volid": volid})}); err != nil {
		return false, err
	}
	out, err := w.d.Transport.ISODelete(ctx, path)
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(string(out)) != "GONE" {
		return false, errors.New("reconcile: iso still present")
	}
	if _, aerr := w.d.Store.AppendEvent(ctx, store.Event{RunID: runID, Epoch: epoch,
		Type: "iso_deleted", Data: mustJSON(map[string]any{"volid": volid})}); aerr != nil {
		return true, fmt.Errorf("iso_deleted event: %w", aerr)
	}
	return true, nil
}

func (w *Worker) leaseAlive(ctx context.Context, runID string, now time.Time) bool {
	lease, err := w.d.Store.LeaseOf(ctx, "run", runID)
	if errors.Is(err, store.ErrNotFound) {
		return false
	}
	if err != nil {
		return true // 读失败按活着处理，保守不接管
	}
	return now.Before(lease.ExpiresAt)
}

// adoptOrAbort：返回 (runID, lost, err)。lost=true 表示 VM 存在并已接管销毁。
func (w *Worker) adoptOrAbort(ctx context.Context, run *store.Run, present map[int]pvetransport.VMRow, allocOf map[string]store.Allocation) (string, bool, error) {
	alloc, ok := allocOf[run.ID]
	if !ok {
		if _, err := w.finalizeRunning(ctx, run, classVerdict(verdict.FCAborted, "lease expired, no vmid allocation")); err != nil {
			return run.ID, false, err
		}
		return run.ID, false, nil
	}
	if _, exists := present[alloc.VMID]; !exists {
		// VM 已不在场：不能读 config，只能凭事件记录 + thin 存储实况证明无卷残留。
		// 未证实时保留非终态与分配（"" 让调用方不计入本轮结果），等下一轮/人工。
		if perr := w.absentVMProof(ctx, run.ID, alloc.VMID); perr != nil {
			w.noteUnproven(ctx, run.ID, run.Epoch, alloc.VMID, "reconcile", perr)
			return "", false, nil
		}
		if _, err := w.finalizeRunning(ctx, run, classVerdict(verdict.FCAborted, "lease expired, VM absent")); err != nil {
			return run.ID, false, err
		}
		_ = w.d.Store.ReleaseVMID(ctx, w.cfg.Cluster, alloc.VMID, run.ID)
		return run.ID, false, nil
	}
	cfg, cerr := w.d.Transport.QmConfig(ctx, alloc.VMID)
	if cerr != nil {
		// 现场读不到（SSH 抖动等）不是让控制面退出的理由：记未证实，run 留 running 下一轮重试。
		w.noteUnproven(ctx, run.ID, run.Epoch, alloc.VMID, "reconcile", fmt.Errorf("config read: %w", cerr))
		return "", false, nil
	}
	kind, id, ok := pipeline.VerifyMarker(w.d.Key, descOf(cfg), alloc.VMID)
	if !ok || kind != "run" || id != run.ID {
		// 无法证明归属：绝不改动 VM。run 记 aborted 并写事件+审计（暴露给运维）后停止每轮重试；
		// 分配保留，等人工确认 VM 归属（宁可泄漏到有人处理，也不误删别人的 VM）。
		raw := classVerdict(verdict.FCAborted, "orphaned: VM marker mismatch (kept for manual inspection)")
		done, ok, serr := w.d.Store.FinalizeRun(ctx, run.ID, "running", run.Epoch, raw)
		if serr != nil {
			return run.ID, false, serr
		}
		ep := run.Epoch
		if done != nil {
			ep = done.Epoch
		}
		_, _ = w.d.Store.AppendEvent(ctx, store.Event{RunID: run.ID, Epoch: ep, Type: "abandon",
			Data: mustJSON(map[string]any{"vmid": alloc.VMID, "reason": "marker-mismatch", "orphaned": true})})
		_ = w.d.Store.AppendAudit(ctx, "system", "orphaned_vm", run.ID, "warn",
			map[string]any{"vmid": alloc.VMID, "reason": "marker mismatch"})
		if ok {
			w.copyToFollowers(ctx, run.ID, raw)
		}
		return run.ID, false, nil
	}
	// 先置 unreachable，再接管 teardown（顺序保证外部观察者看到"正在收敛"）。
	unreach, err := w.d.Store.TransitionRun(ctx, run.ID, "running", "unreachable", run.Epoch)
	if errors.Is(err, store.ErrStateConflict) {
		// CAS 未命中＝并发收口（取消请求、别处已置终态）：良性竞态，不是收敛失败。
		// 上抛会让本轮记 reconcile_failed 并把 worker 打进降级态，还会抢在对方之后动那台 VM。
		return "", false, nil
	}
	if err != nil {
		return run.ID, false, err
	}
	volids := pipeline.VolidsFromConfig(cfg)
	// 意图先落账且带卷清单：崩溃后 VM 已消失时，下一轮只能靠这条记录复核 thin 残留。
	if _, err := w.d.Store.AppendEvent(ctx, store.Event{RunID: run.ID, Epoch: unreach.Epoch,
		Type: "destroy_issued", Data: mustJSON(map[string]any{"vmid": alloc.VMID, "volids": volids, "by": "reconcile"})}); err != nil {
		return run.ID, false, err
	}
	_ = w.stopForDestroy(ctx, alloc.VMID)
	if _, derr := w.d.Transport.QmDestroy(ctx, pvetransport.QmDestroyParams{VMID: alloc.VMID}); derr != nil {
		// 销毁失败/结果不明：run 已转 unreachable，留待 next round（unreachable 分支 / reapListed），
		// 不把一次现场问题升级成 worker 退出（否则整个 server 跟着停产）。
		w.noteUnproven(ctx, run.ID, unreach.Epoch, alloc.VMID, "reconcile", fmt.Errorf("destroy: %w", derr))
		return "", false, nil
	}
	// 销毁必须被证明（config 消失 + 卷无残留），否则保留 unreachable 与分配，留给下一轮/人工。
	if perr := w.destroyProof(ctx, alloc.VMID, volids); perr != nil {
		w.noteUnproven(ctx, run.ID, unreach.Epoch, alloc.VMID, "reconcile", perr)
		return "", false, nil
	}
	// destroyed 是终态唯一的销毁证明：写失败不吞、也不让它把控制面带下线；
	// 保留 unreachable 与分配，下一轮 absent 证明通过后收口。
	if _, derr := w.d.Store.AppendEvent(ctx, store.Event{RunID: run.ID, Epoch: unreach.Epoch,
		Type: "destroyed", Data: mustJSON(map[string]any{"vmid": alloc.VMID})}); derr != nil {
		w.noteUnproven(ctx, run.ID, unreach.Epoch, alloc.VMID, "reconcile", fmt.Errorf("destroyed event: %w", derr))
		return "", false, nil
	}
	// 接管也要走完 teardown 的第二段：ISO 删除（失败不推翻 VM 已销毁的结论，巡检会重试）。
	isoOK, isoErr := w.deleteRunISO(ctx, run.ID, unreach.Epoch)
	if isoErr != nil {
		_, _ = w.d.Store.AppendEvent(ctx, store.Event{RunID: run.ID, Epoch: unreach.Epoch,
			Type: "iso_delete_failed", Data: mustJSON(map[string]any{"error": isoErr.Error()})})
	}
	cu := verdict.Cleanup{Destroyed: true, ISODeleted: isoOK}
	lost := lostVerdict(verdict.FCAborted, "lost: owner died after VM existed; adopted teardown", cu)
	if _, _, err := w.d.Store.FinalizeRun(ctx, run.ID, "unreachable", unreach.Epoch, lost); err != nil {
		return run.ID, false, err
	}
	_ = w.d.Store.ReleaseVMID(ctx, w.cfg.Cluster, alloc.VMID, run.ID)
	w.copyToFollowers(ctx, run.ID, lostVerdict(verdict.FCAborted, "lost: leader died during run", cu))
	return run.ID, true, nil
}

// destroyIntentRecorded 报告该 run 是否有 destroy_issued 事件（我们下过销毁意图）。
// 崩溃后缺席证明通过时，用它区分「我们销毁的」（补 destroyed 证据）与「从没建出来」
// （不能声称销毁）。
func (w *Worker) destroyIntentRecorded(ctx context.Context, runID string) bool {
	return w.hasEvent(ctx, runID, "destroy_issued")
}

// hasEvent 报告该 run 的事件流里是否有指定类型的事件（读失败按没有处理：调用方都是
// 保守路径，宁可少声称一次销毁，也不凭空补证据）。
func (w *Worker) hasEvent(ctx context.Context, runID, typ string) bool {
	evs, err := w.d.Store.Events(ctx, runID, 0)
	if err != nil {
		return false
	}
	for _, e := range evs {
		if e.Type == typ {
			return true
		}
	}
	return false
}

func (w *Worker) stopForDestroy(ctx context.Context, vmid int) error {
	if _, err := w.d.Transport.QmStatus(ctx, vmid); err == nil {
		_, _ = w.d.Transport.QmStop(ctx, vmid)
	}
	return nil
}

// destroyProof 是 reap/reconcile 共用的销毁证明：config 明确消失 + 原磁盘卷在 thin 存储中无残留。
// 传输错误、VM 仍在场、卷残留、存储查询失败都按“未证实”处理，调用方必须保留分配与非终态。
func (w *Worker) destroyProof(ctx context.Context, vmid int, volids []string) error {
	if _, cerr := w.d.Transport.QmConfig(ctx, vmid); cerr == nil {
		return errors.New("VM still present after destroy")
	} else if !pipeline.ConfigGone(cerr) {
		return fmt.Errorf("destroy unverified: %w", cerr)
	}
	thin := ""
	if w.d.Cfg != nil {
		thin = w.d.Cfg.Storage.Thin
	}
	// 空卷清单也要查：按 vm-<vmid>-disk-<digits> 命名兜底，防孤儿卷随 vmid 释放被撞名；
	// 卷落在非 thin 存储时同样核到（ResidueProof 逐存储查询）。
	if rerr := pipeline.ResidueProof(ctx, w.d.Transport, thin, vmid, volids); rerr != nil {
		return fmt.Errorf("destroy unverified: %w", rerr)
	}
	return nil
}

// absentVMProof 证明「VM 已不在场」确实等于「无磁盘残留」：VM 消失后读不到 config，
// 依据 run 事件里 destroy_issued 记过的 volids，以及 thin 存储内容里的 vm-<vmid>-disk-* 命名兜底。
// thin 未配置、存储查询失败、事件读取失败、发现残留都返回错误（= 未证实）；
// 调用方必须保留分配与非终态。
func (w *Worker) absentVMProof(ctx context.Context, runID string, vmid int) error {
	var volids []string
	if runID != "" {
		evs, err := w.d.Store.Events(ctx, runID, 0)
		if err != nil {
			return fmt.Errorf("destroy unverified: events: %w", err)
		}
		for _, e := range evs {
			if e.Type != "destroy_issued" {
				continue
			}
			var d struct {
				VMID   int      `json:"vmid"`
				Volids []string `json:"volids"`
			}
			if json.Unmarshal(e.Data, &d) != nil {
				continue
			}
			if d.VMID != 0 && d.VMID != vmid {
				continue
			}
			volids = append(volids, d.Volids...)
		}
	}
	thin := ""
	if w.d.Cfg != nil {
		thin = w.d.Cfg.Storage.Thin
	}
	if rerr := pipeline.ResidueProof(ctx, w.d.Transport, thin, vmid, volids); rerr != nil {
		return fmt.Errorf("destroy unverified: %w", rerr)
	}
	return nil
}

// noteUnproven 把「销毁未证实」留在事件流里：每轮一次，便于运维看到号段为何被保留。
func (w *Worker) noteUnproven(ctx context.Context, runID string, epoch int, vmid int, by string, perr error) {
	_, _ = w.d.Store.AppendEvent(ctx, store.Event{RunID: runID, Epoch: epoch,
		Type: "destroy_unverified",
		Data: mustJSON(map[string]any{"vmid": vmid, "by": by, "error": perr.Error()})})
}

// descOf 提取 qm config 文本里的 description 行（标记所在处）。
func descOf(cfg []byte) string {
	for _, line := range strings.Split(string(cfg), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "description:") {
			return strings.TrimSpace(strings.TrimPrefix(line, "description:"))
		}
	}
	return ""
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}
