package worker

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/config"
	"github.com/MisonL/pve-ci/internal/pipeline"
	"github.com/MisonL/pve-ci/internal/pvetransport"
	"github.com/MisonL/pve-ci/internal/runner"
	"github.com/MisonL/pve-ci/internal/secrets"
	"github.com/MisonL/pve-ci/internal/store"
	"github.com/MisonL/pve-ci/internal/verdict"
)

// ---------- fakes ----------

type fastTransport struct {
	*pvetransport.Fake
	vms                     []pvetransport.VMRow
	configs                 map[int]string
	destroyed               map[int]bool
	destroyCalls, stopCalls int
}

func newFastTransport() *fastTransport {
	return &fastTransport{Fake: pvetransport.NewFake(), configs: map[int]string{}, destroyed: map[int]bool{}}
}

func (f *fastTransport) QmList(context.Context) ([]pvetransport.VMRow, error) {
	return f.vms, nil
}

func (f *fastTransport) QmConfig(_ context.Context, vmid int) ([]byte, error) {
	if f.destroyed[vmid] {
		return nil, errors.New("configuration file does not exist")
	}
	d, ok := f.configs[vmid]
	if !ok {
		return nil, errors.New("no such vm")
	}
	return []byte(d), nil
}

func (f *fastTransport) QmStatus(context.Context, int) ([]byte, error) {
	return []byte("status: running\n"), nil
}

func (f *fastTransport) QmStop(context.Context, int) (pvetransport.TaskUPID, error) {
	f.stopCalls++
	return pvetransport.TaskUPID("UPID:test:qmstop"), nil
}

func (f *fastTransport) QmDestroy(_ context.Context, p pvetransport.QmDestroyParams) (pvetransport.TaskUPID, error) {
	f.destroyCalls++
	f.destroyed[p.VMID] = true
	return pvetransport.TaskUPID("UPID:test:qmdestroy"), nil
}

type fakeRunner struct {
	mu    sync.Mutex
	calls []runner.Request
	fn    func(ctx context.Context, req runner.Request) (runner.Result, error)
}

func (f *fakeRunner) Run(ctx context.Context, req runner.Request) (runner.Result, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	f.mu.Unlock()
	if f.fn != nil {
		return f.fn(ctx, req)
	}
	return runner.Result{RunID: req.RunID, Verdict: &verdict.Verdict{Status: verdict.StatusPassed},
		FullKey: "fk", EnvFingerprint: "env", BuildEnv: "go1+gitbash"}, nil
}

func (f *fakeRunner) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeRunner) lastVMID() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		return 0
	}
	return f.calls[len(f.calls)-1].VMID
}

// ---------- fixture ----------

type workerFx struct {
	t   *testing.T
	w   *Worker
	st  *store.Store
	tr  *fastTransport
	fr  *fakeRunner
	cfg *config.Config
	key *secrets.Key
	now time.Time
}

