package worker

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/config"
	"github.com/MisonL/pve-ci/internal/pipeline"
	"github.com/MisonL/pve-ci/internal/pvetransport"
	"github.com/MisonL/pve-ci/internal/runner"
	"github.com/MisonL/pve-ci/internal/schema"
	"github.com/MisonL/pve-ci/internal/secrets"
	"github.com/MisonL/pve-ci/internal/source"
	"github.com/MisonL/pve-ci/internal/store"
	"github.com/MisonL/pve-ci/internal/testutil"
	"github.com/MisonL/pve-ci/internal/verdict"
)

// ---------- fakes ----------

type fastTransport struct {
	*pvetransport.Fake
	vms                     []pvetransport.VMRow
	configs                 map[int]string
	configErrs              map[int]error
	destroyed               map[int]bool
	destroyErr              error
	destroyHook             func()
	listHook                func()
	destroyCalls, stopCalls int
	listCalls               int
	configCalls             int
	configErrAfter          int
	listErr                 error  // 非 nil 时 QmList 失败（模拟宿主不可达/SSH 抖动）
	thinContent             string // PStorageContent(thin) 返回的 JSON；空 = []
}

func newFastTransport() *fastTransport {
	return &fastTransport{Fake: pvetransport.NewFake(), configs: map[int]string{}, configErrs: map[int]error{}, destroyed: map[int]bool{}}
}

func (f *fastTransport) QmList(context.Context) ([]pvetransport.VMRow, error) {
	f.listCalls++
	if f.listHook != nil {
		f.listHook()
	}
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.vms, nil
}

func (f *fastTransport) PveshGet(_ context.Context, p pvetransport.PveshPath) ([]byte, error) {
	if p.Kind == pvetransport.PStorageContent && p.Storage == "local-lvm" {
		if f.thinContent == "" {
			return []byte("[]"), nil
		}
		return []byte(f.thinContent), nil
	}
	return f.Fake.PveshGet(context.Background(), p)
}

func (f *fastTransport) QmConfig(_ context.Context, vmid int) ([]byte, error) {
	f.configCalls++
	if err, ok := f.configErrs[vmid]; ok {
		return nil, err
	}
	if f.configErrAfter > 0 && f.configCalls > f.configErrAfter {
		return nil, errors.New("config read failed")
	}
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
	if f.destroyHook != nil {
		f.destroyHook()
	}
	if f.destroyErr != nil {
		return "", f.destroyErr
	}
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

func (f *fakeRunner) last() runner.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		return runner.Request{}
	}
	return f.calls[len(f.calls)-1]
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
	// nowMu 只在测试里并发起 worker goroutine 时保护 now（Now 钩子可能在工作 goroutine 读）。
	nowMu sync.Mutex
	now   time.Time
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
	// 生产配置强制 storage.thin（config.Load 校验）；夹具同样给出，销毁证明才会真的去核卷。
	cfg.Storage.Thin = "local-lvm"
	tr := newFastTransport()
	tr.configs[899] = "name: tpl899\n"
	fr := &fakeRunner{}
	fx := &workerFx{t: t, st: st, tr: tr, fr: fr, cfg: cfg, key: key, now: now}
	fx.w = New(Deps{
		Store: st, Runner: fr, Transport: tr, Key: key, Cfg: cfg,
		Now:   fx.nowTime,
		Sleep: func(context.Context, time.Duration) error { return nil },
	}, Config{Cluster: "c1", InstanceID: "inst-1", RunDeadline: time.Minute,
		QueueDeadline: time.Hour})
	return fx
}

func (fx *workerFx) nowTime() time.Time {
	fx.nowMu.Lock()
	defer fx.nowMu.Unlock()
	return fx.now
}

func (fx *workerFx) advance(d time.Duration) {
	fx.nowMu.Lock()
	defer fx.nowMu.Unlock()
	fx.now = fx.now.Add(d)
}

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
	return runner.Result{Verdict: &verdict.Verdict{Status: verdict.StatusFailed, FailureClass: &class,
		Retryable: verdict.IsRetryableClass(class)}}
}

// ---------- tests ----------

// vmid 预留必须在失败后释放，下一轮同号复用（不复用即叠号）。
func TestVMIDReleaseOnCloneFailure(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	// 真实 pipeline 在 clone 早失败时也会带 vm.vmid 且 cleanup.destroyed=false。
	fx.fr.fn = func(_ context.Context, req runner.Request) (runner.Result, error) {
		v := classVerdictResult(verdict.FCInfraFailed).Verdict
		v.VM = verdict.VMInfo{VMID: req.VMID}
		return runner.Result{Verdict: v}, nil
	}
	fx.submitSameSource("k1")
	out, err := fx.w.RunOnce(ctx)
	if err != nil || out.State != "done" || !strings.Contains(string(out.Verdict), "infra_failed") {
		t.Fatalf("%v %s", err, out.State)
	}
	v1 := fx.fr.lastVMID()
	fx.fr.fn = nil
	fx.submitSameSource("k2")
	// 分配由下一轮 Reconcile 在确认 VM 不在场后释放（按收敛间隔节流）。
	fx.advance(2 * time.Minute)
	if _, err := fx.w.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if v2 := fx.fr.lastVMID(); v2 != v1 {
		t.Fatalf("vmid: %d vs %d (allocation leaked)", v2, v1)
	}
}

