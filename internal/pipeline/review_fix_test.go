package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/assert"
	"github.com/MisonL/pve-ci/internal/buildbackend"
	"github.com/MisonL/pve-ci/internal/ciproj"

	"github.com/MisonL/pve-ci/internal/journal"
	"github.com/MisonL/pve-ci/internal/ledger"
	"github.com/MisonL/pve-ci/internal/staging"
	"github.com/MisonL/pve-ci/internal/store"
	"github.com/MisonL/pve-ci/internal/verdict"
)

// 评审 P0：worker 预留的 VMID 已被 PVE 上别的 VM 占用时，绝不能 clone/teardown 它。
func TestAllocatedVMIDOccupiedIsNotUsed(t *testing.T) {
	fx := newRunFx(t)
	fx.w.VMs[930] = &fwVM{status: "stopped", desc: "someone else's vm"}
	fx.d.AllocVM = func(context.Context) (int, error) { return 930, nil }

	v, code := fx.run(t, RunOptions{})
	if code != 20 || v.Status != "failed" || v.FailureClass == nil || *v.FailureClass != "infra_failed" {
		t.Fatalf("code=%d status=%s class=%v, want infra_failed/20", code, v.Status, v.FailureClass)
	}
	if v.ErrorKind == nil || !strings.Contains(*v.ErrorKind, "occupied") {
		t.Fatalf("errorKind=%v, want mention of occupied vmid", v.ErrorKind)
	}
	for _, c := range fx.w.Calls {
		switch c {
		case "shutdown", "stop", "destroy", "clone", "set-protection":
			t.Fatalf("foreign VM at 930 was touched: calls=%v", fx.w.Calls)
		}
	}
	if _, still := fx.w.VMs[930]; !still {
		t.Fatal("foreign VM at 930 was destroyed")
	}
}

// teardown 入口必须核验 HMAC 标记；标记不属于本 run 时拒绝一切破坏性操作。
func TestTeardownRefusesForeignMarker(t *testing.T) {
	fx := newRunFx(t)
	fx.w.VMs[931] = &fwVM{status: "stopped", desc: RunMarker(fx.hmacKey, "other-run", 931, time.Now())}

	cu, err := doTeardown(context.Background(), fx.d, 931, "my-run")
	if err == nil || !strings.Contains(err.Error(), "ownership") {
		t.Fatalf("err=%v, want ownership refusal", err)
	}
	if cu.Destroyed {
		t.Fatal("destroyed=false expected when ownership refused")
	}
	if _, still := fx.w.VMs[931]; !still {
		t.Fatal("foreign VM was destroyed despite marker mismatch")
	}
	for _, c := range fx.w.Calls {
		if c == "destroy" || c == "stop" || c == "shutdown" {
			t.Fatalf("destructive call on foreign VM: %v", fx.w.Calls)
		}
	}
}

// config 读不到（传输错误 ≠ config 消失）时无法证明归属：拒绝销毁。
func TestTeardownRefusesWhenOwnershipUnverifiable(t *testing.T) {
	fx := newRunFx(t)
	fx.w.VMs[933] = &fwVM{status: "stopped", desc: RunMarker(fx.hmacKey, "my-run", 933, time.Now())}
	fx.w.ConfigErr = map[int]error{933: errors.New("ssh: connection reset")}

	cu, err := doTeardown(context.Background(), fx.d, 933, "my-run")
	if err == nil || !strings.Contains(err.Error(), "ownership") {
		t.Fatalf("err=%v, want ownership probe error", err)
	}
	if cu.Destroyed {
		t.Fatal("must not claim destroyed when config read failed")
	}
	if _, still := fx.w.VMs[933]; !still {
		t.Fatal("VM touched despite unverifiable config")
	}
}

// destroy 成功但存储内容查询失败：卷残留无法核验 → destroyed 必须保持 false。
func TestTeardownResidueCheckFailureIsNotDestroyed(t *testing.T) {
	fx := newRunFx(t)
	fx.w.VMs[934] = &fwVM{status: "stopped", desc: RunMarker(fx.hmacKey, "my-run", 934, time.Now())}
	fx.w.PveshErr = errors.New("pvesh timeout")

	cu, err := doTeardown(context.Background(), fx.d, 934, "my-run")
	if err == nil || !strings.Contains(err.Error(), "residue") {
		t.Fatalf("err=%v, want residue-check error", err)
	}
	if cu.Destroyed {
		t.Fatal("destroyed=true claimed although volume residue could not be verified")
	}
}

