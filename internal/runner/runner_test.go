package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/assert"
	"github.com/MisonL/pve-ci/internal/buildbackend"
	"github.com/MisonL/pve-ci/internal/ciproj"
	"github.com/MisonL/pve-ci/internal/config"
	"github.com/MisonL/pve-ci/internal/pipeline"
	"github.com/MisonL/pve-ci/internal/pvetransport"
	"github.com/MisonL/pve-ci/internal/verdict"
)

func TestRunnerConfigInvalidDoesNotTouchInfra(t *testing.T) {
	r := New(Deps{Emit: io.Discard})
	res, err := r.Run(context.Background(), Request{RunID: "20261216T010203-demo-abcd", CIConfig: []byte(`{"schemaVersion":1}`)})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if res.Verdict.FailureClass == nil || *res.Verdict.FailureClass != verdict.FCConfigInvalid {
		t.Fatalf("class = %v", res.Verdict.FailureClass)
	}
}

// ci.json 的 project 必须与 run 所属项目一致：不一致时归档会写进别的项目的归档树
// （跨项目证据注入），必须在配置期就归类 config_invalid、不进任何 VM 流程。
func TestRunnerRejectsProjectMismatch(t *testing.T) {
	const mismatch = `{
  "schemaVersion": 2,
  "project": "other-project",
  "repoDir": "/r",
  "source": { "requireClean": false, "allowedDirty": [] },
  "build": [], "buildGuards": [], "stage": [],
  "vm": { "template": 899, "clone": "linked", "network": "default-dhcp", "cpu": 1, "memoryMiB": 1024,
          "startupTimeout": "8m", "stabilityWindow": "60s", "vmAgeDeadline": "90m" },
  "policy": { "maxParallel": 1, "keepOnFailure": false,
              "failureRetain": { "workWindow": "08:00-22:00", "workRetain": "60m", "idleRetain": "30m" },
              "retainHardTtl": "2h", "runDeadline": "130m", "artifactsDir": "x",
              "reuse": { "resultCache": true, "maxCacheAgeHours": 72, "warmSpare": 1, "spareMaxAgeHours": 24 } },
  "steps": []
}`
	r := New(Deps{Emit: io.Discard})
	res, err := r.Run(context.Background(), Request{RunID: "20261216T010203-demo-abcd", Project: "demo", CIConfig: []byte(mismatch)})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if res.Verdict.FailureClass == nil || *res.Verdict.FailureClass != verdict.FCConfigInvalid {
		t.Fatalf("class = %v, want config_invalid", res.Verdict.FailureClass)
	}
	// 错误文本必须点名两个项目名：只判 failureClass 时，消息写错项目名也看不出来。
	if res.Verdict.ErrorKind == nil ||
		!strings.Contains(*res.Verdict.ErrorKind, `"other-project"`) ||
		!strings.Contains(*res.Verdict.ErrorKind, `"demo"`) {
		t.Fatalf("errorKind = %v, want both project names in mismatch detail", res.Verdict.ErrorKind)
	}
}

// 一期强制 WarmSpare=0：ci.json 里写了也不生效（无 spare 池，冷启动可预测）。
func TestPhase1ForcesNoWarmSpare(t *testing.T) {
	ci := &ciproj.Project{}
	ci.Policy.Reuse.WarmSpare = 3
	applyPhase1Policy(ci)
	if ci.Policy.Reuse.WarmSpare != 0 {
		t.Fatalf("warmSpare = %d, want 0", ci.Policy.Reuse.WarmSpare)
	}
}

// 身份摘要必须用服务端记录的快照内容 sha（与 pre_key 同源），不能重算 tar 的 sha。
func TestIdentityUsesProvidedContentSHA(t *testing.T) {
	tr := pvetransport.NewFake().
		On("QmConfig", []byte("name: tpl\n"), nil).
		On("PveshGet", []byte(`{"pveversion":"9.3.1"}`), nil)
	cfg := &config.Config{}
	cfg.VMID.Template = 899
	r := New(Deps{T: tr, Cfg: cfg})
	// SourceTar 故意指向不存在的文件：给了 ContentSHA 就不该去读 tar。
	in, err := r.identityInputs(context.Background(), nil, Request{
		RunID: "20261216T010101-demo-abcd", ContentSHA: "content-sha-abc",
		SourceTar: filepath.Join(t.TempDir(), "missing.tar"),
	})
	if err != nil {
		t.Fatalf("identity: %v", err)
	}
	if in.WorktreeSnapshot != "content-sha-abc" {
		t.Fatalf("snapshot = %q, want server content sha", in.WorktreeSnapshot)
	}
}