// 终态写失败（DB 抖动 / verdict_fail 故障注入）时，若 verdict 说 VM 还在
// （保留现场或 teardown 失败），vmid 预留必须留着：提前释放会让下一个 run 拿到同一个
// 号段，两边都以为独占，clone 直接撞车。此前只有 finalize 成功时才检查 vmLeftBehind，
// 失败分支早退 → defer 把 vmid 释放了。
func TestVerdictWriteFailureKeepsVMIDReserved(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	run := fx.submitSameSource("k-vmfail")
	fx.fr.fn = func(_ context.Context, req runner.Request) (runner.Result, error) {
		v := classVerdictResult(verdict.FCInfraFailed).Verdict
		v.VM = verdict.VMInfo{VMID: req.VMID}
		v.Cleanup.Destroyed = false
		return runner.Result{Verdict: v}, nil
	}
	t.Setenv("PVE_CI_FAULT_ALLOW", "1")
	t.Setenv("PVE_CI_FAULT", "verdict_fail")
	if _, err := fx.w.RunOnce(ctx); err == nil {
		t.Fatal("verdict write failure must surface as an error")
	}
	allocs, err := fx.st.Allocations(ctx, "c1")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, a := range allocs {
		if a.RunID == run.ID {
			found = true
		}
	}
	if !found {
		t.Fatalf("vmid allocation must be kept while the VM is still alive: %+v", allocs)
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

// 重试预算只覆盖 build_infra_failed 的可重试子类（≤2 次重试，共 3 次尝试，退避 30s/2m）。
func TestRetryBudgetOnlyForBuildInfra(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	var sleeps []time.Duration
	fx.w.d.Sleep = func(_ context.Context, d time.Duration) error { sleeps = append(sleeps, d); return nil }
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
	if len(sleeps) != 2 || sleeps[0] != 30*time.Second || sleeps[1] != 2*time.Minute {
		t.Fatalf("backoff = %v, want [30s 2m]", sleeps)
	}
	// build_infra_failed 但非 SSH/传输/超时子类（Retryable=false）：不重试。
	fx3 := newWorkerFx(t)
	fx3.fr.fn = func(context.Context, runner.Request) (runner.Result, error) {
		v := classVerdictResult(verdict.FCBuildInfraFailed).Verdict
		v.Retryable = false
		return runner.Result{Verdict: v}, nil
	}
	run3 := fx3.submitSameSource("k1")
	if _, err := fx3.w.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if n3, _ := fx3.st.Attempts(ctx, run3.ID); n3 != 1 {
		t.Fatalf("non-transient infra attempts: %d, want 1", n3)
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
	// 孤儿 run（DB 无记录）要过保护窗口才会进回收清单，这里用一小时前的标记。
	fx.tr.configs[950] = "description: " + pipeline.RunMarker(fx.key, "20261216T010101-p1-bbbb", 950, fx.now.Add(-time.Hour)) + "\n"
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
	vmid, err := fx.st.AllocateVMID(ctx, "c1", run.ID, 950, 999)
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
	if len(rep.Aborted) != 0 {
		t.Fatalf("adopted teardown must be reported as lost, not aborted: %+v", rep)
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
	if _, err := fx.st.AllocateVMID(ctx, "c1", run.ID, 950, 999); err != nil {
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
	// 生产 runner 会给 verdict 填 runId（pipeline/run.go）。fake 不填的话，
	// normalizeVerdictJSON「runId 为空才补」兜住了复制路径——follower 拿到的是 leader 的
	// runId 这件事就测不到。
	fx.fr.fn = func(_ context.Context, req runner.Request) (runner.Result, error) {
		return runner.Result{RunID: req.RunID,
			Verdict: &verdict.Verdict{Status: verdict.StatusPassed, RunID: req.RunID},
			FullKey: "fk", EnvFingerprint: "env", BuildEnv: "go1+gitbash"}, nil
	}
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
	// 契约字段按行落 runId；业务结论（status/failureClass/evidence）必须一致。
	var lv, fv struct {
		RunID        string `json:"runId"`
		Status       string `json:"status"`
		FailureClass string `json:"failureClass"`
		Evidence     string `json:"evidence"`
	}
	if err := json.Unmarshal(la.VerdictJSON, &lv); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(fb.VerdictJSON, &fv); err != nil {
		t.Fatal(err)
	}
	if lv.RunID != a.ID || fv.RunID != b.ID {
		t.Fatalf("runId leader=%q follower=%q", lv.RunID, fv.RunID)
	}
	if lv.Status != fv.Status || lv.FailureClass != fv.FailureClass || lv.Evidence != fv.Evidence {
		t.Fatalf("follower verdict %s != leader %s", fb.VerdictJSON, la.VerdictJSON)
	}
}

// run id 语法不接受连字符项目名（一期项目就叫 hello-win）。
func TestRunIDValidForDashedProject(t *testing.T) {
	fx := newWorkerFx(t)
	ctx := context.Background()
	if err := fx.st.CreateProject(ctx, "hello-win", "hello-win"); err != nil {
		t.Fatal(err)
	}
	_ = fx.st.PutSnapshot(ctx, store.SnapshotRow{Project: "hello-win", TarSHA: "tar9", ContentSHA: "c9", Actor: "u1", CreatedAt: fx.now})
	_ = fx.st.PutCIConfig(ctx, "hello-win", "cfg9", "2", []byte(`{"schemaVersion":2}`))
	run, _, err := fx.w.Submit(ctx, SubmitParams{
		Project: "hello-win", Actor: "u1", TarSHA: "tar9", ConfigSHA: "cfg9",
		FlagsJSON: "{}", IdempotencyKey: "k9", RequestHash: "rh-k9",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !schema.ValidRunID(run.ID) {
		t.Fatalf("run id %q must match schema.ValidRunID", run.ID)
	}
}

// keep-on-failure：保留期内的 VM 不得被 Reap 回收，vmid 预留也必须保持。
func TestRetainedRunKeepsVMAndAllocation(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	until := fx.now.Add(time.Hour)
	fx.fr.fn = func(_ context.Context, req runner.Request) (runner.Result, error) {
		fail := verdict.StatusFailed
		class := verdict.FCTestFailed
		return runner.Result{RunID: "x", Verdict: &verdict.Verdict{
			Status: fail, FailureClass: &class, VM: verdict.VMInfo{VMID: req.VMID},
			Cleanup: verdict.Cleanup{RetainUntil: &until},
		}}, nil
	}
	run := fx.submitSameSource("k1")
	if _, err := fx.w.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	allocs, err := fx.st.Allocations(ctx, "c1")
	if err != nil || len(allocs) != 1 {
		t.Fatalf("retained run must keep vmid: %+v %v", allocs, err)
	}
	vmid := allocs[0].VMID
	fx.tr.vms = []pvetransport.VMRow{{VMID: vmid, Status: "stopped"}}
	fx.tr.configs[vmid] = "description: " + pipeline.RunMarker(fx.key, run.ID, vmid, fx.now) + "\n"
	acts, err := fx.w.Reap(ctx, true)
	if err != nil || len(acts) != 0 {
		t.Fatalf("retained VM must not be reaped: %+v %v", acts, err)
	}
	fx.advance(2 * time.Hour)
	acts, err = fx.w.Reap(ctx, true)
	if err != nil || len(acts) != 1 || acts[0].VMID != vmid {
		t.Fatalf("after retain window VM must be reapable: %+v %v", acts, err)
	}
}

// 同项目其他成员上传的快照可以被当前成员使用，不必是上传者本人。
func TestSubmitAcceptsSameProjectSnapshot(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	if err := fx.st.CreateUserRow(ctx, "u2", "U2", "h", "user"); err != nil {
		t.Fatal(err)
	}
	if err := fx.st.AddMember(ctx, "p1", "u2", "runner"); err != nil {
		t.Fatal(err)
	}
	run, _, err := fx.w.Submit(ctx, SubmitParams{
		Project: "p1", Actor: "u2", TarSHA: "tar1", ConfigSHA: "cfg1",
		FlagsJSON: "{}", IdempotencyKey: "ko", RequestHash: "rh-ko",
	})
	if err != nil {
		t.Fatalf("same-project snapshot must be usable: %v", err)
	}
	if run.Actor != "u2" {
		t.Fatalf("actor = %q", run.Actor)
	}
}

// 与项目无关的人仍不能用别人的快照。
func TestSubmitRejectsForeignSnapshot(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	if err := fx.st.CreateUserRow(ctx, "u3", "U3", "h", "user"); err != nil {
		t.Fatal(err)
	}
	_, _, err := fx.w.Submit(ctx, SubmitParams{
		Project: "p1", Actor: "u3", TarSHA: "tar1", ConfigSHA: "cfg1",
		FlagsJSON: "{}", IdempotencyKey: "kf", RequestHash: "rh-kf",
	})
	if !errors.Is(err, ErrSnapshotForbidden) {
		t.Fatalf("foreign snapshot must be rejected: %v", err)
	}
}

// reap 销毁必须先写 intent 事件，再 stop/destroy，最后写 destroyed 证据。
func TestReapWritesDestroyEvidenceInOrder(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	run := fx.submitSameSource("kr")
	if _, err := fx.st.TransitionRun(ctx, run.ID, run.State, "running", run.Epoch); err != nil {
		t.Fatal(err)
	}
	cur, err := fx.st.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.st.TransitionRun(ctx, run.ID, cur.State, "done", cur.Epoch); err != nil {
		t.Fatal(err)
	}
	fx.tr.vms = []pvetransport.VMRow{{VMID: 950, Status: "stopped"}}
	fx.tr.configs[950] = "description: " + pipeline.RunMarker(fx.key, run.ID, 950, fx.now) + "\n"
	acts, err := fx.w.Reap(ctx, false)
	if err != nil || len(acts) != 1 || acts[0].Err != "" {
		t.Fatalf("acts=%+v err=%v", acts, err)
	}
	evs, err := fx.st.Events(ctx, run.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, e := range evs {
		if e.Type == "destroy_issued" || e.Type == "destroyed" {
			order = append(order, e.Type)
		}
	}
	if len(order) != 2 || order[0] != "destroy_issued" || order[1] != "destroyed" {
		t.Fatalf("destroy evidence order = %v", order)
	}
}

// 销毁失败不能吞：记入 action，且不写 destroyed、不释放分配。
func TestReapReportsDestroyFailure(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	run := fx.submitSameSource("kf")
	if _, err := fx.st.TransitionRun(ctx, run.ID, run.State, "running", run.Epoch); err != nil {
		t.Fatal(err)
	}
	cur, err := fx.st.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.st.TransitionRun(ctx, run.ID, cur.State, "done", cur.Epoch); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.st.AllocateVMID(ctx, "c1", run.ID, 950, 999); err != nil {
		t.Fatal(err)
	}
	fx.tr.vms = []pvetransport.VMRow{{VMID: 950, Status: "stopped"}}
	fx.tr.configs[950] = "description: " + pipeline.RunMarker(fx.key, run.ID, 950, fx.now) + "\n"
	fx.tr.destroyErr = errors.New("cluster unreachable")
	acts, err := fx.w.Reap(ctx, false)
	if err != nil || len(acts) != 1 {
		t.Fatalf("acts=%+v err=%v", acts, err)
	}
	if acts[0].Err == "" {
		t.Fatal("destroy failure must be reported in the action")
	}
	evs, _ := fx.st.Events(ctx, run.ID, 0)
	for _, e := range evs {
		if e.Type == "destroyed" {
			t.Fatal("must not claim destroyed after a failed destroy")
		}
	}
	allocs, _ := fx.st.Allocations(ctx, "c1")
	if len(allocs) != 1 {
		t.Fatalf("allocation must be retained: %+v", allocs)
	}
}

// worker 必须把 run 的快照内容 sha 传给 runner，identity 才与服务端 pre_key 同源。
func TestRunnerReceivesContentSHA(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	fx.submitSameSource("kc")
	if _, err := fx.w.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got := fx.fr.last().ContentSHA; got != "content1" {
		t.Fatalf("ContentSHA = %q, want content1", got)
	}
}

// run 结束后必须清掉 stateDir/work/<runID>（解包的工作区不能越积越多）。
func TestWorkDirCleanupAfterRun(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	tarPath := testutil.MkTar(t, []testutil.Entry{{Name: "a.txt", Type: tar.TypeReg}})
	blob, err := os.ReadFile(tarPath)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(blob)
	tarSHA := hex.EncodeToString(sum[:])
	srcRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(srcRoot, "sources"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcRoot, "sources", tarSHA+".tar"), blob, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := fx.st.PutSnapshot(ctx, store.SnapshotRow{Project: "p1", TarSHA: tarSHA, ContentSHA: "content-w", Actor: "u1", CreatedAt: fx.now}); err != nil {
		t.Fatal(err)
	}
	fx.w.d.Source = source.NewStore(srcRoot, fx.st)
	fx.w.d.StateDir = t.TempDir()

	run, _, err := fx.w.Submit(ctx, SubmitParams{
		Project: "p1", Actor: "u1", TarSHA: tarSHA, ConfigSHA: "cfg1",
		FlagsJSON: "{}", IdempotencyKey: "kw", RequestHash: "rh-kw",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.w.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(fx.w.d.StateDir, "work", run.ID)); !os.IsNotExist(err) {
		t.Fatalf("work dir must be removed after run: %v", err)
	}
}

// 一次收敛只列一次 VM：Reconcile 把列表传给 Reap，不重复调 QmList。
func TestReconcileListsVMsOnce(t *testing.T) {
	fx := newWorkerFx(t)
	if _, err := fx.w.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fx.tr.listCalls != 1 {
		t.Fatalf("QmList calls = %d, want 1", fx.tr.listCalls)
	}
}

// 常驻循环每个间隔内只收敛一次，不因 Run 与 RunOnce 各调一次而重复列表。
func TestTicksThrottleReconcile(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	fx.submitSameSource("kt")
	if _, err := fx.w.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.w.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if fx.tr.listCalls != 1 {
		t.Fatalf("QmList calls = %d, want 1 within one reconcile interval", fx.tr.listCalls)
	}
	fx.advance(2 * time.Minute)
	if _, err := fx.w.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if fx.tr.listCalls != 2 {
		t.Fatalf("after interval QmList calls = %d, want 2", fx.tr.listCalls)
	}
}

// teardown 失败（VM 还在，但没有 retainUntil）：vmid 预留不能释放，
// 否则下一轮会复用同一 vmid，把上一轮的 VM 当成自己的销毁。
func TestFailedTeardownKeepsAllocation(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	fx.fr.fn = func(_ context.Context, req runner.Request) (runner.Result, error) {
		v := classVerdictResult(verdict.FCInfraFailed).Verdict
		v.VM = verdict.VMInfo{VMID: req.VMID}
		v.Cleanup = verdict.Cleanup{Destroyed: false}
		return runner.Result{Verdict: v}, nil
	}
	fx.submitSameSource("k1")
	out, err := fx.w.RunOnce(ctx)
	if err != nil || out.State != "done" {
		t.Fatalf("%v %s", err, out.State)
	}
	v1 := fx.fr.lastVMID()
	allocs, err := fx.st.Allocations(ctx, "c1")
	if err != nil || len(allocs) != 1 {
		t.Fatalf("allocation must be kept while VM exists: %+v %v", allocs, err)
	}
	fx.fr.fn = nil
	fx.submitOtherSource("k2")
	if _, err := fx.w.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if v2 := fx.fr.lastVMID(); v2 == v1 {
		t.Fatalf("vmid %d reused while previous VM still exists", v1)
	}
}

// 销毁前复核失败也要留下 destroy_failed 证据，不能只设 Action.Err。
func TestReapRecordsPreDestroyFailure(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	run := fx.submitSameSource("kpre")
	if _, err := fx.st.TransitionRun(ctx, run.ID, run.State, "running", run.Epoch); err != nil {
		t.Fatal(err)
	}
	cur, err := fx.st.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.st.TransitionRun(ctx, run.ID, cur.State, "done", cur.Epoch); err != nil {
		t.Fatal(err)
	}
	fx.tr.vms = []pvetransport.VMRow{{VMID: 950, Status: "stopped"}}
	fx.tr.configs[950] = "description: " + pipeline.RunMarker(fx.key, run.ID, 950, fx.now) + "\n"
	// 列 VM 时读 config 成功，执行前复核时失败。
	fx.tr.configErrAfter = fx.tr.configCalls + 1
	acts, err := fx.w.Reap(ctx, false)
	if err != nil || len(acts) != 1 || acts[0].Err == "" {
		t.Fatalf("acts=%+v err=%v", acts, err)
	}
	evs, _ := fx.st.Events(ctx, run.ID, 0)
	found := false
	for _, e := range evs {
		if e.Type == "destroy_failed" {
			found = true
		}
	}
	if !found {
		t.Fatalf("pre-destroy failure must write destroy_failed: %+v", evs)
	}
}

// 终态 run 的 vmid 分配在 VM 实际不存在时要由 Reconcile 释放，否则早失败会耗光号段。
func TestReconcileReleasesAllocationForAbsentVM(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	run := fx.submitSameSource("ka")
	if _, err := fx.st.TransitionRun(ctx, run.ID, run.State, "running", run.Epoch); err != nil {
		t.Fatal(err)
	}
	cur, err := fx.st.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.st.TransitionRun(ctx, run.ID, cur.State, "done", cur.Epoch); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.st.AllocateVMID(ctx, "c1", run.ID, 950, 999); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.w.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	allocs, err := fx.st.Allocations(ctx, "c1")
	if err != nil || len(allocs) != 0 {
		t.Fatalf("absent terminal allocation must be released: %+v %v", allocs, err)
	}
}

// 崩溃遗留在 unreachable 的 run（adoptOrAbort 中途退出）：VM 已不在场时分配也要释放。
func TestReconcileReleasesUnreachableAllocation(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	run := fx.submitSameSource("ku")
	if _, err := fx.st.TransitionRun(ctx, run.ID, run.State, "running", run.Epoch); err != nil {
		t.Fatal(err)
	}
	cur, err := fx.st.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.st.TransitionRun(ctx, run.ID, cur.State, "unreachable", cur.Epoch); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.st.AllocateVMID(ctx, "c1", run.ID, 950, 999); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.w.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	allocs, err := fx.st.Allocations(ctx, "c1")
	if err != nil || len(allocs) != 0 {
		t.Fatalf("unreachable run's absent-VM allocation must be released: %+v %v", allocs, err)
	}
}

// 崩溃留在 unreachable 的 run：VM 还在时必须能被 Reap 收敛（销毁 + aborted 终态 + 释放分配）。
func TestReapConvergesUnreachableRun(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	run := fx.submitSameSource("kur")
	if _, err := fx.st.TransitionRun(ctx, run.ID, run.State, "running", run.Epoch); err != nil {
		t.Fatal(err)
	}
	cur, err := fx.st.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.st.TransitionRun(ctx, run.ID, cur.State, "unreachable", cur.Epoch); err != nil {
		t.Fatal(err)
	}
	vmid, err := fx.st.AllocateVMID(ctx, "c1", run.ID, 950, 999)
	if err != nil {
		t.Fatal(err)
	}
	fx.tr.vms = []pvetransport.VMRow{{VMID: vmid, Status: "stopped"}}
	fx.tr.configs[vmid] = "description: " + pipeline.RunMarker(fx.key, run.ID, vmid, fx.now) + "\n"
	acts, err := fx.w.Reap(ctx, false)
	if err != nil || len(acts) != 1 || acts[0].Err != "" {
		t.Fatalf("acts=%+v err=%v", acts, err)
	}
	got, err := fx.st.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "done" || !strings.Contains(string(got.VerdictJSON), "aborted") {
		t.Fatalf("unreachable run must converge to done+aborted: state=%s verdict=%s", got.State, got.VerdictJSON)
	}
	allocs, err := fx.st.Allocations(ctx, "c1")
	if err != nil || len(allocs) != 0 {
		t.Fatalf("allocation must be released after reap: %+v %v", allocs, err)
	}
}

// VM 已不在场的 unreachable run 也要由 Reconcile 收敛：aborted 终态 + 释放分配。
func TestReconcileFinalizesUnreachableRunWithoutVM(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	run := fx.submitSameSource("kua")
	if _, err := fx.st.TransitionRun(ctx, run.ID, run.State, "running", run.Epoch); err != nil {
		t.Fatal(err)
	}
	cur, err := fx.st.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.st.TransitionRun(ctx, run.ID, cur.State, "unreachable", cur.Epoch); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.st.AllocateVMID(ctx, "c1", run.ID, 950, 999); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.w.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := fx.st.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "done" || !strings.Contains(string(got.VerdictJSON), "aborted") {
		t.Fatalf("unreachable run without VM must converge: state=%s verdict=%s", got.State, got.VerdictJSON)
	}
	if allocs, _ := fx.st.Allocations(ctx, "c1"); len(allocs) != 0 {
		t.Fatalf("allocation must be released: %+v", allocs)
	}
}

// 管理员 Reap 与进行中的 Reconcile 必须串行：不能在 adoptOrAbort 销毁中途并发销毁同一 VM。
func TestAdminReapSerializesWithReconcile(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	run := fx.seedRunning(t, "20261216T010101-p1-eeee")
	vmid, err := fx.st.AllocateVMID(ctx, "c1", run.ID, 950, 999)
	if err != nil {
		t.Fatal(err)
	}
	fx.tr.vms = []pvetransport.VMRow{{VMID: vmid, Status: "running"}}
	fx.tr.configs[vmid] = "description: " + pipeline.RunMarker(fx.key, run.ID, vmid, fx.now.Add(-time.Hour)) + "\n"
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	var inDestroy atomic.Bool
	// Reconcile 在 destroy 里阻塞期间，Reap 不应已经开始列 VM（否则 opMu 没生效）。
	fx.tr.listHook = func() {
		if inDestroy.Load() {
			t.Error("admin Reap listed VMs while Reconcile was mid-destroy")
		}
	}
	fx.tr.destroyHook = func() {
		once.Do(func() {
			inDestroy.Store(true)
			close(entered)
			<-release
			inDestroy.Store(false)
		})
	}
	recDone := make(chan error, 1)
	go func() { _, rerr := fx.w.Reconcile(ctx); recDone <- rerr }()
	<-entered
	reapStarted := make(chan struct{})
	reapDone := make(chan struct{})
	go func() { close(reapStarted); _, _ = fx.w.Reap(ctx, false); close(reapDone) }()
	<-reapStarted
	select {
	case <-reapDone:
		t.Fatal("admin Reap must wait for the in-flight Reconcile")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if rerr := <-recDone; rerr != nil {
		t.Fatal(rerr)
	}
	<-reapDone
	if fx.tr.destroyCalls != 1 {
		t.Fatalf("destroy calls = %d, want 1", fx.tr.destroyCalls)
	}
}

// ---------- 崩溃接管的 ISO 清理 ----------

// adoptFixture：running run + 过期租约 + 带有效标记的 VM 在场 + 该 run 的 ISO 已上传。
func adoptFixture(t *testing.T, runID string) (*workerFx, int) {
	t.Helper()
	ctx := context.Background()
	fx := newWorkerFx(t)
	fx.cfg.Storage.ISO = "hdd"
	fx.seedRunning(t, runID)
	vmid, err := fx.st.AllocateVMID(ctx, "c1", runID, fx.cfg.VMID.CIStart, fx.cfg.VMID.CIEnd)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.st.ClaimLease(ctx, "run", runID, "dead-instance", 0, fx.now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	ts := fx.now.Add(-time.Minute)
	purpose := "run=" + runID + ":" + strconv.Itoa(vmid) + ":" + strconv.FormatInt(ts.Unix(), 10)
	desc := "pve-ci run=" + runID + " tok=" + fx.key.Sign(purpose) + " ts=" + strconv.FormatInt(ts.Unix(), 10)
	fx.tr.vms = []pvetransport.VMRow{{VMID: vmid}}
	fx.tr.configs[vmid] = "description: " + desc + "\n"
	return fx, vmid
}

func runEvents(t *testing.T, fx *workerFx, runID string) map[string]bool {
	t.Helper()
	evs, err := fx.st.Events(context.Background(), runID, 0)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, e := range evs {
		out[e.Type] = true
	}
	return out
}

// 接管销毁必须连带删除该 run 的 ISO（spec §1345：ISO 残留由进程内 reconcile 收敛）。
func TestReconcileAdoptDeletesRunISO(t *testing.T) {
	ctx := context.Background()
	runID := "20261216T010101-p1-aaaa"
	fx, _ := adoptFixture(t, runID)
	fx.tr.On("ISOPath", []byte("/srv/iso/ci-"+runID+".iso\n"), nil)
	fx.tr.On("ISODelete", []byte("GONE\n"), nil)
	fx.tr.On("PveshGet", []byte("[]"), nil)
	if _, err := fx.w.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if n := fx.tr.CallsOf("ISODelete"); n != 1 {
		t.Fatalf("ISODelete calls=%d, want 1", n)
	}
	evs := runEvents(t, fx, runID)
	for _, want := range []string{"destroy_issued", "destroyed", "iso_delete_issued", "iso_deleted"} {
		if !evs[want] {
			t.Fatalf("missing event %s in %v", want, evs)
		}
	}
}

// 接管后的 verdict.cleanup 必须写实（销毁与 ISO 删除已发生），不能沿用 classVerdict 的零值。
func TestReconcileAdoptRecordsCleanupEvidence(t *testing.T) {
	ctx := context.Background()
	runID := "20261216T010101-p1-aaaa"
	fx, _ := adoptFixture(t, runID)
	fx.tr.On("ISOPath", []byte("/srv/iso/ci-"+runID+".iso\n"), nil)
	fx.tr.On("ISODelete", []byte("GONE\n"), nil)
	fx.tr.On("PveshGet", []byte("[]"), nil)
	if _, err := fx.w.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	run, err := fx.st.GetRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	var v verdict.Verdict
	if err := json.Unmarshal(run.VerdictJSON, &v); err != nil {
		t.Fatal(err)
	}
	if v.FailureClass == nil || *v.FailureClass != verdict.FCAborted {
		t.Fatalf("failureClass=%v", v.FailureClass)
	}
	if !v.Cleanup.Destroyed || !v.Cleanup.ISODeleted {
		t.Fatalf("cleanup=%+v, want destroyed+isoDeleted recorded", v.Cleanup)
	}
}

// ISO 删除失败不推翻已完成的 VM 销毁结论，但 cleanup 要如实记 false。
func TestReconcileAdoptKeepsLostWhenISOPurgeFails(t *testing.T) {
	ctx := context.Background()
	runID := "20261216T010101-p1-aaaa"
	fx, _ := adoptFixture(t, runID)
	fx.tr.On("ISOPath", nil, errors.New("iso path: host down"))
	fx.tr.On("PveshGet", []byte("[]"), nil)
	if _, err := fx.w.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	run, err := fx.st.GetRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	var v verdict.Verdict
	if err := json.Unmarshal(run.VerdictJSON, &v); err != nil {
		t.Fatal(err)
	}
	if run.State != "done" || v.FailureClass == nil || *v.FailureClass != verdict.FCAborted {
		t.Fatalf("state=%s verdict=%s", run.State, run.VerdictJSON)
	}
	if !v.Cleanup.Destroyed || v.Cleanup.ISODeleted {
		t.Fatalf("cleanup=%+v, want destroyed=true isoDeleted=false", v.Cleanup)
	}
}

// 进程内 reconcile 必须回收终态 run 的残留 ISO；活动、保留、对不上 run 的 ISO 都不动。
func TestReconcileSweepsOrphanISOs(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	fx.cfg.Storage.ISO = "hdd"
	// 终态 run：a 已结束、无保留。
	fx.seedRunning(t, "20261216T010101-p1-aaaa")
	doneRun, err := fx.st.GetRun(ctx, "20261216T010101-p1-aaaa")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.st.TransitionRun(ctx, doneRun.ID, "running", "unreachable", doneRun.Epoch); err != nil {
		t.Fatal(err)
	}
	r2, err := fx.st.GetRun(ctx, doneRun.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.st.TransitionRun(ctx, r2.ID, "unreachable", "done", r2.Epoch); err != nil {
		t.Fatal(err)
	}
	// 活动 run：仍在排队（其 ISO 必须保留）。
	fx.submitSameSource("active-key")
	// 已归档但保留中的 run。
	keepID := "20261216T010101-p1-keep"
	fx.seedRunning(t, keepID)
	k, err := fx.st.GetRun(ctx, keepID)
	if err != nil {
		t.Fatal(err)
	}

	fx.st.SetVerdict(ctx, keepID, mustJSON(map[string]any{"cleanup": map[string]any{"retainUntil": fx.now.Add(time.Hour).UTC().Format(time.RFC3339)}}))
	if _, err := fx.st.TransitionRun(ctx, k.ID, "running", "unreachable", k.Epoch); err != nil {
		t.Fatal(err)
	}
	k2, _ := fx.st.GetRun(ctx, keepID)
	if _, err := fx.st.TransitionRun(ctx, k2.ID, "unreachable", "done", k2.Epoch); err != nil {
		t.Fatal(err)
	}
	content := []byte(`[
	 {"volid":"hdd:iso/ci-20261216T010101-p1-aaaa.iso"},
	 {"volid":"hdd:iso/ci-20261216T010101-p1-bbbb.iso"},
	 {"volid":"hdd:iso/ci-20261216T010101-p1-keep.iso"},
	 {"volid":"hdd:iso/debian-12.iso"}
	]`)
	fx.tr.On("PveshGet", content, nil)
	fx.tr.On("ISOPath", []byte("/srv/iso/ci-20261216T010101-p1-aaaa.iso\n"), nil)
	fx.tr.On("ISODelete", []byte("GONE\n"), nil)
	rep, err := fx.w.Reconcile(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n := fx.tr.CallsOf("ISODelete"); n != 1 {
		t.Fatalf("ISODelete calls=%d, want 1 (active/retained/unknown must survive)", n)
	}
	if len(rep.OrphanISOs) != 1 || rep.OrphanISOs[0] != "hdd:iso/ci-20261216T010101-p1-aaaa.iso" {
		t.Fatalf("orphanISOs=%v", rep.OrphanISOs)
	}
	evs := runEvents(t, fx, doneRun.ID)
	if !evs["iso_delete_issued"] || !evs["iso_deleted"] {
		t.Fatalf("sweep events=%v", evs)
	}
}

// reap 接管 unreachable 现场时同样要走 teardown 第二段：ISO 删除 + cleanup 写实。
func TestReapAdoptDeletesRunISOAndRecordsCleanup(t *testing.T) {
	ctx := context.Background()
	runID := "20261216T010101-p1-aaaa"
	fx, vmid := adoptFixture(t, runID)
	r, err := fx.st.GetRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.st.TransitionRun(ctx, r.ID, "running", "unreachable", r.Epoch); err != nil {
		t.Fatal(err)
	}
	fx.tr.On("ISOPath", []byte("/srv/iso/ci-"+runID+".iso\n"), nil)
	fx.tr.On("ISODelete", []byte("GONE\n"), nil)
	fx.tr.On("PveshGet", []byte("[]"), nil)
	if _, err := fx.w.Reap(ctx, false); err != nil {
		t.Fatal(err)
	}
	if n := fx.tr.CallsOf("ISODelete"); n != 1 {
		t.Fatalf("ISODelete calls=%d, want 1 (vmid %d destroyed)", n, vmid)
	}
	run, err := fx.st.GetRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	var v verdict.Verdict
	if err := json.Unmarshal(run.VerdictJSON, &v); err != nil {
		t.Fatal(err)
	}
	if run.State != "done" || !v.Cleanup.Destroyed || !v.Cleanup.ISODeleted {
		t.Fatalf("state=%s cleanup=%+v", run.State, v.Cleanup)
	}
}

// 崩溃接管的本地残留（ci-<runID>.iso、staging-<runID>-*、work/<runID>）同样要清：
// 远程 ISO 删了、本地 staging 不删，状态卷会一直涨。活动 run 与保留期内的不动。
func TestReconcileSweepsLocalStagingArtifacts(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	fx.cfg.Storage.ISO = "hdd"
	stateDir := t.TempDir()
	fx.w.d.StateDir = stateDir

	// 终态 run（无保留期）。
	doneID := "20261216T010101-p1-aaaa"
	fx.seedRunning(t, doneID)
	r, err := fx.st.GetRun(ctx, doneID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.st.TransitionRun(ctx, r.ID, "running", "unreachable", r.Epoch); err != nil {
		t.Fatal(err)
	}
	r2, _ := fx.st.GetRun(ctx, doneID)
	if _, err := fx.st.TransitionRun(ctx, r2.ID, "unreachable", "done", r2.Epoch); err != nil {
		t.Fatal(err)
	}
	// 活动 run（排队中）的残留必须保留。
	active := fx.submitSameSource("active")

	mk := func(p string, dir bool) {
		t.Helper()
		if dir {
			if err := os.MkdirAll(p, 0o700); err != nil {
				t.Fatal(err)
			}
			return
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	doneStaging := filepath.Join(stateDir, "staging-"+doneID+"-111")
	doneISO := filepath.Join(stateDir, "ci-"+doneID+".iso")
	doneWork := filepath.Join(stateDir, "work", doneID)
	activeStaging := filepath.Join(stateDir, "staging-"+active.ID+"-222")
	activeISO := filepath.Join(stateDir, "ci-"+active.ID+".iso")
	activeWork := filepath.Join(stateDir, "work", active.ID)
	unknownStaging := filepath.Join(stateDir, "staging-20261216T010101-p1-zzzz-333")
	for _, p := range []string{doneStaging, doneISO, doneWork, activeStaging, activeISO, activeWork, unknownStaging} {
		mk(p, p == doneStaging || p == doneWork || p == activeStaging || p == activeWork || p == unknownStaging)
	}

	fx.tr.On("PveshGet", []byte("[]"), nil)
	if _, err := fx.w.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{doneStaging, doneISO, doneWork} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("terminal run local leftover survived: %s", p)
		}
	}
	for _, p := range []string{activeStaging, activeISO, activeWork, unknownStaging} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("must not touch %s: %v", p, err)
		}
	}
}

// unreachable 的 run 没有活着的执行者（租约已过期才会进入该状态），work/<runID>、
// staging-<runID>-*、ci-<runID>.iso 都是它私有的临时物。要等它收敛到 done 才清，
// 会让长期收不了口的现场（VM 还在场、缺席证明失败、destroyed 证据写不进）把状态目录越积越大。
func TestReconcileSweepsUnreachableLocalArtifacts(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	fx.cfg.Storage.ISO = "hdd"
	stateDir := t.TempDir()
	fx.w.d.StateDir = stateDir

	id := "20261216T010101-p1-bbbb"
	fx.seedRunning(t, id)
	cur, err := fx.st.GetRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.st.TransitionRun(ctx, id, "running", "unreachable", cur.Epoch); err != nil {
		t.Fatal(err)
	}
	// 分配仍在、VM 仍在场（无标记，reapListed 不动它）：run 本轮收不了口，保持 unreachable。
	vmid, err := fx.st.AllocateVMID(ctx, "c1", id, 900, 999)
	if err != nil {
		t.Fatal(err)
	}
	fx.tr.vms = []pvetransport.VMRow{{VMID: vmid, Name: "ci-" + id, Status: "running"}}

	work := filepath.Join(stateDir, "work", id)
	staging := filepath.Join(stateDir, "staging-"+id+"-777")
	iso := filepath.Join(stateDir, "ci-"+id+".iso")
	for _, p := range []string{work, staging} {
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(iso, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	fx.tr.On("PveshGet", []byte("[]"), nil)
	if _, err := fx.w.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := fx.st.GetRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "unreachable" {
		t.Fatalf("state = %s, want unreachable (VM still present)", got.State)
	}
	for _, p := range []string{work, staging, iso} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("unreachable run local leftover survived: %s", p)
		}
	}
}

// 终态必须与销毁证据一致：reap 已经销毁 VM 并写下 destroyed 事件（分配也释放了），
// reconcile 收口 unreachable run 时不能一边有销毁证据、一边在终态里说「没销毁」。
func TestReconcileFinalUnreachableKeepsDestroyedEvidenceWithoutAllocation(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	run := fx.submitSameSource("k-ev-noalloc")
	if _, err := fx.st.TransitionRun(ctx, run.ID, "queued", "running", run.Epoch); err != nil {
		t.Fatal(err)
	}
	cur, err := fx.st.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	unreach, err := fx.st.TransitionRun(ctx, run.ID, cur.State, "unreachable", cur.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	// reap 的销毁证据：destroyed 事件已落，分配已释放。
	if _, err := fx.st.AppendEvent(ctx, store.Event{RunID: run.ID, Epoch: unreach.Epoch,
		Type: "destroyed", Data: []byte(`{"vmid":950,"by":"reap"}`)}); err != nil {
		t.Fatal(err)
	}

	if _, err := fx.w.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := fx.st.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "done" {
		t.Fatalf("state=%s, want done", got.State)
	}
	if !strings.Contains(string(got.VerdictJSON), `"destroyed":true`) {
		t.Fatalf("verdict must carry cleanup.destroyed=true (the destroy evidence exists): %s", got.VerdictJSON)
	}
}

// attach 与 leader 终态竞态：follower 已挂上但 leader 先终态、copy 错过，Reconcile 必须收敛。
func TestStuckAttachedFollowerSettlesAfterLeaderDone(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	a := fx.submitSameSource("k1")
	b := fx.submitSameSource("k2")
	if b.AttachedTo != a.ID {
		t.Fatalf("precondition attach: %q want %q", b.AttachedTo, a.ID)
	}
	// 模拟 leader 已终态，但 copyToFollowers 没跑到。
	if err := fx.st.SetVerdict(ctx, a.ID, []byte(`{"status":"passed","runId":"`+a.ID+`"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.st.TransitionRun(ctx, a.ID, "queued", "done", a.Epoch); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.w.RunOnce(ctx); err != nil { // Reconcile 内 settleQueuedFollowers
		t.Fatal(err)
	}
	b2, err := fx.st.GetRun(ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if b2.State != "done" || !strings.Contains(string(b2.VerdictJSON), "passed") {
		t.Fatalf("follower state=%s verdict=%s", b2.State, b2.VerdictJSON)
	}
}

// follower 的取消必须赢过 leader 的 verdict。
func TestFollowerCancelWinsOverLeaderVerdict(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	a := fx.submitSameSource("k1")
	b := fx.submitSameSource("k2")
	if b.AttachedTo != a.ID {
		t.Fatal("precondition attach")
	}
	if err := fx.st.RequestCancel(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.w.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	b2, _ := fx.st.GetRun(ctx, b.ID)
	if b2.State != "done" || !strings.Contains(string(b2.VerdictJSON), "cancelled") {
		t.Fatalf("cancelled follower state=%s verdict=%s", b2.State, b2.VerdictJSON)
	}
	a2, _ := fx.st.GetRun(ctx, a.ID)
	if a2.State != "done" || !strings.Contains(string(a2.VerdictJSON), "passed") {
		t.Fatalf("leader state=%s verdict=%s", a2.State, a2.VerdictJSON)
	}
}

// 同内容请求在 leader 已 running 时也应合并；else 会多跑一次构建并破坏「同输入合并」承诺。
func TestSameContentAttachesToRunningLeader(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	a := fx.submitSameSource("k1")
	if _, err := fx.st.TransitionRun(ctx, a.ID, "queued", "running", a.Epoch); err != nil {
		t.Fatal(err)
	}
	b := fx.submitSameSource("k2")
	if b.AttachedTo != a.ID {
		t.Fatalf("attached_to=%q, want running leader %q", b.AttachedTo, a.ID)
	}
}

// coalesce:false 显式关闭合并（spec §13.3）：同内容也各自排队。
func TestCoalesceFalseSkipsAttach(t *testing.T) {
	fx := newWorkerFx(t)
	a := fx.submit("tar1", `{"coalesce":false}`, "k1")
	b := fx.submit("tar1", `{"coalesce":false}`, "k2")
	if a.ID == b.ID {
		t.Fatal("distinct idempotency keys must create distinct runs")
	}
	if b.AttachedTo != "" {
		t.Fatalf("coalesce=false attached to %q", b.AttachedTo)
	}
}

// 错误路径 verdict 也必须带契约字段（schemaVersion/runId/action），否则客户端解析不一致。
func TestErrorPathVerdictsAreNormalized(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	fx.w.cfg.QueueDeadline = time.Minute
	run := fx.submitSameSource("k1")
	fx.advance(2 * time.Minute)
	if _, err := fx.w.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	r, err := fx.st.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		SchemaVersion int    `json:"schemaVersion"`
		RunID         string `json:"runId"`
		Action        string `json:"action"`
		FailureClass  string `json:"failureClass"`
	}
	if err := json.Unmarshal(r.VerdictJSON, &v); err != nil {
		t.Fatalf("verdict json: %v (%s)", err, r.VerdictJSON)
	}
	if v.SchemaVersion != verdict.SchemaVersion || v.RunID != run.ID || v.Action != "done" {
		t.Fatalf("verdict contract fields = %+v", v)
	}
	if v.FailureClass != verdict.FCQueueRefused {
		t.Fatalf("failureClass=%q, want queue_refused", v.FailureClass)
	}
}

// 归属不可证（标记不符）：保留 VM 与分配，run 记 orphaned 终态并写审计，不再每轮重试。
// 这不是「lost」——VM 没被销毁，只是放弃接管，报告归入 aborted。
func TestReconcileMarkerMismatchOrphansRun(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	run := fx.seedRunning(t, "20261216T010101-p1-eeee")
	vmid, err := fx.st.AllocateVMID(ctx, "c1", run.ID, 950, 999)
	if err != nil {
		t.Fatal(err)
	}
	fx.tr.vms = []pvetransport.VMRow{{VMID: vmid, Status: "running"}}
	fx.tr.configs[vmid] = "description: " + pipeline.RunMarker(fx.key, "some-other-run", vmid, fx.now) + "\n"
	rep, err := fx.w.Reconcile(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Aborted) != 1 || rep.Aborted[0] != run.ID {
		t.Fatalf("report=%+v", rep)
	}
	if len(rep.Lost) != 0 {
		t.Fatalf("marker mismatch is not a destroyed-and-lost run: %+v", rep)
	}
	if fx.tr.destroyCalls != 0 {
		t.Fatalf("foreign VM must not be destroyed (destroyCalls=%d)", fx.tr.destroyCalls)
	}
	got, _ := fx.st.GetRun(ctx, run.ID)
	if got.State != "done" || !strings.Contains(string(got.VerdictJSON), "orphaned") {
		t.Fatalf("state=%s verdict=%s", got.State, got.VerdictJSON)
	}
	if allocs, _ := fx.st.Allocations(ctx, "c1"); len(allocs) != 1 {
		t.Fatalf("allocation must be kept for manual inspection: %+v", allocs)
	}
	if n, err := fx.st.CountAudit(ctx, "orphaned_vm"); err != nil || n != 1 {
		t.Fatalf("orphaned_vm audit rows=%d err=%v", n, err)
	}
}

// vmLeftBehind 解析失败按「可能残留」处理：保留分配比提前复用号段安全。
func TestVMLeftBehindUnparseableKeepsAllocation(t *testing.T) {
	if !vmLeftBehind([]byte("not json")) {
		t.Fatal("unparseable verdict must conservatively keep the allocation")
	}
}

// 孤儿 VM 的写前审计失败时不得执行远端销毁（spec §25.6：intent 落不下就不动远端）。
func TestReapOrphanAuditFailureBlocksDestroy(t *testing.T) {
	t.Setenv("PVE_CI_FAULT_ALLOW", "1")
	t.Setenv("PVE_CI_FAULT", "audit_fail")
	ctx := context.Background()
	fx := newWorkerFx(t)
	vmid := 970
	fx.tr.vms = []pvetransport.VMRow{{VMID: vmid, Status: "stopped"}}
	fx.tr.configs[vmid] = "description: " + pipeline.RunMarker(fx.key, "r-orphan-missing", vmid, fx.now.Add(-time.Hour)) + "\n"
	acts, err := fx.w.Reap(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(acts) != 1 || acts[0].Err == "" {
		t.Fatalf("audit failure must surface as action error: %+v", acts)
	}
	if fx.tr.destroyCalls != 0 {
		t.Fatalf("destroy called %d times without persisted intent", fx.tr.destroyCalls)
	}
}

// verdict 写失败时 run 必须留在 unreachable（分配保留），交给 reconcile 下一轮收敛。
func TestReapVerdictWriteFailureKeepsUnreachable(t *testing.T) {
	t.Setenv("PVE_CI_FAULT_ALLOW", "1")
	t.Setenv("PVE_CI_FAULT", "verdict_fail")
	ctx := context.Background()
	fx := newWorkerFx(t)
	run := fx.submitSameSource("kvf")
	if _, err := fx.st.TransitionRun(ctx, run.ID, run.State, "running", run.Epoch); err != nil {
		t.Fatal(err)
	}
	cur, err := fx.st.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.st.TransitionRun(ctx, run.ID, cur.State, "unreachable", cur.Epoch); err != nil {
		t.Fatal(err)
	}
	vmid, err := fx.st.AllocateVMID(ctx, "c1", run.ID, 950, 999)
	if err != nil {
		t.Fatal(err)
	}
	fx.tr.vms = []pvetransport.VMRow{{VMID: vmid, Status: "stopped"}}
	fx.tr.configs[vmid] = "description: " + pipeline.RunMarker(fx.key, run.ID, vmid, fx.now) + "\n"
	acts, err := fx.w.Reap(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(acts) != 1 || acts[0].Err == "" {
		t.Fatalf("verdict failure must surface as action error: %+v", acts)
	}
	gone, err := fx.st.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gone.State != "unreachable" {
		t.Fatalf("run must stay unreachable until verdict persists, got %s", gone.State)
	}
	allocs, err := fx.st.Allocations(ctx, "c1")
	if err != nil || len(allocs) != 1 {
		t.Fatalf("allocation must be kept for reconcile: %+v %v", allocs, err)
	}
}

// 销毁证明必须同时核验 thin 存储卷残留：config 消失但卷还在 → 不置 destroyed、不释放分配。
func TestReapRefusesDestroyWithVolumeResidue(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	fx.cfg.Storage.Thin = "local-lvm"
	run := fx.submitSameSource("kres")
	if _, err := fx.st.TransitionRun(ctx, run.ID, run.State, "running", run.Epoch); err != nil {
		t.Fatal(err)
	}
	cur, _ := fx.st.GetRun(ctx, run.ID)
	if _, err := fx.st.TransitionRun(ctx, run.ID, cur.State, "unreachable", cur.Epoch); err != nil {
		t.Fatal(err)
	}
	vmid, err := fx.st.AllocateVMID(ctx, "c1", run.ID, 950, 999)
	if err != nil {
		t.Fatal(err)
	}
	fx.tr.vms = []pvetransport.VMRow{{VMID: vmid, Status: "stopped"}}
	fx.tr.configs[vmid] = "description: " + pipeline.RunMarker(fx.key, run.ID, vmid, fx.now) +
		"\nscsi0: local-lvm:vm-" + strconv.Itoa(vmid) + "-disk-0,size=32G\n"
	fx.tr.thinContent = `[{"volid":"local-lvm:vm-` + strconv.Itoa(vmid) + `-disk-0"}]`
	acts, err := fx.w.Reap(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(acts) != 1 || !strings.Contains(acts[0].Err, "residue") {
		t.Fatalf("volume residue must fail the destroy proof: %+v", acts)
	}
	got, _ := fx.st.GetRun(ctx, run.ID)
	if got.State != "unreachable" {
		t.Fatalf("run must stay unreachable when destroy unproven, got %s", got.State)
	}
	if allocs, _ := fx.st.Allocations(ctx, "c1"); len(allocs) != 1 {
		t.Fatalf("allocation must be kept when destroy unproven: %+v", allocs)
	}
}

// 接管销毁同样要卷残留证明。
func TestReconcileAdoptRequiresNoVolumeResidue(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	fx.cfg.Storage.Thin = "local-lvm"
	run := fx.seedRunning(t, "20261216T010101-p1-rvol")
	vmid, err := fx.st.AllocateVMID(ctx, "c1", run.ID, 950, 999)
	if err != nil {
		t.Fatal(err)
	}
	fx.tr.vms = []pvetransport.VMRow{{VMID: vmid, Status: "running"}}
	fx.tr.configs[vmid] = "description: " + pipeline.RunMarker(fx.key, run.ID, vmid, fx.now.Add(-time.Hour)) +
		"\nscsi0: local-lvm:vm-" + strconv.Itoa(vmid) + "-disk-0,size=32G\n"
	fx.tr.thinContent = `[{"volid":"local-lvm:vm-` + strconv.Itoa(vmid) + `-disk-0"}]`
	// 残留未证实是现场问题：Reconcile 不得报错（报错会让 worker 退出并连带关停 server），
	// run 必须留在 unreachable、分配保留、并记 destroy_unverified 供下一轮/人工看到。
	if _, err = fx.w.Reconcile(ctx); err != nil {
		t.Fatalf("unproven destroy must not fail the reconcile pass: %v", err)
	}
	got, _ := fx.st.GetRun(ctx, run.ID)
	if got.State != "unreachable" {
		t.Fatalf("run must stay unreachable when destroy proof failed, got %s", got.State)
	}
	if allocs, _ := fx.st.Allocations(ctx, "c1"); len(allocs) != 1 {
		t.Fatalf("allocation must be kept: %+v", allocs)
	}
	if !runEvents(t, fx, run.ID)["destroy_unverified"] {
		t.Fatal("unproven destroy must be recorded as destroy_unverified")
	}
}

// 接管时 config 读取失败（SSH 抖动）不能让 worker 退出：run 留 running，下一轮重试。
func TestReconcileAdoptConfigReadFailureIsNotFatal(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	run := fx.seedRunning(t, "20261216T010101-p1-rcfg")
	vmid, err := fx.st.AllocateVMID(ctx, "c1", run.ID, 950, 999)
	if err != nil {
		t.Fatal(err)
	}
	fx.tr.vms = []pvetransport.VMRow{{VMID: vmid, Status: "running"}}
	fx.tr.configErrs[vmid] = errors.New("ssh: connection reset")
	if _, err := fx.w.Reconcile(ctx); err != nil {
		t.Fatalf("config read failure must not fail the reconcile pass: %v", err)
	}
	if got, _ := fx.st.GetRun(ctx, run.ID); got.State != "running" {
		t.Fatalf("run must stay running for the next round, got %s", got.State)
	}
	if fx.tr.destroyCalls != 0 {
		t.Fatalf("must not destroy when ownership cannot be read: %d", fx.tr.destroyCalls)
	}
	if !runEvents(t, fx, run.ID)["destroy_unverified"] {
		t.Fatal("unreadable config must be recorded as destroy_unverified")
	}
}

// config 未解析出卷（volids 为空）不代表 thin 上没有同 vmid 命名残留：
// 空清单也必须按 vm-<vmid>-disk- 核验，否则 VMID 释放复用会撞卷名。
func TestReapRefusesDestroyWhenVMIDDisksRemainWithoutConfigVolids(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	fx.cfg.Storage.Thin = "local-lvm"
	run := fx.submitSameSource("kempty")
	if _, err := fx.st.TransitionRun(ctx, run.ID, run.State, "running", run.Epoch); err != nil {
		t.Fatal(err)
	}
	cur, _ := fx.st.GetRun(ctx, run.ID)
	if _, err := fx.st.TransitionRun(ctx, run.ID, cur.State, "unreachable", cur.Epoch); err != nil {
		t.Fatal(err)
	}
	vmid, err := fx.st.AllocateVMID(ctx, "c1", run.ID, 950, 999)
	if err != nil {
		t.Fatal(err)
	}
	fx.tr.vms = []pvetransport.VMRow{{VMID: vmid, Status: "stopped"}}
	fx.tr.configs[vmid] = "description: " + pipeline.RunMarker(fx.key, run.ID, vmid, fx.now) + "\n"
	fx.tr.thinContent = `[{"volid":"local-lvm:vm-` + strconv.Itoa(vmid) + `-disk-0"}]`
	acts, err := fx.w.Reap(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(acts) != 1 || !strings.Contains(acts[0].Err, "residue") {
		t.Fatalf("vmid-named residue must fail the proof even with empty volids: %+v", acts)
	}
	if got, _ := fx.st.GetRun(ctx, run.ID); got.State != "unreachable" {
		t.Fatalf("run must stay unreachable when destroy unproven, got %s", got.State)
	}
	if allocs, _ := fx.st.Allocations(ctx, "c1"); len(allocs) != 1 {
		t.Fatalf("allocation must be kept when destroy unproven: %+v", allocs)
	}
}

// 接管的 VM 若 config 里没有可识别卷，仍要按 vm-<vmid>-disk- 命名核残留。
func TestReconcileAdoptRefusesDestroyWhenVMIDDisksRemainWithoutConfigVolids(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	fx.cfg.Storage.Thin = "local-lvm"
	run := fx.seedRunning(t, "20261216T010101-p1-remp")
	vmid, err := fx.st.AllocateVMID(ctx, "c1", run.ID, 950, 999)
	if err != nil {
		t.Fatal(err)
	}
	fx.tr.vms = []pvetransport.VMRow{{VMID: vmid, Status: "running"}}
	fx.tr.configs[vmid] = "description: " + pipeline.RunMarker(fx.key, run.ID, vmid, fx.now.Add(-time.Hour)) + "\n"
	fx.tr.thinContent = `[{"volid":"local-lvm:vm-` + strconv.Itoa(vmid) + `-disk-0"}]`
	if _, err = fx.w.Reconcile(ctx); err != nil {
		t.Fatalf("unproven destroy must not fail the reconcile pass: %v", err)
	}
	if got, _ := fx.st.GetRun(ctx, run.ID); got.State == "done" {
		t.Fatal("run must not finish when destroy proof failed")
	}
	if !runEvents(t, fx, run.ID)["destroy_unverified"] {
		t.Fatal("vmid-named residue must be recorded as destroy_unverified")
	}
	if allocs, _ := fx.st.Allocations(ctx, "c1"); len(allocs) != 1 {
		t.Fatalf("allocation must be kept: %+v", allocs)
	}
}

// 孤儿 VM 的 vmid 仍被分配表分给另一个活跃 run：绝不销毁（防 DB 回滚/分叉时误删活 VM）。
func TestReapSkipsOrphanWithConflictingAllocation(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	live := fx.seedRunning(t, "20261216T010101-p1-live")
	vmid, err := fx.st.AllocateVMID(ctx, "c1", live.ID, 950, 999)
	if err != nil {
		t.Fatal(err)
	}
	fx.tr.vms = []pvetransport.VMRow{{VMID: vmid, Status: "stopped"}}
	// marker 指向 DB 中不存在的 run，且时间远超孤儿宽限。
	fx.tr.configs[vmid] = "description: " + pipeline.RunMarker(fx.key, "20261216T010101-p1-ghost", vmid, fx.now.Add(-2*time.Hour)) + "\n"
	acts, err := fx.w.Reap(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(acts) != 1 || acts[0].Kind != "skip" || acts[0].Err != "" {
		t.Fatalf("vmid allocated to another run must be a visible skip, not destroy: %+v", acts)
	}
	if !strings.Contains(acts[0].Reason, "allocation-held-by") {
		t.Fatalf("skip reason = %q", acts[0].Reason)
	}
	if fx.tr.destroyCalls != 0 {
		t.Fatalf("destroy called %d times on allocated vmid", fx.tr.destroyCalls)
	}
	if allocs, _ := fx.st.Allocations(ctx, "c1"); len(allocs) != 1 || allocs[0].RunID != live.ID {
		t.Fatalf("live allocation touched: %+v", allocs)
	}
}

// 接管销毁的 destroy_issued 必须带卷清单：否则崩溃重启后 VM 已消失，下一轮无法复核残留。
func TestReconcileAdoptDestroyIssuedRecordsVolids(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	run := fx.seedRunning(t, "20261216T010101-p1-avol")
	vmid, err := fx.st.AllocateVMID(ctx, "c1", run.ID, 950, 999)
	if err != nil {
		t.Fatal(err)
	}
	fx.tr.vms = []pvetransport.VMRow{{VMID: vmid, Status: "running"}}
	fx.tr.configs[vmid] = "description: " + pipeline.RunMarker(fx.key, run.ID, vmid, fx.now.Add(-time.Hour)) +
		"\nscsi0: local-lvm:vm-" + strconv.Itoa(vmid) + "-disk-0,size=32G\n"
	if _, err := fx.w.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	volids := destroyIssuedData(t, fx, run.ID, vmid)
	want := "local-lvm:vm-" + strconv.Itoa(vmid) + "-disk-0"
	if len(volids) != 1 || volids[0] != want {
		t.Fatalf("destroy_issued volids = %v, want [%s]", volids, want)
	}
}

// reaper 的 destroy_issued 同样必须带卷清单。
func TestReapDestroyIssuedRecordsVolids(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	run := fx.submitSameSource("krv")
	if _, err := fx.st.TransitionRun(ctx, run.ID, run.State, "running", run.Epoch); err != nil {
		t.Fatal(err)
	}
	cur, _ := fx.st.GetRun(ctx, run.ID)
	if _, err := fx.st.TransitionRun(ctx, run.ID, cur.State, "done", cur.Epoch); err != nil {
		t.Fatal(err)
	}
	fx.tr.vms = []pvetransport.VMRow{{VMID: 950, Status: "stopped"}}
	fx.tr.configs[950] = "description: " + pipeline.RunMarker(fx.key, run.ID, 950, fx.now) +
		"\nscsi0: local-lvm:vm-950-disk-0,size=32G\n"
	acts, err := fx.w.Reap(ctx, false)
	if err != nil || len(acts) != 1 || acts[0].Err != "" {
		t.Fatalf("acts=%+v err=%v", acts, err)
	}
	volids := destroyIssuedData(t, fx, run.ID, 950)
	if len(volids) != 1 || volids[0] != "local-lvm:vm-950-disk-0" {
		t.Fatalf("destroy_issued volids = %v", volids)
	}
}

// unreachable run 的 VM 已消失但 thin 仍有该 vmid 的卷：不得终态化、不得释放分配。
func TestReconcileUnreachableAbsentVMWithResidueKeepsAllocation(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	run := fx.submitSameSource("kur-res")
	if _, err := fx.st.TransitionRun(ctx, run.ID, run.State, "running", run.Epoch); err != nil {
		t.Fatal(err)
	}
	cur, _ := fx.st.GetRun(ctx, run.ID)
	if _, err := fx.st.TransitionRun(ctx, run.ID, cur.State, "unreachable", cur.Epoch); err != nil {
		t.Fatal(err)
	}
	vmid, err := fx.st.AllocateVMID(ctx, "c1", run.ID, 950, 999)
	if err != nil {
		t.Fatal(err)
	}
	fx.tr.thinContent = `[{"volid":"local-lvm:vm-` + strconv.Itoa(vmid) + `-disk-0"}]`
	if _, err := fx.w.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := fx.st.GetRun(ctx, run.ID)
	if got.State != "unreachable" {
		t.Fatalf("run with residue must stay unreachable, got %s", got.State)
	}
	if allocs, _ := fx.st.Allocations(ctx, "c1"); len(allocs) != 1 {
		t.Fatalf("allocation must be kept while residue exists: %+v", allocs)
	}
}

// lease 过期、VM 不在场但 thin 残留该 vmid 的卷：不得置 aborted、不得释放分配。
func TestReconcileAbsentVMWithResidueKeepsAllocation(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	run := fx.seedRunning(t, "20261216T010101-p1-resa")
	vmid, err := fx.st.AllocateVMID(ctx, "c1", run.ID, 950, 999)
	if err != nil {
		t.Fatal(err)
	}
	fx.tr.thinContent = `[{"volid":"local-lvm:vm-` + strconv.Itoa(vmid) + `-disk-0"}]`
	if _, err := fx.w.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := fx.st.GetRun(ctx, run.ID)
	if got.State == "done" {
		t.Fatalf("run with residue must not be terminalized: %s", got.State)
	}
	if allocs, _ := fx.st.Allocations(ctx, "c1"); len(allocs) != 1 {
		t.Fatalf("allocation must be kept while residue exists: %+v", allocs)
	}
}

// 终态 run 的分配在 VM 不在场但 thin 仍有残留时也不得释放（否则 vmid 复用会撞卷名）。
func TestReconcileTerminalAllocationWithResidueKeepsVMID(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	run := fx.submitSameSource("kres-term")
	if _, err := fx.st.TransitionRun(ctx, run.ID, run.State, "running", run.Epoch); err != nil {
		t.Fatal(err)
	}
	cur, _ := fx.st.GetRun(ctx, run.ID)
	if _, err := fx.st.TransitionRun(ctx, run.ID, cur.State, "done", cur.Epoch); err != nil {
		t.Fatal(err)
	}
	vmid, err := fx.st.AllocateVMID(ctx, "c1", run.ID, 950, 999)
	if err != nil {
		t.Fatal(err)
	}
	fx.tr.thinContent = `[{"volid":"local-lvm:vm-` + strconv.Itoa(vmid) + `-disk-0"}]`
	if _, err := fx.w.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if allocs, _ := fx.st.Allocations(ctx, "c1"); len(allocs) != 1 {
		t.Fatalf("terminal allocation must be kept while residue exists: %+v", allocs)
	}
}

// destroyed 事件写失败不得吞：reap 必须报告错误、保留分配与 unreachable 非终态。
func TestReapDestroyedEventFailureKeepsAllocation(t *testing.T) {
	t.Setenv("PVE_CI_FAULT_ALLOW", "1")
	t.Setenv("PVE_CI_FAULT", "event_fail_destroyed")
	ctx := context.Background()
	fx := newWorkerFx(t)
	run := fx.submitSameSource("kevf")
	if _, err := fx.st.TransitionRun(ctx, run.ID, run.State, "running", run.Epoch); err != nil {
		t.Fatal(err)
	}
	cur, _ := fx.st.GetRun(ctx, run.ID)
	if _, err := fx.st.TransitionRun(ctx, run.ID, cur.State, "unreachable", cur.Epoch); err != nil {
		t.Fatal(err)
	}
	vmid, err := fx.st.AllocateVMID(ctx, "c1", run.ID, 950, 999)
	if err != nil {
		t.Fatal(err)
	}
	fx.tr.vms = []pvetransport.VMRow{{VMID: vmid, Status: "stopped"}}
	fx.tr.configs[vmid] = "description: " + pipeline.RunMarker(fx.key, run.ID, vmid, fx.now) + "\n"
	acts, err := fx.w.Reap(ctx, false)
	if err != nil || len(acts) != 1 {
		t.Fatalf("acts=%+v err=%v", acts, err)
	}
	if acts[0].Err == "" {
		t.Fatal("destroyed event write failure must surface on the action")
	}
	got, _ := fx.st.GetRun(ctx, run.ID)
	if got.State != "unreachable" {
		t.Fatalf("run must stay unreachable when destroyed evidence is missing, got %s", got.State)
	}
	if allocs, _ := fx.st.Allocations(ctx, "c1"); len(allocs) != 1 {
		t.Fatalf("allocation must be retained: %+v", allocs)
	}
}

// destroyed 事件写失败不得吞：接管路径必须报错，run 保持 unreachable、分配保留。
func TestReconcileAdoptDestroyedEventFailureKeepsAllocation(t *testing.T) {
	t.Setenv("PVE_CI_FAULT_ALLOW", "1")
	t.Setenv("PVE_CI_FAULT", "event_fail_destroyed")
	ctx := context.Background()
	fx := newWorkerFx(t)
	run := fx.seedRunning(t, "20261216T010101-p1-kevd")
	vmid, err := fx.st.AllocateVMID(ctx, "c1", run.ID, 950, 999)
	if err != nil {
		t.Fatal(err)
	}
	fx.tr.vms = []pvetransport.VMRow{{VMID: vmid, Status: "running"}}
	fx.tr.configs[vmid] = "description: " + pipeline.RunMarker(fx.key, run.ID, vmid, fx.now.Add(-time.Hour)) + "\n"
	// destroyed 写失败不外抛（否则 worker 退出连带关停 server），但必须保留 unreachable 与分配并留痕。
	if _, err := fx.w.Reconcile(ctx); err != nil {
		t.Fatalf("destroyed event write failure must not fail the reconcile pass: %v", err)
	}
	got, _ := fx.st.GetRun(ctx, run.ID)
	if got.State != "unreachable" {
		t.Fatalf("run must stay unreachable, got %s", got.State)
	}
	if allocs, _ := fx.st.Allocations(ctx, "c1"); len(allocs) != 1 {
		t.Fatalf("allocation must be retained: %+v", allocs)
	}
}

// destroyIssuedData 从事件流读取指定 vmid 的 destroy_issued 卷清单（缺事件则失败）。
func destroyIssuedData(t *testing.T, fx *workerFx, runID string, vmid int) []string {
	t.Helper()
	evs, err := fx.st.Events(context.Background(), runID, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range evs {
		if e.Type != "destroy_issued" {
			continue
		}
		var d struct {
			VMID   int      `json:"vmid"`
			Volids []string `json:"volids"`
		}
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatal(err)
		}
		if d.VMID == vmid {
			return d.Volids
		}
	}
	t.Fatalf("destroy_issued event for vmid %d missing", vmid)
	return nil
}

// 跨项目内容相同不得合并（也不得互借结果缓存）：preKey/fullKey 带项目维度。
// A、B 两个项目上传字节完全相同的 ci.json 与快照时，B 的提交不能 attach 到 A 的 run 上。
func TestSameContentAcrossProjectsDoesNotAttach(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	if err := fx.st.CreateProject(ctx, "p2", "P2"); err != nil {
		t.Fatal(err)
	}
	if err := fx.st.PutSnapshot(ctx, store.SnapshotRow{Project: "p2", TarSHA: "tar1", ContentSHA: "content1", Actor: "u1", CreatedAt: fx.now}); err != nil {
		t.Fatal(err)
	}
	if err := fx.st.PutCIConfig(ctx, "p2", "cfg1", "2", []byte(`{"schemaVersion":2}`)); err != nil {
		t.Fatal(err)
	}
	a := fx.submitSameSource("k1")
	if _, err := fx.st.TransitionRun(ctx, a.ID, "queued", "running", a.Epoch); err != nil {
		t.Fatal(err)
	}
	b, _, err := fx.w.Submit(ctx, SubmitParams{
		Project: "p2", Actor: "u1", TarSHA: "tar1", ConfigSHA: "cfg1",
		FlagsJSON: "{}", IdempotencyKey: "k2", RequestHash: "rh-k2",
	})
	if err != nil {
		t.Fatal(err)
	}
	if b.AttachedTo != "" {
		t.Fatalf("cross-project run attached to %q", b.AttachedTo)
	}
	if b.PreKey == a.PreKey {
		t.Fatal("preKey must include project")
	}
}

// 同秒同项目撞 run id 时换随机后缀重试（此前直接返回 ErrDuplicateRun → HTTP 500）。
func TestSubmitRetriesOnRunIDCollision(t *testing.T) {
	fx := newWorkerFx(t)
	ctx := context.Background()
	if _, _, err := fx.st.CreateRun(ctx, store.CreateRunParams{
		ID: "20261216T100000-p1-aaaa", Project: "p1", Actor: "u1", Cluster: "c1", PreKey: "pk-x",
		TarSHA: "tar1", ContentSHA: "content1", ConfigSHA: "cfg1",
		FlagsJSON: "{}", IdempotencyKey: "other-key", RequestHash: "rh-other",
	}); err != nil {
		t.Fatal(err)
	}
	seq := []string{"aaaa", "bbbb"}
	i := 0
	fx.w.d.RandHex = func(n int) string {
		if i >= len(seq) {
			t.Fatalf("unexpected extra randHex call")
		}
		s := seq[i]
		i++
		return s
	}
	run := fx.submitSameSource("k1")
	if run.ID != "20261216T100000-p1-bbbb" {
		t.Fatalf("run id = %q, want retry suffix bbbb", run.ID)
	}
}

// 长项目名（合法上限 64 字符）mint 的 run id 必须仍能拼出合法的 VM 名：
// "ci-"+runID 超出 pvetransport 的名字预算时，clone 在控制器侧就被自己拒绝，
// run 直接失败。服务端 mint 此前不截 slug（CLI 的 slugFromProject 截 8 字符）。
func TestSubmitRunIDFitsVMNameBudgetForLongProject(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	proj := strings.Repeat("abcdefghij", 6) + "wxyz" // 64 字符，schema.ValidProjectSlug 通过
	if err := fx.st.CreateProject(ctx, proj, proj); err != nil {
		t.Fatal(err)
	}
	if err := fx.st.PutSnapshot(ctx, store.SnapshotRow{Project: proj, TarSHA: "tarL", ContentSHA: "contentL", Actor: "u1", CreatedAt: fx.now}); err != nil {
		t.Fatal(err)
	}
	if err := fx.st.PutCIConfig(ctx, proj, "cfgL", "2", []byte(`{"schemaVersion":2}`)); err != nil {
		t.Fatal(err)
	}
	run, _, err := fx.w.Submit(ctx, SubmitParams{
		Project: proj, Actor: "u1", TarSHA: "tarL", ConfigSHA: "cfgL",
		FlagsJSON: "{}", IdempotencyKey: "k-long", RequestHash: "rh-k-long",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := pvetransport.ValidVMName("ci-" + strings.ToLower(run.ID)); err != nil {
		t.Fatalf("run id %q makes VM name invalid: %v", run.ID, err)
	}
}

// 崩溃恢复收口时不能丢销毁证明：run 已是 unreachable 且此前写过 destroy_issued
// （我们确实下过销毁意图），下一轮缺席证明通过后收口——终态必须带 cleanup.destroyed=true
// 与 destroyed 事件。此前这条路径直接收口，终态说「没销毁」，审计里也没有销毁证明。
func TestReconcileFinalUnreachableKeepsDestroyEvidence(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	run := fx.submitSameSource("k-ev")
	if _, err := fx.st.TransitionRun(ctx, run.ID, run.State, "running", run.Epoch); err != nil {
		t.Fatal(err)
	}
	cur, err := fx.st.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	unreach, err := fx.st.TransitionRun(ctx, run.ID, cur.State, "unreachable", cur.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.st.AllocateVMID(ctx, "c1", run.ID, 950, 999); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.st.AppendEvent(ctx, store.Event{RunID: run.ID, Epoch: unreach.Epoch,
		Type: "destroy_issued", Data: []byte(`{"vmid":950}`)}); err != nil {
		t.Fatal(err)
	}

	if _, err := fx.w.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := fx.st.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "done" {
		t.Fatalf("state=%s, want done", got.State)
	}
	if !strings.Contains(string(got.VerdictJSON), `"destroyed":true`) {
		t.Fatalf("verdict must carry cleanup.destroyed=true after a recorded destroy intent: %s", got.VerdictJSON)
	}
	evs, err := fx.st.Events(ctx, run.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	hasDestroyed := false
	for _, e := range evs {
		if e.Type == "destroyed" {
			hasDestroyed = true
		}
	}
	if !hasDestroyed {
		t.Fatalf("destroyed event missing after reconcile finalize: %+v", evs)
	}
}

// destroyed 事件写不进去时不能收口：终态的唯一销毁证明缺失，保留非终态与分配，
// 下一轮再收口（不能在没有销毁证明的情况下把 run 判成 done）。
func TestReconcileFinalUnreachableKeepsRunWhenDestroyedEventFails(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	run := fx.submitSameSource("k-evf")
	if _, err := fx.st.TransitionRun(ctx, run.ID, run.State, "running", run.Epoch); err != nil {
		t.Fatal(err)
	}
	cur, err := fx.st.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	unreach, err := fx.st.TransitionRun(ctx, run.ID, cur.State, "unreachable", cur.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.st.AllocateVMID(ctx, "c1", run.ID, 950, 999); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.st.AppendEvent(ctx, store.Event{RunID: run.ID, Epoch: unreach.Epoch,
		Type: "destroy_issued", Data: []byte(`{"vmid":950}`)}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PVE_CI_FAULT_ALLOW", "1")
	t.Setenv("PVE_CI_FAULT", "event_fail_destroyed")

	if _, err := fx.w.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := fx.st.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "unreachable" {
		t.Fatalf("state=%s, want unreachable (destroy proof missing)", got.State)
	}
	if allocs, _ := fx.st.Allocations(ctx, "c1"); len(allocs) != 1 {
		t.Fatalf("allocation must be kept while destroy proof is missing: %+v", allocs)
	}
}

// 崩溃遗留的 work/<runID>（上个进程解包中途退出）不得让再次解包直接失败：
// Unpack 用 O_EXCL 防覆盖，残片会让 prepareSource 报 EEXIST。目录是 run 私有临时物，先清再解。
func TestPrepareSourceClearsCrashLeftoverWorkDir(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	stateDir := t.TempDir()
	fx.w.d.StateDir = stateDir
	srcRoot := t.TempDir()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	body := []byte("hello")
	if err := tw.WriteHeader(&tar.Header{Name: "a.txt", Mode: 0o600, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	tarSHA := hex.EncodeToString(sum[:])
	if err := os.MkdirAll(filepath.Join(srcRoot, "sources"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcRoot, "sources", tarSHA+".tar"), buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	fx.w.d.Source = source.NewStore(srcRoot, fx.st)

	run := &store.Run{ID: "20261216T010101-p1-cccc", TarSHA: tarSHA}
	leftover := filepath.Join(stateDir, "work", run.ID)
	if err := os.MkdirAll(leftover, 0o700); err != nil {
		t.Fatal(err)
	}
	// 与解包内容同名：不清目录时 O_EXCL 直接 EEXIST。
	if err := os.WriteFile(filepath.Join(leftover, "a.txt"), []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, dir, err := fx.w.prepareSource(ctx, run)
	if err != nil {
		t.Fatalf("stale work dir must not block unpack: %v", err)
	}
	if dir != leftover {
		t.Fatalf("unpack dir = %q, want %q", dir, leftover)
	}
	b, err := os.ReadFile(filepath.Join(dir, "a.txt"))
	if err != nil {
		t.Fatalf("unpacked file missing: %v", err)
	}
	if string(b) != "hello" {
		t.Fatalf("a.txt = %q, want freshly unpacked content", b)
	}
}

// R2-PIPE-6：池里被外部 VM 占着的号不能一直分给下一个 run——否则 pipeline 每次
// 都拒用同一个号、释放、再分到，队列确定性卡死。
func TestAllocSkipsVMIDsOccupiedOnPVE(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	first := fx.cfg.VMID.CIStart
	fx.tr.vms = []pvetransport.VMRow{{VMID: first, Status: "running"}}
	run := fx.submitSameSource("k-skip-1")
	vmid, err := fx.w.allocVMID(ctx, run.ID)
	if err != nil {
		t.Fatalf("alloc: %v", err)
	}
	if vmid == first {
		t.Fatalf("allocated vmid %d although PVE reports it occupied", first)
	}
	if vmid != first+1 {
		t.Fatalf("vmid = %d, want %d (next free)", vmid, first+1)
	}
}

// R2-PIPE-10：收口 unreachable 时内层 CAS 结果曾被外层「分配存在」遮蔽——CAS 失败
// （另一个 owner 已收口）也会释放分配、把 run 记成本轮 Aborted。
func TestReconcileCASFailureDoesNotReleaseOrClaim(t *testing.T) {
	ctx := context.Background()
	fx := newWorkerFx(t)
	run0 := fx.seedRunning(t, "20261216T010101-p1-casf")
	run, err := fx.st.GetRun(ctx, run0.ID)
	if err != nil {
		t.Fatal(err)
	}
	cur, err := fx.st.TransitionRun(ctx, run.ID, "running", "unreachable", run.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	vmid, err := fx.st.AllocateVMID(ctx, "c1", run.ID, fx.cfg.VMID.CIStart, fx.cfg.VMID.CIEnd)
	if err != nil {
		t.Fatal(err)
	}
	fin, ferr := fx.w.finalizeUnreachable(ctx, run.ID, cur.Epoch+9, []byte(`{"status":"failed"}`), true, vmid)
	if ferr != nil {
		t.Fatal(ferr)
	}
	if fin {
		t.Fatal("stale-epoch CAS must not claim the transition")
	}
	allocs, err := fx.st.Allocations(ctx, "c1")
	if err != nil {
		t.Fatal(err)
	}
	if len(allocs) != 1 || allocs[0].State == "released" {
		t.Fatalf("allocation released although CAS failed: %+v", allocs)
	}
	got, err := fx.st.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "unreachable" {
		t.Fatalf("state = %s, want unreachable (CAS failed)", got.State)
	}
}
