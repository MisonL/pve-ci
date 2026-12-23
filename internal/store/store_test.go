package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/testutil"
)

const runA = "20261216T010203-demo-abcd"
const runB = "20261216T010203-demo-efgh"

func openTempAt(t *testing.T, now time.Time) *Store {
	t.Helper()
	s, err := Open(t.TempDir()+"/state.db", Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := s.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func mkRun(id string) CreateRunParams {
	return CreateRunParams{
		ID: id, Project: "demo", Actor: "a", Cluster: "c1", PreKey: "pk",
		TarSHA: testutil.Hex64("t"), ContentSHA: testutil.Hex64("c"), ConfigSHA: testutil.Hex64("g"),
		FlagsJSON: "{}", IdempotencyKey: "k-" + id, RequestHash: "rh1", Priority: 1,
	}
}

func TestCreateRunIdempotencyTTLAndVMIDReuse(t *testing.T) {
	now := time.Unix(1781000000, 0)
	s := openTempAt(t, now)
	ctx := context.Background()
	mk := func(id, rh string) CreateRunParams {
		p := mkRun(id)
		p.RequestHash = rh
		p.Deadline = now.Add(time.Hour)
		return p
	}
	r, created, err := s.CreateRun(ctx, mk(runA, "rh1"))
	if err != nil || !created {
		t.Fatalf("%v %v", created, err)
	}
	again, created2, err := s.CreateRun(ctx, mk(runA, "rh1"))
	if err != nil || created2 || again.ID != r.ID {
		t.Fatalf("replay: %v %v", created2, err)
	}
	if _, _, err := s.CreateRun(ctx, mk(runA, "rh2")); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("diff body: %v", err)
	}
	if n, err := s.PruneIdempotency(ctx, now.Add(25*time.Hour)); err != nil || n != 1 {
		t.Fatalf("prune: %d %v", n, err)
	}
	if _, created3, err := s.CreateRun(ctx, mk(runB, "rh2")); err != nil || !created3 {
		t.Fatalf("reuse: %v %v", created3, err)
	}
	v, err := s.AllocateVMID(ctx, "c1", r.ID, 900, 999)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ReleaseVMID(ctx, "c1", v, r.ID); err != nil {
		t.Fatal(err)
	}
	if v2, err := s.AllocateVMID(ctx, "c1", r.ID, 900, 999); err != nil || v2 != v {
		t.Fatalf("reuse vmid: %d %v", v2, err)
	}
}

func TestQueueFollowerAndLeaseFence(t *testing.T) {
	now := time.Unix(1781000000, 0)
	s := openTempAt(t, now)
	ctx := context.Background()
	leader, _, err := s.CreateRun(ctx, mkRun(runA))
	if err != nil {
		t.Fatal(err)
	}
	f, _, err := s.CreateRun(ctx, mkRun(runB))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AttachRun(ctx, f.ID, leader.ID); err != nil {
		t.Fatalf("attach: %v", err)
	}
	got, err := s.NextQueued(ctx, "c1", now)
	if err != nil || got.ID != leader.ID {
		t.Fatalf("leader only: %v %v", got, err)
	}
	if got, err := s.ActiveRunByKey(ctx, "demo", "pk", "{}"); err != nil || got.ID != leader.ID {
		t.Fatalf("merge target must be the leader: %v %v", got, err)
	}
	if _, err := s.TransitionRun(ctx, leader.ID, "queued", "running", leader.Epoch); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ActiveRunByKey(ctx, "demo", "pk", "{}"); err != nil || got.ID != leader.ID {
		t.Fatalf("running leader must remain the merge target: %v %v", got, err)
	}
	if _, err := s.TransitionRun(ctx, leader.ID, "running", "queued", leader.Epoch); !errors.Is(err, ErrStateConflict) {
		t.Fatalf("from-state guard: %v", err)
	}
	if _, err := s.NextQueued(ctx, "c1", now); !errors.Is(err, ErrNoSlot) {
		t.Fatalf("follower must stay queued: %v", err)
	}
	if _, err := s.ClaimLease(ctx, "worker", "c1", "inst1", time.Minute, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimLease(ctx, "worker", "c1", "inst2", time.Minute, now); !errors.Is(err, ErrLeaseBusy) {
		t.Fatalf("fence: %v", err)
	}
	l, err := s.ClaimLease(ctx, "worker", "c1", "inst2", time.Minute, now.Add(2*time.Minute))
	if err != nil || l.Epoch != 2 {
		t.Fatalf("takeover: %+v %v", l, err)
	}
	if err := s.RawExecForTest(`INSERT INTO audit_log(at,actor,action,target,result) VALUES(1,'a','x','y','ok')`); err != nil {
		t.Fatal(err)
	}
	if err := s.RawExecForTest(`UPDATE audit_log SET result='bad'`); err == nil {
		t.Fatal("audit update must abort")
	}
	if err := s.RawExecForTest(`DELETE FROM audit_log`); err == nil {
		t.Fatal("audit delete must abort")
	}
}

func TestReadOnlyDirRejectsWrites(t *testing.T) {
	dir := t.TempDir()
	ro := dir + "/ro"
	if err := os.Mkdir(ro, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0o700) })
	s, err := Open(ro+"/state.db", Options{})
	if err == nil {
		err = s.Migrate(context.Background())
	}
	if err == nil {
		_, _, err = s.CreateRun(context.Background(), mkRun(runA))
	}
	if err == nil {
		t.Fatal("read-only dir must fail")
	}
}

