// 请求合并：同 pre_key + 同 flags 的排队 leader 才吸收 follower。
package worker

import (
	"context"
	"errors"

	"github.com/MisonL/pve-ci/internal/store"
)

// attachToLeader 若存在同键、仍在排队的 root leader，把本次 run 改挂到它名下。
func (w *Worker) attachToLeader(ctx context.Context, project, preKey, flagsJSON, runID string, prio int) (*store.Run, error) {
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
	// 合并挂靠后 follower 自己的 priority 不再参与选取（queuedCandidates 排除 attached_to<>''），
	// 所以要抬到 leader 上，否则 --priority 在合并路径上静默失效。
	// 只升不降，且只在 leader 还在排队时抬：running 的 leader 已经开始跑，改它的 priority
	// 既不改变任何东西，又会让 run get 显示一个对调度无效的数。这里的判断只是省掉一次
	// 无用的写；真正的原子性在 RaisePriority 的 UPDATE 条件里（快照与写之间 leader 可能已被领走）。
	if prio > leader.Priority && leader.State == "queued" {
		if rerr := w.d.Store.RaisePriority(ctx, leader.ID, prio); rerr != nil {
			// 挂靠已经成功，不能因为抬升失败把整次提交报成失败——但必须留痕：
			// 静默吞掉就等于把「优先级生效」伪造成事实。
			w.logf("raise priority for leader %s to %d failed: %v (run %s coalesced without it)",
				leader.ID, prio, rerr, runID)
		}
	}
	return w.d.Store.GetRun(ctx, runID)
}
