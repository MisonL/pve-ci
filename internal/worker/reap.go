// Reap 是宿主侧兜底回收：只动 900–999 且标记 HMAC 有效、绑定本 vmid 的 VM。
package worker

import (
	"context"
	"errors"
	"time"

	"github.com/MisonL/pve-ci/internal/pipeline"
	"github.com/MisonL/pve-ci/internal/pvetransport"
	"github.com/MisonL/pve-ci/internal/store"
	"github.com/MisonL/pve-ci/internal/verdict"
)

type Action struct {
	VMID   int
	RunID  string
	Kind   string
	Reason string
	// Err 非空表示执行失败（保留分配、未写 destroyed），由调用方展示。
	Err string
}

// orphanReapGrace：DB 里找不到 run 行的 VM 至少存活这么久才允许回收（标记时间起算）。
const orphanReapGrace = 15 * time.Minute

// Reap 列出可回收的 VM；dryRun 只判定不执行（零 PVE 写）。
// 三期证据：HMAC 有效 → 标记绑定本 vmid → 重读 config 复核（执行前）。
func (w *Worker) Reap(ctx context.Context, dryRun bool) ([]Action, error) {
	w.opMu.Lock()
	defer w.opMu.Unlock()
	rows, err := w.d.Transport.QmList(ctx)
	if err != nil {
		return nil, err
	}
	return w.reapListed(ctx, dryRun, rows)
}

