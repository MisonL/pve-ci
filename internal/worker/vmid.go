// vmid 预留：worker 是唯一分配层；pipeline 只透传这里预留的号。
package worker

import (
	"context"
	"errors"

	"github.com/MisonL/pve-ci/internal/store"
)

func (w *Worker) allocVMID(ctx context.Context, runID string) (int, error) {
	if w.d.Cfg == nil {
		return 0, errors.New("worker: config unset")
	}
	return w.d.Store.AllocateVMID(ctx, w.cfg.Cluster, runID, w.d.Cfg.VMID.CIStart, w.d.Cfg.VMID.CIEnd)
}

// releaseVMID 释放预留；失败时保留分配，交给 Reconcile/Reap 收敛。
func (w *Worker) releaseVMID(ctx context.Context, runID string, vmid int) bool {
	return w.d.Store.ReleaseVMID(ctx, w.cfg.Cluster, vmid, runID) == nil
}

var _ = store.ErrNotFound
