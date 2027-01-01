package store

import (
	"context"
	"testing"
	"time"
)

// 队列状态此前没有任何只读出口：/readyz 只有 degraded，capacity 只有 VMID 分配，
// run list 默认 50 条窗口还没有总数——「排了几条、我排第几、队首是谁」只能翻库。
// 12-26/12-27 事件里两条 queue_refused 就是这么被发现的，不是被看到的。

func seed(t *testing.T, s *Store, ctx context.Context, id, project string, prio int, createdAgo time.Duration, now time.Time) {
	t.Helper()
	p := mkRun(id)
	p.Project = project
	p.Priority = prio
	p.RequestHash = "rh-" + id
	if _, _, err := s.CreateRun(ctx, p); err != nil {
		t.Fatalf("create %s: %v", id, err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE runs SET created_at=? WHERE id=?`,
		now.Add(-createdAgo).UnixNano(), id); err != nil {
		t.Fatal(err)
	}
}

func TestQueueStatsCountsAndHead(t *testing.T) {
	now := time.Unix(1781000000, 0)
	s := openTempAt(t, now)
	ctx := context.Background()

	// 三条排队：p2 的高优先级最新一条应是队首；p1 两条按先来先服务排后。
	seed(t, s, ctx, runA, "demo", 0, 30*time.Minute, now)
	seed(t, s, ctx, runB, "demo", 0, 10*time.Minute, now)
	other := "20261216T010203-p2-abcd"
	seed(t, s, ctx, other, "p2", 9, 1*time.Minute, now)

	st, err := s.QueueStats(ctx, "c1", nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if st.Depth != 3 {
		t.Fatalf("Depth = %d, want 3", st.Depth)
	}
	if st.HeadRunID != other {
		t.Fatalf("HeadRunID = %s, want %s（eff 9 必须赢）", st.HeadRunID, other)
	}
	if st.HeadProject != "p2" {
		t.Fatalf("HeadProject = %s, want p2", st.HeadProject)
	}
	if st.HeadQueuedFor < time.Minute || st.HeadQueuedFor > 90*time.Second {
		t.Fatalf("HeadQueuedFor = %v, want ≈1m", st.HeadQueuedFor)
	}
	if st.ByProject["demo"] != 2 || st.ByProject["p2"] != 1 {
		t.Fatalf("ByProject = %v, want demo:2 p2:1", st.ByProject)
	}
}

// 限定项目时不得把别人的 run 算进深度或队首——capacity 对所有项目角色可见，
// 非组织管理员只能看到自己可读的项目（spec §12.1 跨项目默认不可见）。
func TestQueueStatsRestrictedToProjects(t *testing.T) {
	now := time.Unix(1781000000, 0)
	s := openTempAt(t, now)
	ctx := context.Background()
	seed(t, s, ctx, runA, "demo", 0, 30*time.Minute, now)
	other := "20261216T010203-p2-abcd"
	seed(t, s, ctx, other, "p2", 9, 1*time.Minute, now)

	st, err := s.QueueStats(ctx, "c1", []string{"demo"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if st.Depth != 1 || st.HeadRunID != runA || st.ByProject["p2"] != 0 {
		t.Fatalf("restricted stats = %+v, want depth 1 / head runA / no p2", st)
	}
	// 空列表 = 一个都看不到，不能退化成全量。
	empty, err := s.QueueStats(ctx, "c1", []string{}, now)
	if err != nil {
		t.Fatal(err)
	}
	if empty.Depth != 0 || empty.HeadRunID != "" {
		t.Fatalf("empty allowlist = %+v, want zero queue", empty)
	}
}

// 租约未过期的 queued run 不算在队列里——这与 NextQueued 的排除口径必须一致，
// 否则统计说「有 3 条」而调度只认 2 条。
func TestQueueStatsExcludesLeasedRuns(t *testing.T) {
	now := time.Unix(1781000000, 0)
	s := openTempAt(t, now)
	ctx := context.Background()
	seed(t, s, ctx, runA, "demo", 0, 30*time.Minute, now)
	seed(t, s, ctx, runB, "demo", 0, 10*time.Minute, now)
	if _, err := s.ClaimLease(ctx, "run", runA, "inst-1", 10*time.Minute, now); err != nil {
		t.Fatal(err)
	}
	st, err := s.QueueStats(ctx, "c1", nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if st.Depth != 1 || st.HeadRunID != runB {
		t.Fatalf("stats = %+v, want depth 1 with head runB", st)
	}
	if r, err := s.NextQueued(ctx, "c1", now); err != nil || r.ID != runB {
		t.Fatalf("sanity: NextQueued must skip the leased run and take runB: got %v err %v", r, err)
	}
}

func TestQueuePositionRanksLikeScheduler(t *testing.T) {
	now := time.Unix(1781000000, 0)
	s := openTempAt(t, now)
	ctx := context.Background()
	seed(t, s, ctx, runA, "demo", 0, 30*time.Minute, now) // eff 0，最旧
	seed(t, s, ctx, runB, "demo", 0, 10*time.Minute, now) // eff 0，较新
	other := "20261216T010203-p2-abcd"
	seed(t, s, ctx, other, "p2", 9, 1*time.Minute, now) // eff 9，队首

	for id, want := range map[string]int{other: 1, runA: 2, runB: 3} {
		pos, _, queued, err := s.QueuePosition(ctx, "c1", id, now)
		if err != nil {
			t.Fatal(err)
		}
		if !queued || pos != want {
			t.Errorf("%s: pos = %d queued = %v, want %d/true", id, pos, queued, want)
		}
	}
	// 不在队列里的 run：明确回 false，不能给个 0 让人以为「排第 0」。
	done := "20261216T010203-demo-fin"
	seed(t, s, ctx, done, "demo", 0, time.Hour, now)
	if _, err := s.db.ExecContext(ctx, `UPDATE runs SET state='done' WHERE id=?`, done); err != nil {
		t.Fatal(err)
	}
	if pos, _, queued, err := s.QueuePosition(ctx, "c1", done, now); err != nil || queued || pos != 0 {
		t.Fatalf("finished run: pos=%d queued=%v err=%v, want 0/false/nil", pos, queued, err)
	}
}

// 三视图必须给出同一个队首（本提交的主题就是「别两个读法各自演化」）。
// 用封顶打平的组合来钉：prio 10 的新 run 与 prio 0 但已排 12 小时的老 run，eff 都是 10，
// 此时两边都要按「更旧的先走」选同一条。把 QueueStats 的 `>` 改成 `>=` 会让这条变红
// （评审的故障注入证实过：既有测试当时全绿，缺的就是这一条）。
func TestQueueStatsHeadMatchesNextQueued(t *testing.T) {
	now := time.Unix(1781000000, 0)
	s := openTempAt(t, now)
	ctx := context.Background()

	freshHigh := "20261216T010203-p2-abcd"
	seed(t, s, ctx, runA, "demo", 0, 12*time.Hour, now) // eff 封顶 10，更旧
	seed(t, s, ctx, freshHigh, "p2", 10, 10*time.Minute, now)

	head, err := s.NextQueued(ctx, "c1", now)
	if err != nil {
		t.Fatal(err)
	}
	st, err := s.QueueStats(ctx, "c1", nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if st.HeadRunID != head.ID {
		t.Fatalf("QueueStats head = %s but NextQueued picks %s（两个读法分叉了）", st.HeadRunID, head.ID)
	}
	if st.HeadRunID != runA {
		t.Fatalf("head = %s, want %s（打平时更旧的先走）", st.HeadRunID, runA)
	}
	pos, _, queued, err := s.QueuePosition(ctx, "c1", runA, now)
	if err != nil || !queued || pos != 1 {
		t.Fatalf("QueuePosition(runA) = %d/%v/%v, want 1/true/nil", pos, queued, err)
	}
}

// 排位与队列长度必须来自**同一次读**。分开两次查时，worker 可以在两次之间领走一条，
// 于是同一份响应里可能出现「排第 4 / 共 2 条」这种自相矛盾的数（机器评审指出）。
// 结构上的解法是 QueuePosition 一次返回排位与它所在队列的长度。
func TestQueuePositionReturnsDepthFromSameRead(t *testing.T) {
	now := time.Unix(1781000000, 0)
	s := openTempAt(t, now)
	ctx := context.Background()
	seed(t, s, ctx, runA, "demo", 0, 30*time.Minute, now)
	seed(t, s, ctx, runB, "demo", 0, 10*time.Minute, now)
	other := "20261216T010203-p2-abcd"
	seed(t, s, ctx, other, "p2", 9, 1*time.Minute, now)

	pos, depth, found, err := s.QueuePosition(ctx, "c1", runB, now)
	if err != nil {
		t.Fatal(err)
	}
	if !found || pos != 3 || depth != 3 {
		t.Fatalf("pos/depth/found = %d/%d/%v, want 3/3/true", pos, depth, found)
	}
	if pos > depth {
		t.Errorf("pos %d must never exceed depth %d", pos, depth)
	}
	// 与 QueueStats 的口径一致（两个读法不能各说一套）。
	st, err := s.QueueStats(ctx, "c1", nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if depth != st.Depth {
		t.Errorf("depth = %d, want QueueStats depth %d", depth, st.Depth)
	}
}
