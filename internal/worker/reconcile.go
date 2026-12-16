// Reconcile 以租约 + PVE 实况收敛崩溃现场：owner 死后接管或放弃，绝不叠 VM。
package worker

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/MisonL/pve-ci/internal/pipeline"
	"github.com/MisonL/pve-ci/internal/pvetransport"
	"github.com/MisonL/pve-ci/internal/store"
	"github.com/MisonL/pve-ci/internal/verdict"
)

type Report struct {
	Aborted    []string
	Reaped     []string
	Lost       []string
	OrphanISOs []string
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
	projects, err := w.d.Store.ListProjects(ctx)
	if err != nil {
		return rep, err
	}
	for _, proj := range projects {
		runs, rerr := w.d.Store.ListRuns(ctx, proj.ID, 500)
		if rerr != nil {
			return rep, rerr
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
				if lost {
					rep.Lost = append(rep.Lost, rid)
				} else {
					rep.Aborted = append(rep.Aborted, rid)
				}
			case "unreachable":
				// 崩溃遗留在 unreachable（adoptOrAbort/Reap 中途退出）：VM 不在场时直接收口；
				// VM 还在的交给本轮后面的 reapListed 销毁并收敛。
				if w.leaseAlive(ctx, run.ID, now) {
					continue
				}
				alloc, ok := allocOf[run.ID]
				if ok {
					if _, exists := present[alloc.VMID]; exists {
						continue
					}
				}
				raw := classVerdict(verdict.FCAborted, "lost: adopted teardown (reconcile)")
				if serr := w.d.Store.SetVerdict(ctx, run.ID, raw); serr != nil {
					return rep, serr
				}
				if _, terr := w.d.Store.TransitionRun(ctx, run.ID, "unreachable", "done", run.Epoch); terr != nil && !errors.Is(terr, store.ErrStateConflict) {
					return rep, terr
				}
				w.copyToFollowers(ctx, run.ID, raw)
				if ok {
					_ = w.d.Store.ReleaseVMID(ctx, w.cfg.Cluster, alloc.VMID, run.ID)
				}
				rep.Aborted = append(rep.Aborted, run.ID)
			}
		}
	}
	// 终态 run 的残留 VM / 分配由 Reap 收口；这里只汇总。
	acts, aerr := w.reapListed(ctx, false, vms)
	if aerr != nil {
		return rep, aerr
	}
	for _, a := range acts {
		rep.Reaped = append(rep.Reaped, a.RunID)
	}
	// 终态（或 run 行已不存在）的分配如果 VM 不在场，直接释放：
	// clone/ISO 早失败的 run 会带着 vm.vmid 但从未建出 VM，不释放就会耗尽号段。
	for _, al := range allocs {
		if _, ok := present[al.VMID]; ok {
			continue
		}
		run, rerr := w.d.Store.GetRun(ctx, al.RunID)
		if rerr != nil && !errors.Is(rerr, store.ErrNotFound) {
			continue // 读失败不下结论，等下一轮
		}
		if rerr == nil && run.State != "done" && run.State != "unreachable" {
			continue // 活跃 run 的分配留给它自己
		}
		_ = w.d.Store.ReleaseVMID(ctx, w.cfg.Cluster, al.VMID, al.RunID)
	}
	return rep, nil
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
		_, _ = w.finalizeRunning(ctx, run, classVerdict(verdict.FCAborted, "lease expired, VM absent"))
		_ = w.d.Store.ReleaseVMID(ctx, w.cfg.Cluster, alloc.VMID, run.ID)
		return run.ID, false, nil
	}
	cfg, cerr := w.d.Transport.QmConfig(ctx, alloc.VMID)
	if cerr != nil {
		return run.ID, false, cerr
	}
	kind, id, ok := pipeline.VerifyMarker(w.d.Key, descOf(cfg), alloc.VMID)
	if !ok || kind != "run" || id != run.ID {
		// 标记对不上：保留现场，等人工；不销毁别人的 VM。
		return run.ID, false, nil
	}
	// 先置 unreachable，再接管 teardown（顺序保证外部观察者看到"正在收敛"）。
	unreach, err := w.d.Store.TransitionRun(ctx, run.ID, "running", "unreachable", run.Epoch)
	if err != nil {
		return run.ID, false, err
	}
	if _, err := w.d.Store.AppendEvent(ctx, store.Event{RunID: run.ID, Epoch: unreach.Epoch,
		Type: "destroy_issued", Data: mustJSON(map[string]any{"vmid": alloc.VMID, "by": "reconcile"})}); err != nil {
		return run.ID, false, err
	}
	_ = w.stopForDestroy(ctx, alloc.VMID)
	if _, derr := w.d.Transport.QmDestroy(ctx, pvetransport.QmDestroyParams{VMID: alloc.VMID}); derr != nil {
		return run.ID, false, derr
	}
	if _, cerr := w.d.Transport.QmConfig(ctx, alloc.VMID); cerr == nil {
		return run.ID, false, errors.New("reconcile: VM still present after destroy")
	}
	_, _ = w.d.Store.AppendEvent(ctx, store.Event{RunID: run.ID, Epoch: unreach.Epoch,
		Type: "destroyed", Data: mustJSON(map[string]any{"vmid": alloc.VMID})})
	if err := w.d.Store.SetVerdict(ctx, run.ID, classVerdict(verdict.FCAborted, "lost: owner died after VM existed; adopted teardown")); err != nil {
		return run.ID, false, err
	}
	if _, err := w.d.Store.TransitionRun(ctx, run.ID, "unreachable", "done", unreach.Epoch); err != nil && !errors.Is(err, store.ErrStateConflict) {
		return run.ID, false, err
	}
	_ = w.d.Store.ReleaseVMID(ctx, w.cfg.Cluster, alloc.VMID, run.ID)
	w.copyToFollowers(ctx, run.ID, classVerdict(verdict.FCAborted, "lost: leader died during run"))
	return run.ID, true, nil
}

func (w *Worker) stopForDestroy(ctx context.Context, vmid int) error {
	if _, err := w.d.Transport.QmStatus(ctx, vmid); err == nil {
		_, _ = w.d.Transport.QmStop(ctx, vmid)
	}
	return nil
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
