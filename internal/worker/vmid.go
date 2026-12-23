// vmid 预留：worker 是唯一分配层；pipeline 只透传这里预留的号。
package worker

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/MisonL/pve-ci/internal/pvetransport"
	"github.com/MisonL/pve-ci/internal/store"
)

func (w *Worker) allocVMID(ctx context.Context, runID string) (int, error) {
	if w.d.Cfg == nil {
		return 0, errors.New("worker: config unset")
	}
	// 池里被外部 VM/残留占着的号必须跳过；读不到 PVE 现状就拒绝分配，
	// 免得每次把同一个已被占用的号发给自己（pipeline 拒用 → 释放 → 循环）。
	occ := map[int]bool{}
	if w.d.Transport != nil {
		rows, fresh := w.cachedVMList(w.d.Now())
		if !fresh {
			var err error
			rows, err = w.d.Transport.QmList(ctx)
			if err != nil {
				return 0, fmt.Errorf("alloc vmid: qm list: %w", err)
			}
		}
		for _, r := range rows {
			occ[r.VMID] = true
		}
	}
	return w.d.Store.AllocateVMIDExcluding(ctx, w.cfg.Cluster, runID, w.d.Cfg.VMID.CIStart, w.d.Cfg.VMID.CIEnd, occ)
}

// releaseVMID 释放预留；失败时保留分配，交给 Reconcile/Reap 收敛。
func (w *Worker) releaseVMID(ctx context.Context, runID string, vmid int) bool {
	return w.d.Store.ReleaseVMID(ctx, w.cfg.Cluster, vmid, runID) == nil
}

var _ = store.ErrNotFound

const vmCacheTTL = 30 * time.Second

// storeVMCache 记下本轮收敛的 VM 列表快照。
func (w *Worker) storeVMCache(at time.Time, rows []pvetransport.VMRow) {
	w.vmCacheMu.Lock()
	defer w.vmCacheMu.Unlock()
	w.vmCache = append([]pvetransport.VMRow(nil), rows...)
	w.vmCacheAt = at
}

// cachedVMList 返回仍在有效期内的 VM 列表快照；过期时调用方自行重列。
func (w *Worker) cachedVMList(now time.Time) ([]pvetransport.VMRow, bool) {
	w.vmCacheMu.Lock()
	defer w.vmCacheMu.Unlock()
	if w.vmCacheAt.IsZero() || now.Sub(w.vmCacheAt) > vmCacheTTL || now.Before(w.vmCacheAt) {
		return nil, false
	}
	return append([]pvetransport.VMRow(nil), w.vmCache...), true
}
