package worker

import (
	"context"
	"strings"
	"testing"
	"time"
)

// follower 拿自己提交时算的队列截止去卡自己：leader 明明在正常跑（租约还活着），
// follower 先被判 queue_refused——同一份构建在进行，follower 却报失败。
// spec §13.3：attach 的等待上限超时是「返回 leader id，agent 可自行轮询」。
func TestFollowerKeepsWaitingWhileLeaderRuns(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	leader := fx.submitSameSource("k1")
	follower := fx.submitSameSource("k2")
	if follower.AttachedTo != leader.ID {
		t.Fatalf("precondition attach: %q want %q", follower.AttachedTo, leader.ID)
	}
	if _, err := fx.st.TransitionRun(ctx, leader.ID, "queued", "running", leader.Epoch); err != nil {
		t.Fatal(err)
	}
	// leader 的租约还活着：TTL 3 小时，后面推进 2 小时也不过期。
	if _, err := fx.st.ClaimLease(ctx, "run", leader.ID, "inst-1", 3*time.Hour, fx.now); err != nil {
		t.Fatal(err)
	}
	fx.advance(2 * time.Hour) // follower 的队列截止（提交后 1 小时）已过
	if err := fx.w.settleQueuedFollowers(ctx, fx.nowTime()); err != nil {
		t.Fatal(err)
	}
	f, err := fx.st.GetRun(ctx, follower.ID)
	if err != nil {
		t.Fatal(err)
	}
	if f.State != "queued" {
		t.Fatalf("follower must keep waiting while the leader runs: state=%s verdict=%s", f.State, f.VerdictJSON)
	}
}

// leader 不再推进（租约已过期还没收敛）：attach 等待上限生效，但结论里必须带 leader id，
// agent 才能自行轮询（spec §13.3），不能只说一句 queue_refused。
func TestFollowerAttachTimeoutCarriesLeaderID(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	leader := fx.submitSameSource("k1")
	follower := fx.submitSameSource("k2")
	if follower.AttachedTo != leader.ID {
		t.Fatalf("precondition attach: %q want %q", follower.AttachedTo, leader.ID)
	}
	if _, err := fx.st.TransitionRun(ctx, leader.ID, "queued", "running", leader.Epoch); err != nil {
		t.Fatal(err)
	}
	fx.advance(2 * time.Hour) // 没有租约 → leader 不再推进；follower 的等待上限已过
	if err := fx.w.settleQueuedFollowers(ctx, fx.nowTime()); err != nil {
		t.Fatal(err)
	}
	f, err := fx.st.GetRun(ctx, follower.ID)
	if err != nil {
		t.Fatal(err)
	}
	if f.State != "done" {
		t.Fatalf("follower state=%s, want done (attach wait limit reached)", f.State)
	}
	if !strings.Contains(string(f.VerdictJSON), leader.ID) {
		t.Fatalf("verdict must carry the leader id so the agent can poll it: %s", f.VerdictJSON)
	}
}