// run 账本是临时物：cleanup 之后文件必须消失，不能落在状态卷里越积越多。
func TestTempLedgerCleanupRemovesFile(t *testing.T) {
	l, cleanup, err := openTempLedger("20261216T010101-demo-abcd", clockFn(func() time.Time { return time.Unix(1781000000, 0) }))
	if err != nil {
		t.Fatal(err)
	}
	if l == nil {
		t.Fatal("ledger nil")
	}
	pattern := filepath.Join(os.TempDir(), "pve-ci-run-*", "runner-20261216T010101-demo-abcd.jsonl")
	before, err := filepath.Glob(pattern)
	if err != nil || len(before) == 0 {
		t.Fatalf("ledger file not created: %v %v", before, err)
	}
	cleanup()
	after, err := filepath.Glob(pattern)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range after {
		if strings.HasSuffix(m, "runner-20261216T010101-demo-abcd.jsonl") {
			t.Fatalf("ledger left behind: %s", m)
		}
	}
}

// 每轮 nonce 必须唯一（server 路径此前固定 nonce-unset，取证绑定失效）。
func TestRandomNonceUnique(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 100; i++ {
		n := randomNonce()
		if len(n) != 32 {
			t.Fatalf("nonce %q length = %d, want 32 hex", n, len(n))
		}
		if seen[n] {
			t.Fatalf("duplicate nonce %q", n)
		}
		seen[n] = true
	}
}