func TestSnapshotRefsCountsAcrossProjects(t *testing.T) {
	ctx := context.Background()
	s := openTempAt(t, time.Unix(1781000000, 0))
	tarSHA := testutil.Hex64("shared-snapshot")
	if err := s.PutSnapshot(ctx, SnapshotRow{Project: "p1", TarSHA: tarSHA, ContentSHA: "c1", Actor: "u1"}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutSnapshot(ctx, SnapshotRow{Project: "p2", TarSHA: tarSHA, ContentSHA: "c2", Actor: "u2"}); err != nil {
		t.Fatal(err)
	}
	refs, err := s.SnapshotRefs(ctx, tarSHA)
	if err != nil {
		t.Fatal(err)
	}
	if refs != 2 {
		t.Fatalf("snapshot refs = %d, want 2", refs)
	}
}

func TestConcurrentAppendEventKeepsSeqUnique(t *testing.T) {
	now := time.Unix(1781000000, 0)
	s := openTempAt(t, now)
	ctx := context.Background()
	if _, _, err := s.CreateRun(ctx, mkRun(runA)); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, err := s.AppendEvent(ctx, Event{RunID: runA, Type: "step_started", At: now}); err != nil {
				t.Errorf("append %d: %v", i, err)
			}
		}(i)
	}
	wg.Wait()
	evs, err := s.Events(ctx, runA, 0)
	if err != nil || len(evs) != 16 {
		t.Fatalf("events: %d %v", len(evs), err)
	}
	seen := map[int64]bool{}
	for _, e := range evs {
		if seen[e.Seq] {
			t.Fatalf("dup seq %d", e.Seq)
		}
		seen[e.Seq] = true
	}
}