// reapListed 用调用方已经取到的 VM 列表回收，避免同一轮重复列 VM。
func (w *Worker) reapListed(ctx context.Context, dryRun bool, rows []pvetransport.VMRow) ([]Action, error) {
	var acts []Action
	for _, vm := range rows {
		if vm.VMID < 900 || vm.VMID > 999 {
			continue // 模板 899 与日常 VM 永不触碰
		}
		cfg, cerr := w.d.Transport.QmConfig(ctx, vm.VMID)
		if cerr != nil {
			continue
		}
		kind, id, ok := pipeline.VerifyMarker(w.d.Key, descOf(cfg), vm.VMID)
		if !ok || kind != "run" {
			continue // 标记缺失/伪造/挪号：只记警告，不动
		}
		run, rerr := w.d.Store.GetRun(ctx, id)
		if rerr != nil && !errors.Is(rerr, store.ErrNotFound) {
			continue
		}
		if rerr == nil && run.State != "done" && run.State != "unreachable" {
			continue // 活跃 run 的 VM 留给 Reconcile/RunOnce；unreachable 是崩溃遗留，由本路径收敛
		}
		if rerr == nil {
			if until, keep := retainedUntil(run.VerdictJSON); keep && until.After(w.d.Now()) {
				continue // 保留现场：保留期内绝不回收
			}
		}
		reason := "terminal-run"
		if errors.Is(rerr, store.ErrNotFound) {
			// 孤儿 run（DB 无记录）：标记必须超过保护窗口才回收。
			// 状态库恢复/回滚期间 DB 可能缺行，立即销毁会误删仍在使用的 VM（spec §15.3）。
			ts, tok := pipeline.MarkerTime(descOf(cfg))
			if !tok || w.d.Now().Sub(ts) < orphanReapGrace {
				continue
			}
			reason = "orphan-run"
		} else if run.State == "unreachable" {
			reason = "unreachable-run"
		}
		// vmid 仍被分配表分给别的 run（或 run 行丢失但分配还在）：DB 回滚/分叉期间
		// 标记可能来自旧副本，绝不销毁；读分配失败同样保守跳过。
		alloc, aerr := w.d.Store.AllocationOf(ctx, w.cfg.Cluster, vm.VMID)
		if aerr != nil && !errors.Is(aerr, store.ErrNotFound) {
			acts = append(acts, Action{VMID: vm.VMID, RunID: id, Kind: "skip",
				Reason: "allocation-read-error", Err: aerr.Error()})
			continue
		}
		if aerr == nil && (alloc.RunID != id || errors.Is(rerr, store.ErrNotFound)) {
			acts = append(acts, Action{VMID: vm.VMID, RunID: id, Kind: "skip",
				Reason: "allocation-held-by:" + alloc.RunID})
			continue
		}
		acts = append(acts, Action{VMID: vm.VMID, RunID: id, Kind: "destroy", Reason: reason})
	}
	if dryRun || len(acts) == 0 {
		return acts, nil
	}
	for i := range acts {
		a := &acts[i]
		if a.Kind != "destroy" {
			continue // skip（分配冲突/读失败等）：只报告不执行
		}
		// 执行前复核：config 仍带同一有效标记，才允许销毁。
		cfg, cerr := w.d.Transport.QmConfig(ctx, a.VMID)
		if cerr != nil {
			a.Err = "pre-destroy config check: " + cerr.Error()
			w.reapFailed(ctx, a, a.Err)
			continue
		}
		if kind, id, ok := pipeline.VerifyMarker(w.d.Key, descOf(cfg), a.VMID); !ok || kind != "run" || id != a.RunID {
			a.Err = "marker changed before destroy"
			w.reapFailed(ctx, a, a.Err)
			continue
		}
		// 读取冲突/分配归属在 pre-destroy 复核（TOCTOU）：run 必须仍是终态/unreachable，
		// 读 run 失败（非 not-found）不算孤儿；vmid 不得分配给别的 run。
		run, rerr := w.d.Store.GetRun(ctx, a.RunID)
		if rerr != nil && !errors.Is(rerr, store.ErrNotFound) {
			a.Err = "run read: " + rerr.Error()
			w.reapFailed(ctx, a, a.Err)
			continue
		}
		if rerr == nil && run.State != "done" && run.State != "unreachable" {
			a.Err = "run no longer terminal: " + run.State
			w.reapFailed(ctx, a, a.Err)
			continue
		}
		orphan := errors.Is(rerr, store.ErrNotFound)
		alloc, aerr := w.d.Store.AllocationOf(ctx, w.cfg.Cluster, a.VMID)
		if aerr != nil && !errors.Is(aerr, store.ErrNotFound) {
			a.Err = "allocation check: " + aerr.Error()
			w.reapFailed(ctx, a, a.Err)
			continue
		}
		if aerr == nil && (alloc.RunID != a.RunID || orphan) {
			if orphan {
				a.Err = "orphan run row missing but vmid allocation still exists: " + alloc.RunID
			} else {
				a.Err = "vmid allocated to another run: " + alloc.RunID
			}
			w.reapFailed(ctx, a, a.Err)
			continue
		}
		volids := pipeline.VolidsFromConfig(cfg)
		// intent 先落证据（带卷清单）：写不下去就不销毁。孤儿 run 没有事件流，记审计。
		if rerr == nil {
			if _, err := w.d.Store.AppendEvent(ctx, store.Event{RunID: a.RunID, Epoch: run.Epoch, Type: "destroy_issued",
				Data: mustJSON(map[string]any{"vmid": a.VMID, "volids": volids, "by": "reap"})}); err != nil {
				a.Err = "destroy_issued event: " + err.Error()
				w.reapFailed(ctx, a, a.Err)
				continue
			}
		} else {
			// 孤儿没有事件流：写前审计失败 = 没有持久 intent，不得动远端。
			if aerr := w.d.Store.AppendAudit(ctx, "system", "reap_destroy_issued", a.RunID, "ok",
				map[string]any{"vmid": a.VMID, "reason": a.Reason}); aerr != nil {
				a.Err = "reap_destroy_issued audit: " + aerr.Error()
				w.reapFailed(ctx, a, a.Err)
				continue
			}
		}
		if _, serr := w.d.Transport.QmStop(ctx, a.VMID); serr != nil {
			// 已停机时 stop 也会报错；销毁尝试继续，由 destroy 结果定论。
			_ = serr
		}
		if _, derr := w.d.Transport.QmDestroy(ctx, pvetransport.QmDestroyParams{VMID: a.VMID}); derr != nil {
			a.Err = "destroy: " + derr.Error()
			w.reapFailed(ctx, a, a.Err)
			continue
		}
		if perr := w.destroyProof(ctx, a.VMID, volids); perr != nil {
			a.Err = perr.Error()
			w.reapFailed(ctx, a, a.Err)
			continue // 销毁未证实，保留分配
		}
		if rerr == nil {
			// destroyed 是终态唯一的销毁证明：写失败不得吞（保持分配与非终态，等下一轮收敛）。
			if _, derr := w.d.Store.AppendEvent(ctx, store.Event{RunID: a.RunID, Epoch: run.Epoch, Type: "destroyed",
				Data: mustJSON(map[string]any{"vmid": a.VMID, "by": "reap"})}); derr != nil {
				a.Err = "destroyed event: " + derr.Error()
				w.reapFailed(ctx, a, a.Err)
				continue
			}
			if run.State == "unreachable" {
				// 崩溃遗留在 unreachable 的 run：VM 已销毁，补 aborted 终态并同步 followers。
				// 回收路径同样要删 ISO（teardown 第二段）；失败不推翻已证实的销毁。
				isoOK, isoErr := w.deleteRunISO(ctx, a.RunID, run.Epoch)
				if isoErr != nil {
					_, _ = w.d.Store.AppendEvent(ctx, store.Event{RunID: a.RunID, Epoch: run.Epoch,
						Type: "iso_delete_failed", Data: mustJSON(map[string]any{"error": isoErr.Error()})})
				}
				cu := verdict.Cleanup{Destroyed: true, ISODeleted: isoOK}
				raw := lostVerdict(verdict.FCAborted, "lost: adopted teardown (reap)", cu)
				if verr := w.d.Store.SetVerdict(ctx, a.RunID, raw); verr != nil {
					// verdict 没落盘就转 done = 终态无判定且再无人收敛：保留 unreachable 与分配，
					// 下一轮 reconcile 会以"VM 已不在场"路径重试收尾。
					a.Err = "verdict write: " + verr.Error()
					_, _ = w.d.Store.AppendEvent(ctx, store.Event{RunID: a.RunID, Epoch: run.Epoch,
						Type: "verdict_write_failed", Data: mustJSON(map[string]any{"error": verr.Error()})})
					continue
				}
				if _, terr := w.d.Store.TransitionRun(ctx, a.RunID, "unreachable", "done", run.Epoch); terr == nil {
					w.copyToFollowers(ctx, a.RunID, raw)
				}
			}
		}
		_ = w.d.Store.ReleaseVMID(ctx, w.cfg.Cluster, a.VMID, a.RunID)
	}
	return acts, nil
}

// reapFailed 把回收失败留在证据里：有 run 行写事件，孤儿写审计。
func (w *Worker) reapFailed(ctx context.Context, a *Action, msg string) {
	if run, err := w.d.Store.GetRun(ctx, a.RunID); err == nil {
		_, _ = w.d.Store.AppendEvent(ctx, store.Event{RunID: a.RunID, Epoch: run.Epoch, Type: "destroy_failed",
			Data: mustJSON(map[string]any{"vmid": a.VMID, "by": "reap", "error": msg})})
		return
	}
	_ = w.d.Store.AppendAudit(ctx, "system", "reap_destroy_failed", a.RunID, "failed",
		map[string]any{"vmid": a.VMID, "error": msg})
}
