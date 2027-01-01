package worker

import (
	"context"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/store"
)

// `--priority` 与请求合并（coalesce）会打架：第二条提交如果被挂靠成 follower，
// 只要它仍挂在 leader 名下就不参与选取——队首是 leader，而 leader 的优先级还是 0。
// （`queuedCandidates` 排除 `attached_to<>''`；全仓只有一处写 `attached_to`，即 `AttachRun`
//  设成根 leader，没有把它清回空串的反挂靠路径。）
// 用户以为「我把这轮抬上去了」，实际什么都没变，且没有任何提示。
// 口径：合并时把 leader 的优先级抬到两者中的较大值（只升不降）——「这个输入更急」
// 不会因为别人先提了同样的东西而失效；反过来，普通提交也不该压低已被抬起来的队首。

func (fx *workerFx) submitPrio(tarSHA, key string, prio int) (*store.Run, bool) {
	fx.t.Helper()
	run, created, err := fx.w.Submit(context.Background(), SubmitParams{
		Project: "p1", Actor: "u1", TarSHA: tarSHA, ConfigSHA: "cfg1",
		FlagsJSON: "{}", IdempotencyKey: key, RequestHash: "rh-" + key, Priority: prio,
	})
	if err != nil {
		fx.t.Fatalf("submit %s: %v", key, err)
	}
	return run, created
}

func TestCoalesceRaisesLeaderPriority(t *testing.T) {
	fx := newWorkerFx(t)
	ctx := context.Background()

	leader, created := fx.submitPrio("tar1", "k-lead", 0)
	if !created || leader.Priority != 0 {
		t.Fatalf("first submit: created=%v prio=%d, want true/0", created, leader.Priority)
	}
	follower, _ := fx.submitPrio("tar1", "k-hi", 9)
	if follower.AttachedTo != leader.ID {
		t.Fatalf("second submit must coalesce onto the leader: attachedTo=%q, want %s", follower.AttachedTo, leader.ID)
	}
	got, err := fx.st.GetRun(ctx, leader.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Priority != 9 {
		t.Fatalf("leader priority = %d, want 9（合并进来的更高优先级必须抬到队首上）", got.Priority)
	}
	// 抬完之后队首仍是这条 leader。
	head, err := fx.st.NextQueued(ctx, leader.Cluster, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if head.ID != leader.ID {
		t.Fatalf("head = %s, want leader %s", head.ID, leader.ID)
	}
}

// 只升不降：后来的普通提交不能把已抬起来的队首压回去。
func TestCoalesceNeverLowersPriority(t *testing.T) {
	fx := newWorkerFx(t)
	ctx := context.Background()
	high, _ := fx.submitPrio("tar1", "k-high", 8)
	plain, _ := fx.submitPrio("tar1", "k-plain", 0)
	// 必须确认真的发生了合并：否则这条用例在任何「不再挂靠」的回归里也会照样通过
	// （leader 没被压低只是因为压根没调 RaisePriority，而不是因为只升不降）。
	if plain.AttachedTo != high.ID {
		t.Fatalf("second submit must coalesce onto the higher-priority leader: attachedTo=%q, want %s",
			plain.AttachedTo, high.ID)
	}
	got, err := fx.st.GetRun(ctx, high.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Priority != 8 {
		t.Fatalf("priority = %d, want 8（普通提交不得压低队首）", got.Priority)
	}
}

// leader 已经在跑时不抬升：那一轮已经开始，priority 不参与选取，抬了只会让 run get
// 回显一个对调度无效的数。这条既是 Go 层判断的行为证明，也顺带证明 RaisePriority 的
// `state='queued'` 条件没把「合并进排队 leader」这条正常路径一起堵死（对照上一条用例）。
func TestCoalesceDoesNotRaiseStartedLeader(t *testing.T) {
	fx := newWorkerFx(t)
	ctx := context.Background()

	leader, _ := fx.submitPrio("tar1", "k-lead", 0)
	if _, err := fx.st.TransitionRun(ctx, leader.ID, "queued", "running", leader.Epoch); err != nil {
		t.Fatalf("start leader: %v", err)
	}
	follower, _ := fx.submitPrio("tar1", "k-hi", 9)
	if follower.AttachedTo != leader.ID {
		t.Fatalf("second submit must still coalesce onto the running leader: attachedTo=%q, want %s",
			follower.AttachedTo, leader.ID)
	}
	got, err := fx.st.GetRun(ctx, leader.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Priority != 0 {
		t.Fatalf("started leader priority = %d, want 0（该轮已开始，优先级无从生效）", got.Priority)
	}
}

func TestRaisePriorityOnlyMovesUp(t *testing.T) {
	fx := newWorkerFx(t)
	ctx := context.Background()
	r, _ := fx.submitPrio("tar1", "k-raise", 1)
	if err := fx.st.RaisePriority(ctx, r.ID, 5); err != nil {
		t.Fatal(err)
	}
	if err := fx.st.RaisePriority(ctx, r.ID, 2); err != nil {
		t.Fatal(err)
	}
	got, err := fx.st.GetRun(ctx, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Priority != 5 {
		t.Fatalf("priority = %d, want 5（只升不降）", got.Priority)
	}
	if err := fx.st.RaisePriority(ctx, "20261216T010203-p1-nope", 5); err != store.ErrNotFound {
		t.Fatalf("missing run err = %v, want ErrNotFound", err)
	}
}