func TestSnapshotScopeSealAttemptsAndAllocations(t *testing.T) {
	now := time.Unix(1781000000, 0)
	s := openTempAt(t, now)
	ctx := context.Background()
	run, _, err := s.CreateRun(ctx, mkRun(runA))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PutSnapshot(ctx, SnapshotRow{Project: "a", TarSHA: testutil.Hex64("t"), ContentSHA: testutil.Hex64("c"), Actor: "x", Size: 1, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetSnapshot(ctx, "b", testutil.Hex64("t")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross project snapshot: %v", err)
	}
	running, err := s.TransitionRun(ctx, run.ID, "queued", "running", run.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := s.SealRun(ctx, run.ID, running.Epoch, "pk2", "fk2", "env2", "benv2"); err != nil || !ok {
		t.Fatalf("seal: ok=%v err=%v", ok, err)
	}
	sealed, err := s.GetRun(ctx, run.ID)
	if err != nil || sealed.FullKey != "fk2" || sealed.EnvFingerprint != "env2" || sealed.BuildEnv != "benv2" {
		t.Fatalf("seal: %+v %v", sealed, err)
	}
	for want := 1; want <= 3; want++ {
		n, err := s.RecordAttempt(ctx, run.ID, "attempt", "")
		if err != nil || n != want {
			t.Fatalf("attempt %d: %v", want, err)
		}
	}
	if n, _ := s.Attempts(ctx, run.ID); n != 3 {
		t.Fatalf("attempts: %d", n)
	}
	v, err := s.AllocateVMID(ctx, "c1", run.ID, 900, 999)
	if err != nil {
		t.Fatal(err)
	}
	if a, err := s.AllocationOf(ctx, "c1", v); err != nil || a.RunID != run.ID {
		t.Fatalf("allocation: %+v %v", a, err)
	}
	if all, err := s.Allocations(ctx, "c1"); err != nil || len(all) != 1 {
		t.Fatalf("allocations: %v %v", all, err)
	}
	if _, err := s.ClaimLease(ctx, "worker", "c1", "i1", time.Minute, now); err != nil {
		t.Fatal(err)
	}
	if ls, err := s.ActiveLeases(ctx, "worker"); err != nil || len(ls) != 1 {
		t.Fatalf("leases: %v %v", ls, err)
	}
}

// migrate 幂等；schema 版本可读（备份恢复后用它做一致性判断）。
func TestMigrateIdempotentAndVersion(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "ci.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if v, err := st.SchemaVersion(ctx); err != nil || v != 0 {
		t.Fatalf("fresh version = %d, %v", v, err)
	}
	for i := 0; i < 3; i++ {
		if err := st.Migrate(ctx); err != nil {
			t.Fatalf("migrate %d: %v", i, err)
		}
	}
	if v, err := st.SchemaVersion(ctx); err != nil || v != SchemaTargetVersion {
		t.Fatalf("version = %d, %v (want %d)", v, err, SchemaTargetVersion)
	}
}

// 幂等键 TTL 24h：过期后同 key 可重用（同 body 新建 run，不同 body 不再 conflict）。
func TestIdempotencyKeyExpiresAfter24h(t *testing.T) {
	now := time.Unix(1781000000, 0)
	s, err := Open(t.TempDir()+"/state.db", Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	if _, created, err := s.CreateRun(ctx, mkRun(runA)); err != nil || !created {
		t.Fatalf("first: %v %v", created, err)
	}
	now = now.Add(25 * time.Hour)
	p := mkRun(runB)
	p.RequestHash = "rh2"
	if r2, created, err := s.CreateRun(ctx, p); err != nil || !created || r2.ID != runB {
		t.Fatalf("after TTL diff body must create new run: created=%v err=%v", created, err)
	}
	now = now.Add(25 * time.Hour)
	p3 := mkRun("20261216T010203-demo-ijkl")
	if r3, created, err := s.CreateRun(ctx, p3); err != nil || !created || r3.ID != p3.ID {
		t.Fatalf("after TTL same body must create new run: created=%v err=%v", created, err)
	}
}

// ClaimLease 后崩溃（queued 行带未过期租约）不得堵住队列：NextQueued 跳过它。
func TestNextQueuedSkipsRunWithActiveLease(t *testing.T) {
	now := time.Unix(1781000000, 0)
	s := openTempAt(t, now)
	ctx := context.Background()
	if _, _, err := s.CreateRun(ctx, mkRun(runA)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimLease(ctx, "run", runA, "inst-1", 10*time.Minute, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.NextQueued(ctx, "c1", now); !errors.Is(err, ErrNoSlot) {
		t.Fatalf("queued run with active lease must be skipped: %v", err)
	}
	if r, err := s.NextQueued(ctx, "c1", now.Add(11*time.Minute)); err != nil || r.ID != runA {
		t.Fatalf("after lease expiry: %v %v", r, err)
	}
}

// 删除项目必须在一个事务里清掉所有 project 级数据：同名重建的项目不得接管旧 run/事件/
// 配置/快照/幂等键/令牌；audit_log 是全局追加-only 审计，保留。
func TestDeleteProjectCleansProjectScopedRows(t *testing.T) {
	now := time.Unix(1781000000, 0)
	s := openTempAt(t, now)
	ctx := context.Background()
	if err := s.CreateProject(ctx, "alpha", "Alpha"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddMember(ctx, "alpha", "u1", "admin"); err != nil {
		t.Fatal(err)
	}
	p := mkRun(runA)
	p.Project = "alpha"
	r, _, err := s.CreateRun(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	// 推进到终态（DeleteProject 只拒绝非终态 run）。
	for _, st := range []string{"running", "done"} {
		cur, gerr := s.GetRun(ctx, r.ID)
		if gerr != nil {
			t.Fatal(gerr)
		}
		if _, terr := s.TransitionRun(ctx, r.ID, cur.State, st, cur.Epoch); terr != nil {
			t.Fatalf("transition %s: %v", st, terr)
		}
	}
	if _, err := s.RecordAttempt(ctx, r.ID, "ok", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendEvent(ctx, Event{RunID: r.ID, Epoch: 1, Type: "run_created", At: now, Data: []byte("{}")}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutSnapshot(ctx, SnapshotRow{Project: "alpha", TarSHA: "tar1", ContentSHA: "c1", Actor: "u1", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutCIConfig(ctx, "alpha", "cfg1", "2", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertToken(ctx, Token{ID: "tok1", ProjectID: "alpha", Subject: "u1", Role: "runner",
		SecretHash: "h1", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if _, reserved, err := s.ReserveTokenIssue(ctx, "u1", "alpha", "key1", "pending"); err != nil || !reserved {
		t.Fatalf("ReserveTokenIssue: reserved=%v err=%v", reserved, err)
	}
	if err := s.AppendAudit(ctx, "u1", "delete_project", "alpha", "ok", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteProject(ctx, "alpha"); err != nil {
		t.Fatalf("DeleteProject: %v", err)
	}
	count := func(q string, args ...any) int {
		var n int
		if err := s.db.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", q, err)
		}
		return n
	}
	checks := []struct {
		name string
		q    string
		args []any
	}{
		{"project", `SELECT COUNT(*) FROM projects WHERE id=?`, []any{"alpha"}},
		{"members", `SELECT COUNT(*) FROM project_members WHERE project_id=?`, []any{"alpha"}},
		{"tokens", `SELECT COUNT(*) FROM tokens WHERE project_id=?`, []any{"alpha"}},
		{"token_issue", `SELECT COUNT(*) FROM token_issue WHERE project_id=?`, []any{"alpha"}},
		{"configs", `SELECT COUNT(*) FROM ci_configs WHERE project=?`, []any{"alpha"}},
		{"snapshots", `SELECT COUNT(*) FROM source_snapshots WHERE project=?`, []any{"alpha"}},
		{"idempotency", `SELECT COUNT(*) FROM idempotency_key WHERE project_id=?`, []any{"alpha"}},
		{"runs", `SELECT COUNT(*) FROM runs WHERE project=?`, []any{"alpha"}},
		{"events", `SELECT COUNT(*) FROM event WHERE run_id=?`, []any{r.ID}},
		{"attempts", `SELECT COUNT(*) FROM run_attempt WHERE run_id=?`, []any{r.ID}},
	}
	for _, c := range checks {
		if n := count(c.q, c.args...); n != 0 {
			t.Errorf("%s rows left after DeleteProject: %d", c.name, n)
		}
	}
	if n := count(`SELECT COUNT(*) FROM audit_log WHERE target=?`, "alpha"); n != 1 {
		t.Errorf("audit_log must be preserved, got %d rows", n)
	}
}

// 仍有未释放 vm_allocation 的项目不得删除：删掉 run 行会让分配失联、vmid 被复用。
func TestDeleteProjectRefusedWhileVMAllocationActive(t *testing.T) {
	now := time.Unix(1781000000, 0)
	s := openTempAt(t, now)
	ctx := context.Background()
	if err := s.CreateProject(ctx, "beta", "Beta"); err != nil {
		t.Fatal(err)
	}
	p := mkRun(runB)
	p.Project = "beta"
	r, _, err := s.CreateRun(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range []string{"running", "done"} {
		cur, _ := s.GetRun(ctx, r.ID)
		if _, terr := s.TransitionRun(ctx, r.ID, cur.State, st, cur.Epoch); terr != nil {
			t.Fatal(terr)
		}
	}
	if _, err := s.AllocateVMID(ctx, "c1", r.ID, 950, 999); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteProject(ctx, "beta"); !errors.Is(err, ErrProjectHeld) {
		t.Fatalf("active allocation must block project delete, got %v", err)
	}
	if _, err := s.GetProject(ctx, "beta"); err != nil {
		t.Fatalf("project must remain after refused delete: %v", err)
	}
	if _, err := s.GetRun(ctx, r.ID); err != nil {
		t.Fatalf("run must remain after refused delete: %v", err)
	}
}

// 事件/判定/尝试/审计里的敏感文本（内网地址、token 等）必须在写入时就脱敏：
// worker/reconcile/reap 直接走 Store.AppendEvent，绕开了 journal 层的 Redact。
func TestSensitiveTextRedactedAtStoreBoundary(t *testing.T) {
	s := openTempAt(t, time.Unix(1781000000, 0))
	ctx := context.Background()
	if _, _, err := s.CreateRun(ctx, mkRun(runA)); err != nil {
		t.Fatal(err)
	}
	const host = "192.0.2.77"
	if _, err := s.AppendEvent(ctx, Event{RunID: runA, Epoch: 1, Type: "reap_error",
		Data: []byte(`{"reason":"ssh: connect to host ` + host + ` port 8164 failed"}`)}); err != nil {
		t.Fatal(err)
	}
	evs, err := s.Events(ctx, runA, 0)
	if err != nil || len(evs) != 1 {
		t.Fatalf("events=%v err=%v", evs, err)
	}
	if strings.Contains(string(evs[0].Data), host) {
		t.Fatalf("event data leaked %s: %s", host, evs[0].Data)
	}

	if err := s.SetVerdict(ctx, runA, []byte(`{"status":"failed","errorKind":"dial `+host+`:8164 refused"}`)); err != nil {
		t.Fatal(err)
	}
	run, err := s.GetRun(ctx, runA)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(run.VerdictJSON), host) {
		t.Fatalf("verdict leaked %s: %s", host, run.VerdictJSON)
	}

	if _, err := s.RecordAttempt(ctx, runA, "infra_failed", "timeout talking to "+host); err != nil {
		t.Fatal(err)
	}
	var errText string
	if err := s.db.QueryRowContext(ctx, `SELECT err_text FROM run_attempt WHERE run_id=?`, runA).Scan(&errText); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(errText, host) {
		t.Fatalf("attempt err_text leaked %s: %s", host, errText)
	}

	if err := s.AppendAudit(ctx, "actor", "reap_destroy_failed", runA, "err", map[string]any{"err": "dial " + host}); err != nil {
		t.Fatal(err)
	}
	rows, err := s.ListAudit(ctx, 10)
	if err != nil || len(rows) == 0 {
		t.Fatalf("audit rows=%v err=%v", rows, err)
	}
	if strings.Contains(rows[0].DetailJSON, host) {
		t.Fatalf("audit detail leaked %s: %s", host, rows[0].DetailJSON)
	}
}