// 证据镜像必须包含本 run 的事件：ledgerView 此前不填 RunID，按 RunID 过滤后载荷为空。
func TestMirrorEvidenceCarriesRunEvents(t *testing.T) {
	fx := newRunFx(t)
	runID := "run-mirror"
	l, _, _ := newLedger(t)
	j := journal.NewLedgerRun(l, runID)
	d := fx.d
	d.J, d.L, d.RunID = j, l, runID
	if err := j.Append(context.Background(), ledger.TypeRequestReceived, map[string]any{"k": 1}); err != nil {
		t.Fatal(err)
	}
	mirrorEvidence(context.Background(), d, runID)
	if fx.w.MirrorPayload == "" {
		t.Fatal("mirror payload is empty; events lost before upload")
	}
	if !strings.Contains(fx.w.MirrorPayload, runID) || !strings.Contains(fx.w.MirrorPayload, ledger.TypeRequestReceived) {
		t.Fatalf("mirror payload lacks run events: %q", fx.w.MirrorPayload)
	}
}

// identity 必须绑定 stage manifest：ISO 组装完成后回填。
func TestIdentityBindsStageManifest(t *testing.T) {
	fx := newRunFx(t)
	var got string
	fx.d.IdentityStage = func(sha string) string { got = sha; return "id-stage" }
	fx.d.ISOBuild = func(req staging.BuildRequest) (staging.ISOInfo, error) {
		isoPath := filepath.Join(t.TempDir(), "ci-"+req.RunID+".iso")
		_ = os.WriteFile(isoPath, []byte("iso"), 0o600)
		return staging.ISOInfo{Path: isoPath, SHA256: fx.w.ISOSha, Size: 3, ManifestSHA: "man-sha", TempDir: t.TempDir()}, nil
	}
	v, code := fx.run(t, RunOptions{})
	if code != 0 {
		t.Fatalf("run code=%d class=%v", code, v.FailureClass)
	}
	if got != "man-sha" {
		t.Fatalf("IdentityStage got %q, want manifest sha", got)
	}
	if v.Identity != "id-stage" {
		t.Fatalf("verdict identity = %q, want stage-bound identity", v.Identity)
	}
}