// buildGuards 必须在 server 构建路径执行：产物根与源码根都要能求值，失败必须报错。
func TestBuildGuardsRunAgainstProductsAndSource(t *testing.T) {
	products := t.TempDir()
	if err := os.MkdirAll(filepath.Join(products, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(products, "bin", "x.bin"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("same"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "b.txt"), []byte("same"), 0o600); err != nil {
		t.Fatal(err)
	}
	ci := &ciproj.Project{BuildGuards: []assert.GuardSpec{
		{Type: "filesExist", Paths: []string{"bin/x.bin"}},
		{Type: "textEqualAcross", Root: "source", A: assert.TextRef{File: "a.txt", Regex: "(?s)(.*)"}, B: assert.TextRef{File: "b.txt", Regex: "(?s)(.*)"}},
	}}
	if err := checkBuildGuards(ci, products, src); err != nil {
		t.Fatalf("guards: %v", err)
	}
	// 默认根是产物树：产物里没有、只有源码里有的文件不能把守卫放绿。
	onlyInSource := &ciproj.Project{BuildGuards: []assert.GuardSpec{
		{Type: "filesExist", Paths: []string{"a.txt"}},
	}}
	if err := checkBuildGuards(onlyInSource, products, src); err == nil {
		t.Fatal("default guard root must be the products tree, not the source snapshot")
	}
	// 显式 source 根才允许读源码快照；未知根直接报错。
	if err := checkBuildGuards(&ciproj.Project{BuildGuards: []assert.GuardSpec{
		{Type: "filesExist", Root: "source", Paths: []string{"a.txt"}},
	}}, products, src); err != nil {
		t.Fatalf("source-rooted guard: %v", err)
	}
	if err := checkBuildGuards(&ciproj.Project{BuildGuards: []assert.GuardSpec{
		{Type: "filesExist", Root: "elsewhere", Paths: []string{"bin/x.bin"}},
	}}, products, src); err == nil {
		t.Fatal("unknown guard root must fail closed")
	}
	bad := &ciproj.Project{BuildGuards: []assert.GuardSpec{{Type: "filesExist", Paths: []string{"bin/missing.exe"}}}}
	if err := checkBuildGuards(bad, products, src); err == nil {
		t.Fatal("missing product must fail the guard check")
	}
}

// 传输层错误文本里恰好带 "timeout"（如 SSH i/o timeout）绝不能被当成步骤超时：
// 步骤超时只认 qga 超时哨兵（errors.Is），子串匹配会把它误判成 test_timeout。
func TestGuestStepTransportTimeoutIsNotStepTimeout(t *testing.T) {
	f := pvetransport.NewFake().
		On("GuestExecAsync", nil, errors.New("ssh: dial tcp 192.0.2.251:22: i/o timeout")).
		On("FileReadAll", nil, errors.New("guest file missing"))
	st := ciproj.StepSpec{ID: "s1", Run: ciproj.RunSpec{Shell: "cmd", Command: "whoami"}, TimeoutStr: "1m"}
	_, err := RunGuestStep(context.Background(), f, 912, st, assert.Witness{Nonce: "n"})
	if err == nil {
		t.Fatal("expected transport error")
	}
	if errors.Is(err, pipeline.ErrStepTimeout) {
		t.Fatalf("transport i/o timeout must not map to step timeout: %v", err)
	}
}

// EnvFingerprint 的 CPUModel / VMConfigSHA 必须有真实来源，不能恒为空串。
func TestIdentityInputsPopulateCPUModelAndVMConfig(t *testing.T) {
	tr := pvetransport.NewFake().
		On("QmConfig", []byte("name: tpl\n"), nil).
		On("PveshGet", []byte(`{"pveversion":"pve-manager/8.2.7/test","cpuinfo":{"model":"Example CPU Model"}}`), nil)
	cfg := &config.Config{}
	cfg.VMID.Template = 899
	r := New(Deps{T: tr, Cfg: cfg})
	ci := &ciproj.Project{VM: ciproj.VMSpec{CPU: 2, MemoryMiB: 2048}}
	in, err := r.identityInputs(context.Background(), ci, Request{RunID: "r1", ContentSHA: "src1"})
	if err != nil {
		t.Fatal(err)
	}
	if in.CPUModel != "Example CPU Model" {
		t.Fatalf("CPUModel = %q", in.CPUModel)
	}
	if len(in.VMConfigSHA) != 64 {
		t.Fatalf("VMConfigSHA = %q, want sha256 hex", in.VMConfigSHA)
	}
	if pipeline.EnvFingerprint(in) == pipeline.EnvFingerprint(pipeline.IdentityInputs{
		TemplateDigest: in.TemplateDigest, PVEVersion: in.PVEVersion, MachineType: in.MachineType,
	}) {
		t.Fatal("env fingerprint must change with CPU model / VM config")
	}
}

// 构建后端返回的临时目录根（manifest/build.log 所在）必须整个删掉，不是只删 ProductsDir。
func TestBuildCleanupPathPrefersRootDir(t *testing.T) {
	if got := buildCleanupPath(buildbackend.Result{RootDir: "/tmp/r", ProductsDir: "/tmp/r/products"}); got != "/tmp/r" {
		t.Fatalf("cleanup path = %q, want RootDir", got)
	}
	if got := buildCleanupPath(buildbackend.Result{ProductsDir: "/tmp/p"}); got != "/tmp/p" {
		t.Fatalf("fallback cleanup path = %q, want ProductsDir", got)
	}
}

type fingerprintFailBackend struct{}

func (fingerprintFailBackend) Name() string { return "fake" }
func (fingerprintFailBackend) Build(context.Context, buildbackend.Request) (buildbackend.Result, error) {
	return buildbackend.Result{}, nil
}
func (fingerprintFailBackend) EnvFingerprint(context.Context) (string, error) {
	return "", fmt.Errorf("%w: build host down", buildbackend.ErrBuildInfra)
}

// 构建机探测失败此前被吞掉：buildEnv 落空串进 fullKey/identity/账本，缓存键失去工具链
// 维度，换了工具链也会命中旧结论。错误必须原样上抛，由 pipeline 归到 infra。
func TestIdentityInputsPropagatesEnvFingerprintError(t *testing.T) {
	tr := pvetransport.NewFake().
		On("QmConfig", []byte("name: tpl\n"), nil).
		On("PveshGet", []byte(`{"pveversion":"pve-manager/8.2.7/test","cpuinfo":{"model":"M"}}`), nil)
	cfg := &config.Config{}
	cfg.VMID.Template = 899
	r := New(Deps{T: tr, Cfg: cfg, Backend: fingerprintFailBackend{}})
	_, err := r.identityInputs(context.Background(), &ciproj.Project{}, Request{RunID: "r1", ContentSHA: "src1"})
	if !errors.Is(err, buildbackend.ErrBuildInfra) {
		t.Fatalf("err = %v, want the backend infra error to reach the caller", err)
	}
	if !strings.Contains(err.Error(), "build env fingerprint") {
		t.Fatalf("err = %v, want the failing step named", err)
	}
}

// runner 必须把 ci.json 的构建预算与身份阶段已探到的指纹带给后端。
func TestBuildRequestCarriesBudgetAndFingerprint(t *testing.T) {
	ci := &ciproj.Project{Build: []ciproj.BuildSpec{
		{ID: "compile", Cmd: "go build", TimeoutStr: "10m"},
		{ID: "package", Cmd: "go vet", TimeoutStr: "5m"},
		{ID: "none", Cmd: "echo"},
	}}
	got := buildRequest(Request{RunID: "r1", Project: "p", SourceTar: "/tmp/s.tar", CIConfig: []byte("{}")},
		ci, pipeline.IdentityInputs{BuildEnvSHA: strings.Repeat("a", 64)})
	if got.Timeout != 15*time.Minute {
		t.Fatalf("Timeout = %v, want the sum of declared step budgets", got.Timeout)
	}
	if got.EnvFingerprint != strings.Repeat("a", 64) {
		t.Fatalf("EnvFingerprint = %q, want the probe result from the identity stage", got.EnvFingerprint)
	}
	if got.RunID != "r1" || got.SourceTar != "/tmp/s.tar" {
		t.Fatalf("request = %+v", got)
	}
	if buildBudget(nil) != 0 {
		t.Fatal("no ci.json must mean no budget, not a made-up one")
	}
}

// R2-PIPE-12：节点状态解析失败此前被 _ = json.Unmarshal 吞掉，PVEVersion 空串进身份键；
// 本地 run 路径是严格解析的，两条路径的 EnvFingerprint 键强度必须一致。
func TestIdentityInputsRejectsBadNodeStatus(t *testing.T) {
	for _, nodeOut := range []string{`not-json`, `{"cpuinfo":{"model":"x"}}`} {
		tr := pvetransport.NewFake().
			On("QmConfig", []byte("name: tpl\n"), nil).
			On("PveshGet", []byte(nodeOut), nil)
		cfg := &config.Config{}
		cfg.VMID.Template = 899
		r := New(Deps{T: tr, Cfg: cfg})
		_, err := r.identityInputs(context.Background(), nil, Request{RunID: "r1", ContentSHA: "src1"})
		if err == nil {
			t.Fatalf("node status %q must be rejected", nodeOut)
		}
	}
}

// ContentSHA 为空时此前回退到对 tar 字节做 sha：和 pre_key 同源的 ContentSHA 不是同一个东西，
// 而且 3 个调用方都必然给出该值——死路径上的静默 fallback 必须改成明确报错。
func TestIdentityRejectsMissingContentSHA(t *testing.T) {
	tr := pvetransport.NewFake().
		On("QmConfig", []byte("name: tpl\n"), nil).
		On("PveshGet", []byte(`{"pveversion":"9.3.1"}`), nil)
	cfg := &config.Config{}
	cfg.VMID.Template = 899
	r := New(Deps{T: tr, Cfg: cfg})
	_, err := r.identityInputs(context.Background(), nil, Request{
		RunID:     "20261216T010101-demo-abcd",
		SourceTar: filepath.Join(t.TempDir(), "exists.tar"),
	})
	if err == nil || !strings.Contains(err.Error(), "content sha") {
		t.Fatalf("err = %v, want content sha required error", err)
	}
}
