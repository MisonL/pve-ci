// 请求合并：同 pre_key + 同 flags 的排队 leader 才吸收 follower。
package worker

import (
	"context"
	"errors"

	"github.com/MisonL/pve-ci/internal/store"
)

// attachToLeader 若存在同键、仍在排队的 root leader，把本次 run 改挂到它名下。
func (w *Worker) attachToLeader(ctx context.Context, project, preKey, flagsJSON, runID string) (*store.Run, error) {
	leader, err := w.d.Store.ActiveRunByKey(ctx, project, preKey, flagsJSON)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return w.d.Store.GetRun(ctx, runID)
	case err != nil:
		return nil, err
	}
	if leader.ID == runID {
		return leader, nil
	}
	if aerr := w.d.Store.AttachRun(ctx, runID, leader.ID); aerr != nil {
		return w.d.Store.GetRun(ctx, runID)
	}
	return w.d.Store.GetRun(ctx, runID)
}