// 构建期取消必须判 cancelled（不可重试），不能被后端包成 build_infra 后按预算再跑。
func TestCancelDuringBuildIsCancelledNotRetried(t *testing.T) {
	fx := newRunFx(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fx.d.BuildFn = func(context.Context) (string, error) {
		cancel()
		return "", fmt.Errorf("%w: timeout", buildbackend.ErrBuildInfra)
	}
	v, _ := Run(ctx, fx.d, fx.ci, RunOptions{})
	if v.FailureClass == nil || *v.FailureClass != verdict.FCCancelled {
		t.Fatalf("class=%v, want cancelled", v.FailureClass)
	}
	if v.Retryable {
		t.Fatal("cancelled must not be retryable")
	}
}

// retryable 只给可重试子类：build_infra_failed 非传输类不得重试，transient 才重试。
func TestBuildInfraRetryableOnlyForTransient(t *testing.T) {
	fx := newRunFx(t)
	fx.d.BuildFn = func(context.Context) (string, error) {
		return "", fmt.Errorf("%w: env fingerprint", buildbackend.ErrBuildInfra)
	}
	v, _ := Run(context.Background(), fx.d, fx.ci, RunOptions{})
	if v.FailureClass == nil || *v.FailureClass != verdict.FCBuildInfraFailed || v.Retryable {
		t.Fatalf("class=%v retryable=%v, want build_infra_failed not retryable", v.FailureClass, v.Retryable)
	}

	fx2 := newRunFx(t)
	fx2.d.BuildFn = func(context.Context) (string, error) {
		return "", fmt.Errorf("%w: %w: ssh", buildbackend.ErrBuildInfra, buildbackend.ErrBuildInfraTransient)
	}
	v2, _ := Run(context.Background(), fx2.d, fx2.ci, RunOptions{})
	if v2.FailureClass == nil || *v2.FailureClass != verdict.FCBuildInfraFailed || !v2.Retryable {
		t.Fatalf("class=%v retryable=%v, want retryable build_infra_failed", v2.FailureClass, v2.Retryable)
	}
}

type recJournal struct{ types []string }

func (r *recJournal) Append(_ context.Context, typ string, _ any) error {
	r.types = append(r.types, typ)
	return nil
}
func (r *recJournal) Events() ([]ledger.Event, error) { return nil, nil }
func (r *recJournal) CurrentEpoch() int               { return 1 }
func (r *recJournal) RetainUntil() time.Time          { return time.Time{} }

// ISO 删除的意图与完成事件都必须进入统一 journal（v3 即 SQLite），不能只写临时账本。
func TestISODeletedEventGoesThroughJournal(t *testing.T) {
	fx := newRunFx(t)
	j := &recJournal{}
	d := fx.d
	d.J = j
	ok, err := deleteISO(context.Background(), d, "run-iso")
	if err != nil || !ok {
		t.Fatalf("deleteISO ok=%v err=%v", ok, err)
	}
	if len(j.types) != 2 || j.types[0] != ledger.TypeISODeleteIssued || j.types[1] != ledger.TypeISODeleted {
		t.Fatalf("journal events = %v, want [iso_delete_issued iso_deleted]", j.types)
	}
}

// 缓存持久化失败：本进程内该 key 必须立刻失效（新红压过旧绿），并向调用方报错。
func TestCacheRecordFailureTaintsKey(t *testing.T) {
	c, err := OpenCache(filepath.Join(t.TempDir(), "cache.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := c.Record(CacheEntry{FullKey: "fk", RunID: "r1", TerminalAt: now, Status: "passed", Evidence: "this-run"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.Lookup("fk", time.Hour, now, true); !ok {
		t.Fatal("precondition: green entry should hit")
	}
	// 把缓存文件换成目录，让后续 append 必然失败。
	if err := os.Remove(c.path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(c.path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := c.Record(CacheEntry{FullKey: "fk", RunID: "r2", TerminalAt: now.Add(time.Minute), Status: "failed", Evidence: "this-run"}); err == nil {
		t.Fatal("want persistence error")
	}
	if _, ok := c.Lookup("fk", time.Hour, now.Add(time.Minute), true); ok {
		t.Fatal("tainted key must not hit cache")
	}
}

// 归档 verdict 必须反映 teardown 之后的最终判定，不能停在封存时的 passed 推断。
func TestArchiveVerdictReflectsTeardownFailure(t *testing.T) {
	fx := newRunFx(t)
	fx.w.DestroyErr = errors.New("qmp timeout")
	v, code := fx.run(t, RunOptions{})
	if code != 20 || v.Status != verdict.StatusFailed || v.Archive == "" {
		t.Fatalf("code=%d status=%s archive=%q", code, v.Status, v.Archive)
	}
	b, err := os.ReadFile(filepath.Join(fx.d.StateDir, filepath.FromSlash(v.Archive), "verdict.json"))
	if err != nil {
		t.Fatal(err)
	}
	var av struct {
		Status       string `json:"status"`
		FailureClass string `json:"failureClass"`
	}
	if err := json.Unmarshal(b, &av); err != nil {
		t.Fatal(err)
	}
	if av.Status != "failed" || av.FailureClass != "infra_failed" {
		t.Fatalf("archive verdict = %+v, want failed/infra_failed", av)
	}
}

// 步骤失败（超时/断言错误）也必须归档已收回的部分日志，verdict.steps[].log 不能指向 404。
func TestStepFailureKeepsPartialLogs(t *testing.T) {
	fx := newRunFx(t)
	base := fx.baseRunner
	fx.d.StepRunner = func(ctx context.Context, vmid int, st ciproj.StepSpec, w assert.Witness) (StepOutcome, error) {
		if st.ID == "selftest" {
			return StepOutcome{Stdout: []byte("partial stdout line"), AppLog: []byte("partial app line")},
				fmt.Errorf("%w: killed", ErrStepTimeout)
		}
		return base(ctx, vmid, st, w)
	}
	v, _ := fx.run(t, RunOptions{})
	if v.Archive == "" {
		t.Fatalf("archive missing (class=%v)", v.FailureClass)
	}
	b, err := os.ReadFile(filepath.Join(fx.d.StateDir, filepath.FromSlash(v.Archive), "steps", "selftest.log"))
	if err != nil {
		t.Fatalf("step log missing from archive: %v", err)
	}
	if !strings.Contains(string(b), "partial stdout line") || !strings.Contains(string(b), "partial app line") {
		t.Fatalf("step log content = %q", b)
	}
}

// 取消后终局事件仍必须落库：database/sql 对已取消 ctx 立即返回 ctx.Err()，
// ev() 若沿用被取消的 ctx，verdict_final 写入失败会把 cancelled 降级成 internal/50。
func TestCancelPersistsVerdictWithStoreJournal(t *testing.T) {
	fx := newRunFx(t)
	st, err := store.Open(filepath.Join(t.TempDir(), "ci.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	fx.d.J = journal.NewStore(st, fx.d.RunID, 1, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	base := fx.d.StepRunner
	fx.d.StepRunner = func(c context.Context, vmid int, spec ciproj.StepSpec, wt assert.Witness) (StepOutcome, error) {
		if spec.ID == "mutex" {
			cancel()
			return StepOutcome{}, context.Canceled
		}
		return base(c, vmid, spec, wt)
	}
	v, code := Run(ctx, fx.d, fx.ci, RunOptions{})
	if v.FailureClass == nil || *v.FailureClass != verdict.FCCancelled {
		t.Fatalf("class = %v, want cancelled (verdict_final must persist after ctx cancel)", v.FailureClass)
	}
	if code != 130 {
		t.Fatalf("code = %d, want 130", code)
	}
	evs, err := st.Events(context.Background(), fx.d.RunID, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range evs {
		if e.Type == ledger.TypeVerdictFinal {
			found = true
		}
	}
	if !found {
		t.Fatalf("store journal has no %s event (got %d events)", ledger.TypeVerdictFinal, len(evs))
	}
}

// R3-2：taint 必须落盘。只在内存里记账的话，进程重启后 OpenCache 重读文件只看到那条
// 旧绿，一次没写进去的真实失败就被短路成 no_change —— 等于把红洗成绿，破「旧绿不得覆盖
// 新红」（spec 的缓存裁决不变量）。
func TestCacheTaintSurvivesReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache.jsonl")
	c, err := OpenCache(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := c.Record(CacheEntry{FullKey: "fk", RunID: "r1", TerminalAt: now, Status: "passed", Evidence: "this-run"}); err != nil {
		t.Fatal(err)
	}
	// 让后续 append 失败（文件只读），但旧内容仍可读：这正是「盘上留着旧绿、新红写不进」的形态。
	if err := os.Chmod(path, 0o400); err != nil {
		t.Fatal(err)
	}
	if err := c.Record(CacheEntry{FullKey: "fk", RunID: "r2", TerminalAt: now.Add(time.Minute), Status: "failed", Evidence: "this-run"}); err == nil {
		t.Fatal("want persistence error")
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenCache(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := reopened.Lookup("fk", time.Hour, now.Add(time.Minute), true); ok {
		t.Fatal("taint lost after reopen：未落盘的失败被旧绿短路成 no_change")
	}
	// 同 key 之后成功写入更新的记录，必须解除 taint（一次磁盘抖动不能永久毒化这个键）。
	if err := reopened.Record(CacheEntry{FullKey: "fk", RunID: "r3", TerminalAt: now.Add(2 * time.Minute), Status: "passed", Evidence: "this-run"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := reopened.Lookup("fk", 3*time.Hour, now.Add(2*time.Minute), true); !ok {
		t.Fatal("a fresh green record must clear the taint")
	}
}