func newWorkerFx(t *testing.T) *workerFx {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "ci.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateCluster(ctx, "c1", "pve-node-1"); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateProject(ctx, "p1", "P1"); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	_ = st.PutSnapshot(ctx, store.SnapshotRow{Project: "p1", TarSHA: "tar1", ContentSHA: "content1", Actor: "u1", CreatedAt: now})
	_ = st.PutSnapshot(ctx, store.SnapshotRow{Project: "p1", TarSHA: "tar2", ContentSHA: "content2", Actor: "u1", CreatedAt: now})
	_ = st.PutCIConfig(ctx, "p1", "cfg1", "2", []byte(`{"schemaVersion":2}`))
	key, err := secrets.LoadOrCreate(filepath.Join(t.TempDir(), "hmac.key"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	cfg.VMID.Template = 899
	cfg.VMID.CIStart = 900
	cfg.VMID.CIEnd = 999
	tr := newFastTransport()
	tr.configs[899] = "name: tpl899\n"
	fr := &fakeRunner{}
	fx := &workerFx{t: t, st: st, tr: tr, fr: fr, cfg: cfg, key: key, now: now}
	fx.w = New(Deps{
		Store: st, Runner: fr, Transport: tr, Key: key, Cfg: cfg,
		Now:   func() time.Time { return fx.now },
		Sleep: func(context.Context, time.Duration) error { return nil },
	}, Config{Cluster: "c1", InstanceID: "inst-1", RunDeadline: time.Minute,
		QueueDeadline: time.Hour, StopGrace: time.Minute})
	return fx
}

func (fx *workerFx) advance(d time.Duration) { fx.now = fx.now.Add(d) }

func (fx *workerFx) submit(tarSHA, flags, key string) *store.Run {
	fx.t.Helper()
	run, _, err := fx.w.Submit(context.Background(), SubmitParams{
		Project: "p1", Actor: "u1", TarSHA: tarSHA, ConfigSHA: "cfg1",
		FlagsJSON: flags, IdempotencyKey: key, RequestHash: "rh-" + key,
	})
	if err != nil {
		fx.t.Fatalf("submit: %v", err)
	}
	return run
}

func (fx *workerFx) submitSameSource(key string) *store.Run  { return fx.submit("tar1", "{}", key) }
func (fx *workerFx) submitOtherSource(key string) *store.Run { return fx.submit("tar2", "{}", key) }
func (fx *workerFx) submitSameSourceForce(key string) *store.Run {
	return fx.submit("tar1", `{"force":true}`, key)
}

func (fx *workerFx) seedRunning(t *testing.T, id string) *store.Run {
	t.Helper()
	ctx := context.Background()
	run, _, err := fx.st.CreateRun(ctx, store.CreateRunParams{
		ID: id, Project: "p1", Actor: "u1", Cluster: "c1", PreKey: "pk",
		TarSHA: "tar1", ContentSHA: "content1", ConfigSHA: "cfg1",
		FlagsJSON: "{}", IdempotencyKey: id, RequestHash: "rh-" + id,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.st.TransitionRun(ctx, id, "queued", "running", run.Epoch); err != nil {
		t.Fatal(err)
	}
	return run
}

func classVerdictResult(class string) runner.Result {
	return runner.Result{Verdict: &verdict.Verdict{Status: verdict.StatusFailed, FailureClass: &class}}
}

// ---------- tests ----------

// vmid 预留必须在失败后释放，下一轮同号复用（不复用即叠号）。
func TestVMIDReleaseOnCloneFailure(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	fx.fr.fn = func(context.Context, runner.Request) (runner.Result, error) {
		return classVerdictResult(verdict.FCInfraFailed), nil
	}
	fx.submitSameSource("k1")
	out, err := fx.w.RunOnce(ctx)
	if err != nil || out.State != "done" || !strings.Contains(string(out.Verdict), "infra_failed") {
		t.Fatalf("%v %s", err, out.State)
	}
	v1 := fx.fr.lastVMID()
	fx.fr.fn = nil
	fx.submitSameSource("k2")
	if _, err := fx.w.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if v2 := fx.fr.lastVMID(); v2 != v1 {
		t.Fatalf("vmid: %d vs %d (allocation leaked)", v2, v1)
	}
}

// 重启后 stale owner：租约过期且无 VM → aborted，绝不重复 clone。
func TestRestartAbortsWithoutDuplicateVM(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	fx.seedRunning(t, "20261216T010101-p1-aaaa")
	if _, err := fx.st.ClaimLease(ctx, "run", "20261216T010101-p1-aaaa", "dead-instance", 0, fx.now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.w.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if fx.fr.count() != 0 {
		t.Fatalf("stale run must not execute, runner calls=%d", fx.fr.count())
	}
	run, err := fx.st.GetRun(ctx, "20261216T010101-p1-aaaa")
	if err != nil {
		t.Fatal(err)
	}
	if run.State != "done" || !strings.Contains(string(run.VerdictJSON), "aborted") {
		t.Fatalf("state=%s verdict=%s", run.State, run.VerdictJSON)
	}
}

// pre_key 由服务端算：同源同 flags 合并，别的源或 force 分开。
func TestCoalesceUsesServerComputedPreKey(t *testing.T) {
	fx := newWorkerFx(t)
	a := fx.submitSameSource("k1")
	b := fx.submitSameSource("k2")
	if b.AttachedTo != a.ID {
		t.Fatalf("attach: %q want %q", b.AttachedTo, a.ID)
	}
	c := fx.submitOtherSource("k3")
	if c.AttachedTo != "" {
		t.Fatalf("different source must split, attached to %q", c.AttachedTo)
	}
	f := fx.submitSameSourceForce("k4")
	if f.AttachedTo != "" {
		t.Fatalf("flags must split, attached to %q", f.AttachedTo)
	}
}

// 重试预算只覆盖 build_infra_failed（≤2 次重试，共 3 次尝试）。
func TestRetryBudgetOnlyForBuildInfra(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	fx.fr.fn = func(context.Context, runner.Request) (runner.Result, error) {
		return classVerdictResult(verdict.FCBuildInfraFailed), nil
	}
	run := fx.submitSameSource("k1")
	if _, err := fx.w.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	n, err := fx.st.Attempts(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("infra attempts: %d, want 3", n)
	}

	fx2 := newWorkerFx(t)
	fx2.fr.fn = func(context.Context, runner.Request) (runner.Result, error) {
		return classVerdictResult(verdict.FCBuildFailed), nil
	}
	run2 := fx2.submitSameSource("k1")
	if _, err := fx2.w.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	n2, _ := fx2.st.Attempts(ctx, run2.ID)
	if n2 != 1 {
		t.Fatalf("build_failed attempts: %d, want 1", n2)
	}
}

// 排队超时 → queue_refused，连 VM 都不碰。
func TestQueueDeadlineRefuses(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	fx.w.cfg.QueueDeadline = time.Minute
	fx.submitSameSource("k1")
	fx.advance(time.Hour)
	out, err := fx.w.RunOnce(ctx)
	if err != nil || out.State != "done" || !strings.Contains(string(out.Verdict), "queue_refused") {
		t.Fatalf("%v state=%s verdict=%s", err, out.State, out.Verdict)
	}
	if fx.fr.count() != 0 {
		t.Fatal("queue_refused must not execute")
	}
}

// Reap 只认 HMAC 有效且绑定本 vmid 的标记；dry-run 零 PVE 写。
func TestReapOnlyHmacMarked(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	fx.tr.vms = []pvetransport.VMRow{{VMID: 950, Status: "stopped"}, {VMID: 951, Status: "stopped"}}
	fx.tr.configs[950] = "description: " + pipeline.RunMarker(fx.key, "20261216T010101-p1-bbbb", 950, fx.now) + "\n"
	fx.tr.configs[951] = "description: run=r1:951:1 tok=deadbeef ts=1\n"
	acts, err := fx.w.Reap(ctx, true)
	if err != nil || len(acts) != 1 || acts[0].VMID != 950 {
		t.Fatalf("%+v %v", acts, err)
	}
	if fx.tr.destroyCalls != 0 {
		t.Fatal("dry-run must not destroy")
	}
}

// 运行前已请求取消：不占 VM，直接 cancelled 终态。
func TestCancelBeforeStart(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	run := fx.submitSameSource("k1")
	if err := fx.st.RequestCancel(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	out, err := fx.w.RunOnce(ctx)
	if err != nil || out.State != "done" || !strings.Contains(string(out.Verdict), "cancelled") {
		t.Fatalf("%v state=%s verdict=%s", err, out.State, out.Verdict)
	}
	if fx.fr.count() != 0 {
		t.Fatal("cancel before start must not run")
	}
	if allocs, _ := fx.st.Allocations(ctx, "c1"); len(allocs) != 0 {
		t.Fatalf("must not allocate vmid: %+v", allocs)
	}
}

// owner 死后 VM 仍在：先 unreachable 再接管销毁，置 done + lost。
func TestReconcileAdoptsDeadOwnerVM(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	run := fx.seedRunning(t, "20261216T010101-p1-cccc")
	vmid, err := fx.st.AllocateVMID(ctx, "c1", run.ID, 900, 999)
	if err != nil {
		t.Fatal(err)
	}
	fx.tr.vms = []pvetransport.VMRow{{VMID: vmid, Status: "running"}}
	fx.tr.configs[vmid] = "description: " + pipeline.RunMarker(fx.key, run.ID, vmid, fx.now.Add(-time.Hour)) + "\n"
	rep, err := fx.w.Reconcile(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Lost) != 1 || rep.Lost[0] != run.ID {
		t.Fatalf("report=%+v", rep)
	}
	if fx.tr.destroyCalls != 1 {
		t.Fatalf("destroy calls=%d", fx.tr.destroyCalls)
	}
	got, err := fx.st.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "done" || !strings.Contains(string(got.VerdictJSON), "lost") {
		t.Fatalf("state=%s verdict=%s", got.State, got.VerdictJSON)
	}
	if allocs, _ := fx.st.Allocations(ctx, "c1"); len(allocs) != 0 {
		t.Fatalf("allocation must be released: %+v", allocs)
	}
}

// owner 死后 VM 不存在：aborted、释放分配、不 clone。
func TestReconcileAbortsWhenVMGone(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	run := fx.seedRunning(t, "20261216T010101-p1-dddd")
	if _, err := fx.st.AllocateVMID(ctx, "c1", run.ID, 900, 999); err != nil {
		t.Fatal(err)
	}
	rep, err := fx.w.Reconcile(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Aborted) != 1 || rep.Aborted[0] != run.ID {
		t.Fatalf("report=%+v", rep)
	}
	got, _ := fx.st.GetRun(ctx, run.ID)
	if got.State != "done" || !strings.Contains(string(got.VerdictJSON), "aborted") {
		t.Fatalf("state=%s verdict=%s", got.State, got.VerdictJSON)
	}
	if allocs, _ := fx.st.Allocations(ctx, "c1"); len(allocs) != 0 {
		t.Fatalf("allocation must be released: %+v", allocs)
	}
	if fx.fr.count() != 0 {
		t.Fatal("must not clone")
	}
}

// 不同内容不合并：两个 run 各自执行一次（串行，maxParallel=1）。
func TestDifferentContentSerial(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	fx.submitSameSource("k1")
	fx.submitOtherSource("k2")
	for i := 0; i < 2; i++ {
		if _, err := fx.w.RunOnce(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if fx.fr.count() != 2 {
		t.Fatalf("runner calls=%d, want 2", fx.fr.count())
	}
	if fx.fr.calls[0].RunID == fx.fr.calls[1].RunID {
		t.Fatal("distinct runs must not reuse the leader")
	}
}

// leader 终态复制给 follower：两者 state=done、verdict 一致。
func TestLeaderVerdictCopiedToFollowers(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	a := fx.submitSameSource("k1")
	b := fx.submitSameSource("k2")
	if b.AttachedTo != a.ID {
		t.Fatalf("fixture: follower not attached")
	}
	if _, err := fx.w.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	la, _ := fx.st.GetRun(ctx, a.ID)
	fb, _ := fx.st.GetRun(ctx, b.ID)
	if la.State != "done" || fb.State != "done" {
		t.Fatalf("states leader=%s follower=%s", la.State, fb.State)
	}
	if string(fb.VerdictJSON) != string(la.VerdictJSON) {
		t.Fatalf("follower verdict %s != leader %s", fb.VerdictJSON, la.VerdictJSON)
	}
}
