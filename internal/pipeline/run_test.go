package pipeline

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/MisonL/pve-ci/internal/archive"
	"github.com/MisonL/pve-ci/internal/assert"
	"github.com/MisonL/pve-ci/internal/buildbackend"
	"github.com/MisonL/pve-ci/internal/ciproj"
	"github.com/MisonL/pve-ci/internal/config"
	"github.com/MisonL/pve-ci/internal/ledger"
	"github.com/MisonL/pve-ci/internal/pvetransport"
	"github.com/MisonL/pve-ci/internal/secrets"
	"github.com/MisonL/pve-ci/internal/staging"
	"github.com/MisonL/pve-ci/internal/verdict"
)

// ---------- FakeWorld：PVE + guest 的最小状态机 ----------

type fwVM struct {
	status      string
	protection  int
	desc        string
	scsi        string
	lock        string
	pendingScsi bool
}

type FakeWorld struct {
	Calls     []string
	VMs       map[int]*fwVM
	Digests   map[int]string
	Storage   map[string]bool
	StageExit int
	// StageExitQueue 按调用次序给出 stage-verify 的退出码（用尽后回落到 StageExit）：
	// 需要「第一轮失败、第二轮走通」这种只有瞬时失败才会出现的覆盖问题才用得上。
	StageExitQueue   []int
	PreExit          int
	PrechecksJSON    string
	PrechecksReadErr error
	ExposedProbeOut  string
	PendingScsi      bool
	PendingScsiPolls int
	PendingScsiStuck bool
	KeepResidue      bool
	WaterPct         string
	DestroyErr       error
	// DestroyErrQueue 按调用次序注入失败（用掉即止）：只有恒定失败时最后一轮 teardown
	// 也会失败，掩盖「中间某轮漏清、后一轮成功」这类被覆盖的问题。
	DestroyErrQueue []error
	PveshErr        error
	ConfigErr       map[int]error
	PingFail        bool
	// PingFailOnce 只让第一次 ping 失败：用于「第一轮漏清、第二轮走通」这类
	// 多轮场景（恒定失败时第二轮根本起不来，覆盖不到证据合并的问题）。
	PingFailOnce   bool
	pingsDone      int
	ISOSha         string
	ISODeleteStuck bool
	LastCloneDesc  string
	LastCloneVMID  int
	MirrorPayload  string
	Clones         []string
	IPTmpRemoved   bool
	DestroyCtxErr  string
	TaskStatusJSON string
}

func NewFakeWorld() *FakeWorld {
	return &FakeWorld{VMs: map[int]*fwVM{}, Digests: map[int]string{}, Storage: map[string]bool{}, ISOSha: strings.Repeat("ab", 32)}
}

func (w *FakeWorld) rec(s string) { w.Calls = append(w.Calls, s) }

func (w *FakeWorld) pingFails() bool {
	if w.PingFail {
		return true
	}
	if w.PingFailOnce {
		w.pingsDone++
		return w.pingsDone == 1
	}
	return false
}
func (w *FakeWorld) index(s string) int {
	for i, c := range w.Calls {
		if c == s {
			return i
		}
	}
	return -1
}

func (w *FakeWorld) QmList(context.Context) ([]pvetransport.VMRow, error) {
	var rows []pvetransport.VMRow
	for id, vm := range w.VMs {
		rows = append(rows, pvetransport.VMRow{VMID: id, Status: vm.status})
	}
	return rows, nil
}

func (w *FakeWorld) QmClone(_ context.Context, p pvetransport.CloneParams) (pvetransport.TaskUPID, error) {
	w.rec("clone")
	w.Clones = append(w.Clones, p.Name)
	if w.LastCloneDesc == "" {
		w.LastCloneDesc = p.Description
		w.LastCloneVMID = p.VMID
	}
	w.VMs[p.VMID] = &fwVM{status: "stopped", protection: 1, desc: p.Description}
	for i := 0; i <= 2; i++ {
		w.Storage[fmt.Sprintf("local-lvm:vm-%d-disk-%d", p.VMID, i)] = true
	}
	return "UPID:pve-node-1:1:2:3:qmclone:912:root@pam:", nil
}

func (w *FakeWorld) QmSet(_ context.Context, p pvetransport.SetParams) error {
	vm := w.VMs[p.VMID]
	if vm == nil {
		return fmt.Errorf("no vm %d", p.VMID)
	}
	if p.Protection != nil {
		w.rec("set-protection")
		vm.protection = *p.Protection
	}
	if p.SCSIISO != nil {
		w.rec("set-scsi")
		if vm.status == "running" {
			// 真机实测：对运行中的 guest 热插 scsi1 会落到第二个 VirtIO SCSI 控制器并报 Code 12
			return fmt.Errorf("scsi1 must be attached while stopped: hot-add leaves it pending")
		}
		vm.scsi = *p.SCSIISO
		vm.pendingScsi = true
	}
	if p.Digest != nil {
		w.rec("spare-consume")
		if *p.Digest != w.Digests[p.VMID] {
			return fmt.Errorf("wrong property value for 'digest' (digest mismatch)")
		}
	}
	if p.Description != nil {
		vm.desc = *p.Description
	}
	w.Digests[p.VMID] = fmt.Sprintf("dig-%d", len(w.Calls))
	return nil
}

func (w *FakeWorld) QmStart(_ context.Context, vmid int) (pvetransport.TaskUPID, error) {
	w.rec("start")
	w.VMs[vmid].status = "running"
	return "UPID:pve-node-1:1:2:3:qmstart:912:root@pam:", nil
}

func (w *FakeWorld) QmShutdown(_ context.Context, vmid, _ int, _ bool) (pvetransport.TaskUPID, error) {
	w.rec("shutdown")
	if vm := w.VMs[vmid]; vm != nil {
		vm.status = "stopped"
	}
	return "UPID:pve-node-1:1:2:3:qmshutdown:912:root@pam:", nil
}

func (w *FakeWorld) QmStop(_ context.Context, vmid int) (pvetransport.TaskUPID, error) {
	w.rec("stop")
	if vm := w.VMs[vmid]; vm != nil {
		vm.status = "stopped"
	}
	return "UPID:pve-node-1:1:2:3:qmstop:912:root@pam:", nil
}

func (w *FakeWorld) QmDestroy(ctx context.Context, p pvetransport.QmDestroyParams) (pvetransport.TaskUPID, error) {
	w.rec("destroy")
	if ctx.Err() != nil {
		w.DestroyCtxErr = ctx.Err().Error()
	}
	if len(w.DestroyErrQueue) > 0 {
		qerr := w.DestroyErrQueue[0]
		w.DestroyErrQueue = w.DestroyErrQueue[1:]
		if qerr != nil {
			return "", qerr
		}
	} else if w.DestroyErr != nil {
		return "", w.DestroyErr
	}
	vm := w.VMs[p.VMID]
	if vm == nil {
		return "", fmt.Errorf("no vm")
	}
	if vm.status == "running" {
		// 真机：qm destroy 拒绝运行中的 VM
		return "", fmt.Errorf("VM %d is running - destroy failed", p.VMID)
	}
	if vm.protection == 1 {
		return "", fmt.Errorf("vm is protected")
	}
	if !w.KeepResidue {
		for i := 0; i <= 2; i++ {
			delete(w.Storage, fmt.Sprintf("local-lvm:vm-%d-disk-%d", p.VMID, i))
		}
	}
	delete(w.VMs, p.VMID)
	return "UPID:pve-node-1:1:2:3:qmdestroy:912:root@pam:", nil
}

func (w *FakeWorld) QmUnlock(context.Context, int, *pvetransport.TaskSettled) error { return nil }

func (w *FakeWorld) QmConfig(_ context.Context, vmid int) ([]byte, error) {
	if err := w.ConfigErr[vmid]; err != nil {
		return nil, err
	}
	vm := w.VMs[vmid]
	if vm == nil {
		return nil, fmt.Errorf("configuration file does not exist")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "description: %s\n", vm.desc)
	fmt.Fprintf(&b, "protection: %d\n", vm.protection)
	b.WriteString("boot: order=sata0\n")
	for i := 0; i <= 2; i++ {
		fmt.Fprintf(&b, "disk%d: local-lvm:vm-%d-disk-%d,size=1G\n", i, vmid, i)
	}
	if vm.lock != "" {
		fmt.Fprintf(&b, "lock: %s\n", vm.lock)
	}
	return []byte(b.String()), nil
}

func (w *FakeWorld) QmStatus(_ context.Context, vmid int) ([]byte, error) {
	vm := w.VMs[vmid]
	if vm == nil {
		return nil, fmt.Errorf("no vm")
	}
	return []byte("status: " + vm.status + "\n"), nil
}

func (w *FakeWorld) QmPending(_ context.Context, vmid int) ([]byte, error) {
	// 与 PVE 9 同形：`cur <key>:` 是当前生效配置，`new <key>:` 才是待应用变更。
	// PendingScsiStuck：开机后仍挂着（模拟配置没生效）；PendingScsiPolls：开机后需要几轮才清掉
	var sb strings.Builder
	vm := w.VMs[vmid]
	if vm != nil && vm.scsi != "" {
		sb.WriteString("cur scsi1: " + vm.scsi + "\n")
	}
	pending := w.PendingScsi || w.PendingScsiStuck
	if vm != nil && vm.pendingScsi && !pending {
		if w.PendingScsiPolls > 0 {
			w.PendingScsiPolls--
			pending = true
		} else {
			vm.pendingScsi = false
		}
	}
	if pending && vm != nil && vm.scsi != "" {
		sb.WriteString("new scsi1: " + vm.scsi + "\n")
	}
	return []byte(sb.String()), nil
}

func (w *FakeWorld) QmListSnapshot(context.Context, int) ([]byte, error) { return nil, nil }

func decodeB64Arg(s string) string {
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return ""
	}
	var r []rune
	for i := 0; i+1 < len(raw); i += 2 {
		r = append(r, rune(raw[i])|rune(raw[i+1])<<8)
	}
	return string(r)
}

func (w *FakeWorld) GuestExecSync(_ context.Context, vmid, _ int, argv []string) (pvetransport.ExecResult, error) {
	last := argv[len(argv)-1]
	if argv[0] == "taskkill" {
		return pvetransport.ExecResult{Exited: true, ExitCode: 0}, nil
	}
	script := decodeB64Arg(last)
	switch {
	case strings.Contains(script, "MachineGuid"):
		return pvetransport.ExecResult{Exited: true, ExitCode: 0, OutData: []byte("GUID=G-1 BOOT=B-2026")}, nil
	case strings.Contains(script, "stage-verify"):
		w.rec("stage-verify")
		code := w.StageExit
		if len(w.StageExitQueue) > 0 {
			code = w.StageExitQueue[0]
			w.StageExitQueue = w.StageExitQueue[1:]
		}
		return pvetransport.ExecResult{Exited: true, ExitCode: code}, nil
	case strings.Contains(script, "pre-checks"):
		w.rec("pre-checks")
		return pvetransport.ExecResult{Exited: true, ExitCode: w.PreExit, OutData: []byte(w.PrechecksJSON)}, nil
	}
	return pvetransport.ExecResult{Exited: true, ExitCode: 0}, nil
}

func (w *FakeWorld) GuestExecAsync(context.Context, int, []string) (int, error) {
	return 1, nil
}

func (w *FakeWorld) ExecStatus(context.Context, int, int) (pvetransport.ExecResult, error) {
	return pvetransport.ExecResult{Exited: true, ExitCode: 0}, nil
}

func (w *FakeWorld) GuestCmd(_ context.Context, _ int, cmd string) ([]byte, error) {
	if w.PingFail && cmd == "ping" {
		return nil, fmt.Errorf("qga not ready")
	}
	return []byte(`{"return": {"name": "x", "interfaces": [{"hardware-address": "52:54:00:aa:bb:cc"}]}}`), nil
}

func (w *FakeWorld) FileRead(_ context.Context, _ int, p string, _, _ int64) (pvetransport.FileReadResult, error) {
	if strings.Contains(p, "prechecks.json") && w.PrechecksJSON != "" {
		return pvetransport.FileReadResult{Data: []byte(w.PrechecksJSON)}, nil
	}
	return pvetransport.FileReadResult{Data: []byte(`{"ok": true, "ip": "127.0.0.1"}`)}, nil
}

func (w *FakeWorld) FileReadAll(_ context.Context, _ int, p string) ([]byte, error) {
	if strings.Contains(p, "prechecks.json") {
		if w.PrechecksReadErr != nil {
			return nil, w.PrechecksReadErr
		}
		if w.PrechecksJSON != "" {
			return []byte(w.PrechecksJSON), nil
		}
	}
	return []byte(`{"ok": true, "ip": "127.0.0.1"}`), nil
}

func (w *FakeWorld) PveshGet(_ context.Context, p pvetransport.PveshPath) ([]byte, error) {
	switch p.Kind {
	case pvetransport.PStorageContent:
		if w.PveshErr != nil {
			return nil, w.PveshErr
		}
		var b strings.Builder
		b.WriteString("[")
		first := true
		for v := range w.Storage {
			if !first {
				b.WriteString(",")
			}
			first = false
			fmt.Fprintf(&b, `{"volid":%q}`, v)
		}
		b.WriteString("]")
		return []byte(b.String()), nil
	case pvetransport.PTasksList:
		return []byte("[]"), nil
	case pvetransport.PNodeStatus:
		return []byte(`{"pveversion":"pve-manager/9.3.1/x","time":1765600000}`), nil // audit:allow
	case pvetransport.PQemuStatusCurrent:
		// PVE 9 真机：status/current 不含 digest（digest 只在 /config）
		return []byte(`{"status":"stopped","vmid":` + fmt.Sprintf("%d", p.VMID) + `}`), nil
	case pvetransport.PQemuConfig:
		return []byte(`{"digest":"` + w.Digests[p.VMID] + `"}`), nil
	}
	return []byte("{}"), nil
}

func (w *FakeWorld) ISODelete(_ context.Context, _ string) ([]byte, error) {
	w.rec("iso-delete")
	if w.ISODeleteStuck {
		return []byte("STILL_THERE\n"), nil
	}
	return []byte("GONE\n"), nil
}

func (w *FakeWorld) ThinWater(_ context.Context) ([]byte, error) {
	if w.WaterPct == "" {
		return []byte("15.08,1.06\n"), nil
	}
	return []byte(w.WaterPct + "\n"), nil
}

func (w *FakeWorld) Vgs(_ context.Context) ([]byte, error) { return []byte(""), nil }

func (w *FakeWorld) ExposureProbe(_ context.Context, _ string) ([]byte, error) {
	w.rec("exposure-probe")
	return []byte(w.ExposedProbeOut), nil
}

func (w *FakeWorld) ISOPath(_ context.Context, volid string) ([]byte, error) {
	base := volid
	if i := strings.Index(volid, ":"); i >= 0 {
		base = volid[i+1:]
	}
	name := base[strings.LastIndex(base, "/")+1:]
	return []byte("/srv/pve-data/template/iso/" + name + "\n"), nil
}

func (w *FakeWorld) Sha256(_ context.Context, _ string) ([]byte, error) {
	return []byte(w.ISOSha + "  x\n"), nil
}

func (w *FakeWorld) SSHAudit(_ context.Context, _ string) ([]byte, error) { return nil, nil }

func (w *FakeWorld) TaskStatus(_ context.Context, _ string) ([]byte, error) {
	if w.TaskStatusJSON != "" {
		return []byte(w.TaskStatusJSON), nil
	}
	return []byte(`{"status":"stopped"}`), nil
}

func (w *FakeWorld) TaskLog(_ context.Context, _ string) ([]byte, error) { return nil, nil }

func (w *FakeWorld) IsoAlloc(_ context.Context, _ string, _ int64) ([]byte, error) { return nil, nil }

func (w *FakeWorld) IsoPut(context.Context, string, string) error {
	w.rec("scp")
	return nil
}

func (w *FakeWorld) LogMirrorProbeDelete(context.Context, string) ([]byte, error) {
	return []byte("GONE\n"), nil
}

func (w *FakeWorld) HostVerb(context.Context, string, io.Reader) ([]byte, error) { return nil, nil }
func (w *FakeWorld) LogMirrorPut(_ context.Context, path string, content []byte) error {
	w.rec("mirror")
	w.MirrorPayload = string(content)
	return nil
}

func (w *FakeWorld) LogMirrorGet(context.Context, string) ([]byte, error) {
	return []byte(w.MirrorPayload), nil
}

func (w *FakeWorld) Audit() []pvetransport.AuditRecord { return nil }

var _ pvetransport.Transport = (*FakeWorld)(nil)

// ---------- 测试装置 ----------

type runFx struct {
	d          Deps
	w          *FakeWorld
	clk        *fakeClock
	out        bytes.Buffer
	errw       bytes.Buffer
	ci         *ciproj.Project
	l          *ledger.Ledger
	cachePath  string
	hmacKey    *secrets.Key
	baseRunner func(context.Context, int, ciproj.StepSpec, assert.Witness) (StepOutcome, error)
}

func (fx *runFx) artifactDir(v *verdict.Verdict) string {
	return filepath.Join(fx.d.StateDir, filepath.FromSlash(v.Archive))
}

func newRunFx(t *testing.T) *runFx { t.Helper(); return newRunFxWithCache(t, "") }

func newRunFxWithCache(t *testing.T, cachePath string) *runFx {
	t.Helper()
	l, _, clk := newLedger(t)
	clk.wall = time.Date(2026, 12, 13, 9, 30, 0, 0, time.Local) // 工作时段内
	w := NewFakeWorld()
	ci, err := ciproj.Load(filepath.Join("testdata", "ci.json"))
	if err != nil {
		t.Fatalf("load ci.json: %v", err)
	}
	if cachePath == "" {
		cachePath = filepath.Join(t.TempDir(), "cache.jsonl")
	}
	cache, err := OpenCache(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	key, err := secrets.LoadOrCreate(filepath.Join(t.TempDir(), "hmac.key"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{SSHHost: "h", SSHUser: "root", SSHPort: 8164, Node: "pve-node-1"}
	cfg.VMID.Template = 899
	cfg.VMID.CIStart = 900
	cfg.VMID.CIEnd = 999
	cfg.Storage.Thin = "local-lvm"
	cfg.Storage.ISO = "hdd"
	cfg.Thresholds.ThinWarn = 70
	cfg.Thresholds.ThinRefuse = 80
	cfg.Thresholds.ThinStop = 90
	cfg.Thresholds.MetaRefuse = 50
	fx := &runFx{w: w, clk: clk, ci: ci, l: l, cachePath: cachePath, hmacKey: key}
	fx.d = Deps{
		T: w, L: l, Cache: cache, Emit: verdict.NewEmitter(&fx.out, &fx.errw),
		Cfg: cfg, Now: clk.Now, Loc: time.Local, StateDir: t.TempDir(),
		IdentityFn: func(context.Context) (IdentityResult, error) {
			return IdentityResult{PreKey: "pk1", FullKey: "fk1", Identity: "id1", ProductsSHA: "prod1", SourceSHA: "deadbeef", TemplateDigest: "tpl-dig"}, nil
		},
		BuildFn:     func(context.Context) (string, error) { return "prod1", nil },
		RandomNonce: func() string { return "abcd" },
		RunID:       "20261213T023000-testproj-abcd",
		HMACKey:     key,
		Sleep:       func(context.Context, time.Duration) {},
		ISOBuild: func(req staging.BuildRequest) (staging.ISOInfo, error) {
			isoPath := filepath.Join(t.TempDir(), "ci-"+req.RunID+".iso")
			_ = os.WriteFile(isoPath, []byte("iso"), 0o600)
			return staging.ISOInfo{Path: isoPath, SHA256: w.ISOSha, Size: 3, TempDir: t.TempDir()}, nil
		},
	}
	fx.baseRunner = satisfySteps(t, w)
	fx.d.StepRunner = fx.baseRunner
	return fx
}

// satisfySteps 为每个 step 生成满足其 assert 的日志（见证首行 + 断言闭集命中）。
func satisfySteps(t *testing.T, w *FakeWorld) func(context.Context, int, ciproj.StepSpec, assert.Witness) (StepOutcome, error) {
	return func(_ context.Context, _ int, st ciproj.StepSpec, wt assert.Witness) (StepOutcome, error) {
		hdr := fmt.Sprintf("%s step=%s seq=1 machine=%s boot=%s\n", wt.Nonce, st.ID, wt.MachineGUID, wt.BootID)
		out := StepOutcome{ExitCode: 0, Files: map[string][]byte{}}
		if st.Assert != nil {
			a := st.Assert
			var sb, ab strings.Builder
			sb.WriteString(hdr)
			for _, s := range a.StdoutContains {
				sb.WriteString(s)
			}
			ab.WriteString(hdr)
			for _, s := range a.AppLogContains {
				ab.WriteString(s)
			}
			if len(a.AppLogContainsOneOf) > 0 {
				ab.WriteString(a.AppLogContainsOneOf[0])
			}
			if wc := a.WarningCount; wc != nil {
				for i := 0; i < wc.Max; i++ {
					switch wc.Source {
					case "stdout":
						sb.WriteString(wc.Pattern + "\n")
					default:
						ab.WriteString(wc.Pattern + "\n")
					}
				}
			}
			out.Stdout = []byte(sb.String())
			if len(ab.String()) > len(hdr) {
				out.AppLog = []byte(ab.String())
			}
			for _, f := range a.FileExists {
				out.Files[f] = []byte("x")
			}
			if a.Powershell != nil {
				out.Files["psresult:"+a.Powershell.Script] = []byte(fmt.Sprintf("%d", a.Powershell.ExpectExit))
			}
		}
		return out, nil
	}
}

func (fx *runFx) run(t *testing.T, opts RunOptions) (*verdict.Verdict, int) {
	t.Helper()
	return Run(context.Background(), fx.d, fx.ci, opts)
}

// ---------- 用例 ----------

// 契约：verdict.attestation 必须绑定本轮的证据来源——nonce/指纹之外还有
// preChecksSha（prechecks 文件内容哈希）与 hashReconcile（staging 对账已过）。
func TestVerdictAttestationBindsEvidence(t *testing.T) {
	fx := newRunFx(t)
	v, code := fx.run(t, RunOptions{})
	if code != 0 {
		t.Fatalf("code=%d status=%s", code, v.Status)
	}
	if len(v.Attestation.PreChecksSHA) != 64 {
		t.Fatalf("preChecksSha = %q, want 64 hex chars", v.Attestation.PreChecksSHA)
	}
	if !v.Attestation.HashReconcile {
		t.Fatal("attestation.hashReconcile = false, want true after staging reconcile")
	}
}

func TestHappyPathEmitsSingleFinalVerdict(t *testing.T) {
	fx := newRunFx(t)
	v, code := fx.run(t, RunOptions{})
	if code != 0 || v.Status != verdict.StatusPassed {
		t.Fatalf("code=%d status=%s checks=%+v failed=%+v errw=%s", code, v.Status, v.Checks, v.Steps, fx.errw.String())
	}
	if v.Status == verdict.StatusPassed && !(v.Checks.HashReconcile && v.Checks.PreChecks && v.Checks.Teardown) {
		t.Fatalf("四条件未齐却判绿: %+v", v.Checks)
	}
	if fx.w.index("destroy") < 0 {
		t.Fatal("happy path must destroy the VM")
	}
}

func TestLocalArtifactsCleanedWhenTeardownFails(t *testing.T) {
	fx := newRunFx(t)
	var isoPath, tmpDir string
	fx.d.ISOBuild = func(staging.BuildRequest) (staging.ISOInfo, error) {
		tmpDir = t.TempDir()
		isoPath = filepath.Join(t.TempDir(), "ci.iso")
		if err := os.WriteFile(isoPath, []byte("iso"), 0o600); err != nil {
			t.Fatal(err)
		}
		return staging.ISOInfo{Path: isoPath, SHA256: fx.w.ISOSha, Size: 3, TempDir: tmpDir}, nil
	}
	fx.w.DestroyErr = fmt.Errorf("destroy boom")
	v, _ := fx.run(t, RunOptions{})
	if v.Checks.Teardown {
		t.Fatal("fixture must fail teardown")
	}
	if _, err := os.Stat(isoPath); !os.IsNotExist(err) {
		t.Fatalf("local iso must be cleaned even when teardown fails (stat err=%v)", err)
	}
	if _, err := os.Stat(tmpDir); !os.IsNotExist(err) {
		t.Fatalf("staging temp dir must be cleaned even when teardown fails (stat err=%v)", err)
	}
}

func TestTeardownClearsInheritedProtection(t *testing.T) {
	fx := newRunFx(t)
	// 克隆会继承模板的 protection=1；prepare 在清保护位之前失败时，teardown 必须自己先解锁。
	// 克隆时 description 已写入本 run 的 HMAC 标记（teardown 的归属前提），这里按真实状态建模。
	fx.w.VMs[913] = &fwVM{status: "stopped", protection: 1,
		desc: RunMarker(fx.hmacKey, fx.d.RunID, 913, time.Now())}
	for i := 0; i <= 2; i++ {
		fx.w.Storage[fmt.Sprintf("local-lvm:vm-913-disk-%d", i)] = true
	}
	cu, err := doTeardown(context.Background(), fx.d, 913, fx.d.RunID)
	if err != nil {
		t.Fatalf("teardown must clear inherited protection before destroy: %v", err)
	}
	if !cu.Destroyed {
		t.Fatal("vm must be destroyed")
	}
	if _, still := fx.w.VMs[913]; still {
		t.Fatal("vm 913 still present in fake world")
	}
}

func TestVMPrepareFailureCarriesReason(t *testing.T) {
	fx := newRunFx(t)
	fx.w.PendingScsi = true // scsi1 挂载悬而未决 → prepare 判 infra 失败
	v, code := fx.run(t, RunOptions{})
	if code != 20 || v.Status != verdict.StatusFailed {
		t.Fatalf("code=%d status=%s", code, v.Status)
	}
	if len(v.Attempts) == 0 {
		t.Fatal("expected a failed attempt")
	}
	if !strings.Contains(v.Attempts[0].Reason, "scsi") {
		t.Fatalf("attempt reason = %q, want the underlying prepare error", v.Attempts[0].Reason)
	}
}

func TestScsi1PendingClearedAfterBootIsWaited(t *testing.T) {
	fx := newRunFx(t)
	fx.w.PendingScsiPolls = 2 // 开机后 pending 还要再过两轮才清掉
	v, code := fx.run(t, RunOptions{})
	if code != 0 || v.Status != verdict.StatusPassed {
		t.Fatalf("code=%d status=%s attempts=%+v (pending clears shortly after boot and must be waited for)", code, v.Status, v.Attempts)
	}
}

// PVE 9 的 `qm pending` 用 `cur ` / `new ` 前缀：cur 是当前生效配置，只有 new 才是待应用变更。
func TestPendingCheckerIgnoresCurrentConfig(t *testing.T) {
	cur := []byte("cur boot: order=sata0;scsi1\ncur scsi1: hdd:x.iso,media=cdrom\n")
	if pendingHas(cur, "scsi1") {
		t.Fatal("cur scsi1 is the live config, not a pending change")
	}
	newOnly := []byte("cur memory: 6144\nnew memory: 3072\n")
	if !pendingHas(newOnly, "memory") {
		t.Fatal("new memory must count as pending")
	}
	pve8 := []byte("pending scsi1: hdd:x.iso,media=cdrom\n")
	if !pendingHas(pve8, "scsi1") {
		t.Fatal("PVE 8 style 'pending <key>' must still count")
	}
	other := []byte("new memory: 3072\n")
	if pendingHas(other, "scsi1") {
		t.Fatal("unrelated pending key must not match")
	}
}

// 保现场：prepare 阶段失败也要留住 VM（不销毁、不重试），否则 keep-on-failure 名存实亡。
func TestKeepOnFailureRetainsPrepareFailure(t *testing.T) {
	fx := newRunFx(t)
	fx.w.PendingScsiStuck = true
	v, code := fx.run(t, RunOptions{KeepOnFailure: true})
	if code != 20 || v.Status != verdict.StatusFailed {
		t.Fatalf("code=%d status=%s", code, v.Status)
	}
	if len(v.Attempts) != 1 {
		t.Fatalf("attempts = %d, want 1 (no retry when keeping the VM)", len(v.Attempts))
	}
	if fx.w.index("destroy") >= 0 {
		t.Fatal("a retained failure must not destroy the VM")
	}
	if v.Cleanup.RetainUntil == nil || v.Cleanup.Destroyed {
		t.Fatalf("cleanup = %+v, want retainUntil set and not destroyed", v.Cleanup)
	}
	if _, ok := fx.w.VMs[900]; !ok {
		t.Fatal("VM must still exist for forensics")
	}
}

func TestScsi1PendingWaitWorksWithoutInjectedSleep(t *testing.T) {
	fx := newRunFx(t)
	fx.w.PendingScsiPolls = 2
	fx.d.Sleep = nil // 生产 Deps 不一定注入 Sleep
	v, code := fx.run(t, RunOptions{})
	if code != 0 || v.Status != verdict.StatusPassed {
		t.Fatalf("code=%d status=%s attempts=%+v", code, v.Status, v.Attempts)
	}
}

func TestPrechecksFailureNamesFailedCheck(t *testing.T) {
	fx := newRunFx(t)
	fx.w.PreExit = 1
	fx.w.PrechecksJSON = `{"ok":false,"checks":{"network-ready":"FAIL: ip= gw=","pfro":"ok"}}`
	v, code := fx.run(t, RunOptions{})
	if code != 20 || v.Status != verdict.StatusFailed {
		t.Fatalf("code=%d status=%s", code, v.Status)
	}
	if len(v.Attempts) == 0 || !strings.Contains(v.Attempts[0].Reason, "network-ready") {
		t.Fatalf("attempt reason = %+v, want the failing precheck name", v.Attempts)
	}
}

// 证据读不回来时，原因里要带读取错误本身，不能只剩 "guest script exit 1"。
func TestPrechecksFailureSurfacesReadError(t *testing.T) {
	fx := newRunFx(t)
	fx.w.PreExit = 1
	fx.w.PrechecksReadErr = fmt.Errorf("file-read unsupported")
	v, code := fx.run(t, RunOptions{})
	if code != 20 || v.Status != verdict.StatusFailed {
		t.Fatalf("code=%d status=%s", code, v.Status)
	}
	if len(v.Attempts) == 0 || !strings.Contains(v.Attempts[0].Reason, "file-read unsupported") {
		t.Fatalf("attempt reason = %+v, want the evidence read error", v.Attempts)
	}
}

// 证据里没有 guest ip 时不能假装“网络无入口”，必须 fail-closed。
func TestPrechecksRequiresGuestIPForExposureProbe(t *testing.T) {
	fx := newRunFx(t)
	fx.w.PrechecksJSON = `{"ok":true,"checks":{}}`
	v, code := fx.run(t, RunOptions{})
	if code != 20 || v.Status != verdict.StatusFailed {
		t.Fatalf("code=%d status=%s", code, v.Status)
	}
	if len(v.Attempts) == 0 || !strings.Contains(v.Attempts[0].Reason, "no guest ip") {
		t.Fatalf("attempt reason = %+v, want missing-ip failure", v.Attempts)
	}
}

// controller 侧能连上 guest 的 135/445/3389 说明网络侧有入口，必须失败。
func TestPrechecksFailsWhenExposedPortReachable(t *testing.T) {
	fx := newRunFx(t)
	fx.w.ExposedProbeOut = "135 OPEN\n"
	v, code := fx.run(t, RunOptions{})
	if code != 20 || v.Status != verdict.StatusFailed {
		t.Fatalf("code=%d status=%s", code, v.Status)
	}
	if len(v.Attempts) == 0 || !strings.Contains(v.Attempts[0].Reason, "135") {
		t.Fatalf("attempt reason = %+v, want the exposed port named", v.Attempts)
	}
}

// 失败步骤的日志也必须进归档：失败现场的第一手证据就是它。
func TestFailedStepStillArchived(t *testing.T) {
	fx := newRunFx(t)
	base := fx.d.StepRunner
	fx.d.StepRunner = func(ctx context.Context, vmid int, st ciproj.StepSpec, wt assert.Witness) (StepOutcome, error) {
		if st.ID == "selftest" {
			hdr := fmt.Sprintf("%s step=%s seq=1 machine=%s boot=%s\n", wt.Nonce, st.ID, wt.MachineGUID, wt.BootID)
			return StepOutcome{ExitCode: 0, Stdout: []byte(hdr + "no expected marker here")}, nil
		}
		return base(ctx, vmid, st, wt)
	}
	v, code := fx.run(t, RunOptions{})
	if code != 10 {
		t.Fatalf("code=%d, want test_failed", code)
	}
	p := filepath.Join(fx.artifactDir(v), "steps", "selftest.log")
	if b, err := os.ReadFile(p); err != nil || !strings.Contains(string(b), "no expected marker here") {
		t.Fatalf("failed step log missing from archive: err=%v", err)
	}
}

// 步骤超时：必须判 test_timeout（退出码 10、不可重试），
// 且 verdict 要带上步骤耗时与原因——否则事后只看到「failed」，看不出是超时。
func TestStepTimeoutClassifiedAsTestTimeoutWithEvidence(t *testing.T) {
	fx := newRunFx(t)
	base := fx.d.StepRunner
	fx.d.StepRunner = func(ctx context.Context, vmid int, st ciproj.StepSpec, wt assert.Witness) (StepOutcome, error) {
		if st.ID == "selftest" {
			fx.clk.wall = fx.clk.wall.Add(90 * time.Second) // 步骤确实跑满了超时窗口
			return StepOutcome{}, fmt.Errorf("%w: step selftest timed out after 1m", ErrStepTimeout)
		}
		return base(ctx, vmid, st, wt)
	}
	v, code := fx.run(t, RunOptions{})
	if code != 10 {
		t.Fatalf("code=%d, want 10 (test_timeout)", code)
	}
	if v.FailureClass == nil || *v.FailureClass != verdict.FCTestTimeout {
		t.Fatalf("failureClass=%v, want %s", v.FailureClass, verdict.FCTestTimeout)
	}
	if v.Retryable {
		t.Fatal("test_timeout must not be retryable")
	}
	if len(v.Steps) == 0 {
		t.Fatal("steps must record the failed step")
	}
	st := v.Steps[0]
	if st.State != "timeout" {
		t.Fatalf("step state=%q, want timeout", st.State)
	}
	if st.DurationMs <= 0 {
		t.Fatalf("step durationMs=%d, want >0", st.DurationMs)
	}
	if v.ErrorKind == nil || !strings.Contains(*v.ErrorKind, "timed out") {
		t.Fatalf("errorKind=%v, want the timeout reason", v.ErrorKind)
	}
}

func TestBuildFailureCarriesReason(t *testing.T) {
	fx := newRunFx(t)
	fx.d.BuildFn = func(context.Context) (string, error) {
		return "", fmt.Errorf("guards: filesExist missing bin/hang.exe")
	}
	v, code := fx.run(t, RunOptions{})
	if code != 20 || v.Status != verdict.StatusFailed {
		t.Fatalf("code=%d status=%s", code, v.Status)
	}
	if v.ErrorKind == nil || !strings.Contains(*v.ErrorKind, "bin/hang.exe") {
		t.Fatalf("errorKind=%v, want the build failure reason", v.ErrorKind)
	}
	if fx.w.index("clone") >= 0 {
		t.Fatal("a failed build must not clone a VM")
	}
}

func TestNoChangeShortCircuit(t *testing.T) {
	fx := newRunFx(t)
	// 预置缓存命中（fullKey=fk1，passed+this-run，新鲜）
	if err := fx.d.Cache.Record(CacheEntry{FullKey: "fk1", RunID: "prev", Seq: 100,
		TerminalAt: fx.clk.Now().Add(-time.Hour), Status: "passed", Evidence: "this-run"}); err != nil {
		t.Fatal(err)
	}
	v, code := fx.run(t, RunOptions{})
	if code != 5 || v.Status != verdict.StatusNoChange || v.Evidence != "cache" {
		t.Fatalf("code=%d status=%s evidence=%s", code, v.Status, v.Evidence)
	}
	if fx.w.index("clone") >= 0 {
		t.Fatal("no_change must not clone a VM")
	}
}

func TestInfraRetryBudget(t *testing.T) {
	// 预算充足 → 重试一轮（两轮都失败 → attempts=2）
	fx := newRunFx(t)
	fx.w.PingFail = true
	v, code := fx.run(t, RunOptions{})
	if code != 20 || v.Status != verdict.StatusFailed {
		t.Fatalf("code=%d status=%s", code, v.Status)
	}
	if len(v.Attempts) != 2 {
		t.Fatalf("attempts = %d, want 2 (budget allows one retry)", len(v.Attempts))
	}
	// 预算不足 → 不重试
	fx2 := newRunFx(t)
	fx2.w.PingFail = true
	base2 := fx2.clk.wall
	calls := 0
	fx2.d.Now = func() time.Time {
		calls++
		if calls > 100 { // 首轮 Bootstrap 的 ping 轮询把预算耗到 130-100=30m < 54m
			return base2.Add(100 * time.Minute)
		}
		return base2
	}
	v2, _ := fx2.run(t, RunOptions{})
	if len(v2.Attempts) != 1 {
		t.Fatalf("attempts = %d, want 1 (no budget for retry)", len(v2.Attempts))
	}
}

// 真机 drill：prepare 两轮都失败并各自销毁 VM/ISO；verdict.cleanup 必须如实反映，
// errorKind 要能看出失败点（此前恒为 destroyed=false、errorKind 为空）。
// preflight 门禁失败时，verdict.errorKind 必须说清是哪一项不合格（此前只写 "preflight"）。
func TestPreflightFailureCarriesReason(t *testing.T) {
	fx := newRunFx(t)
	fx.d.PreflightFn = func(context.Context) error {
		return fmt.Errorf("preflight not ready: thin-water: meta 1.27%% >= 1%%")
	}
	v, code := fx.run(t, RunOptions{})
	if code != 20 || v.Status != verdict.StatusFailed {
		t.Fatalf("code=%d status=%s", code, v.Status)
	}
	if v.ErrorKind == nil || !strings.Contains(*v.ErrorKind, "thin-water") {
		t.Fatalf("errorKind = %v, want the failing preflight item", v.ErrorKind)
	}
	if v.NextAction == nil || *v.NextAction != "fix-preflight:gate" {
		t.Fatalf("nextAction = %v", v.NextAction)
	}
}

func TestPrepareFailureReportsCleanupAndErrorKind(t *testing.T) {
	fx := newRunFx(t)
	fx.w.StageExit = 5
	v, code := fx.run(t, RunOptions{})
	if code != 20 || v.Status != verdict.StatusFailed {
		t.Fatalf("code=%d status=%s", code, v.Status)
	}
	if len(v.Attempts) != 2 {
		t.Fatalf("attempts = %d, want 2", len(v.Attempts))
	}
	if !v.Cleanup.Destroyed || !v.Cleanup.ISODeleted {
		t.Fatalf("cleanup = %+v, want destroyed+isoDeleted true (each attempt tore down)", v.Cleanup)
	}
	if v.ErrorKind == nil || !strings.Contains(*v.ErrorKind, "stage-verify") {
		t.Fatalf("errorKind = %v, want it to name stage-verify", v.ErrorKind)
	}
}

func TestTestFailedNeverRetried(t *testing.T) {
	fx := newRunFx(t)
	base := fx.d.StepRunner
	fx.d.StepRunner = func(ctx context.Context, vmid int, st ciproj.StepSpec, wt assert.Witness) (StepOutcome, error) {
		if st.ID == "fixture-amd64-test" {
			hdr := fmt.Sprintf("%s step=%s seq=1 machine=%s boot=%s\n", wt.Nonce, st.ID, wt.MachineGUID, wt.BootID)
			return StepOutcome{ExitCode: 1, AppLog: []byte(hdr + "[失败] 校验失败")}, nil
		}
		return base(ctx, vmid, st, wt)
	}
	v, code := fx.run(t, RunOptions{})
	if code != 10 || v.Status != verdict.StatusFailed {
		t.Fatalf("code=%d status=%s class=%v", code, v.Status, v.FailureClass)
	}
	if v.FailureClass == nil || *v.FailureClass != verdict.FCTestFailed {
		t.Fatalf("class = %v, want test_failed", v.FailureClass)
	}
	if len(v.Attempts) != 0 {
		t.Fatalf("test failures must never retry, attempts=%v", v.Attempts)
	}
}

func TestRetainWindowByLocalHour(t *testing.T) {
	caseAt := func(hour int) (*verdict.Verdict, int) {
		fx := newRunFx(t)
		fx.clk.wall = time.Date(2026, 12, 13, hour, 0, 0, 0, time.Local)
		base := fx.d.StepRunner
		fx.d.StepRunner = func(ctx context.Context, vmid int, st ciproj.StepSpec, wt assert.Witness) (StepOutcome, error) {
			if st.ID == "selftest" {
				hdr := fmt.Sprintf("%s step=%s seq=1 machine=%s boot=%s\n", wt.Nonce, st.ID, wt.MachineGUID, wt.BootID)
				return StepOutcome{ExitCode: 1, Stdout: []byte(hdr)}, nil
			}
			return base(ctx, vmid, st, wt)
		}
		return fx.run(t, RunOptions{KeepOnFailure: true})
	}
	vWork, code := caseAt(9)
	if code != 10 || vWork.Cleanup.RetainUntil == nil || vWork.Cleanup.Destroyed {
		t.Fatalf("work-hours failure: code=%d cleanup=%+v", code, vWork.Cleanup)
	}
	if d := vWork.Cleanup.RetainUntil.Sub(fxWall(9)); d != 60*time.Minute {
		t.Fatalf("work window retain = %v, want 60m", d)
	}
	vIdle, _ := caseAt(23)
	if d := vIdle.Cleanup.RetainUntil.Sub(fxWall(23)); d != 30*time.Minute {
		t.Fatalf("idle window retain = %v, want 30m", d)
	}
}

func fxWall(hour int) time.Time { return time.Date(2026, 12, 13, hour, 0, 0, 0, time.Local) }

func TestSIGINTCancelsAndTearsDown(t *testing.T) {
	fx := newRunFx(t)
	ctx, cancel := context.WithCancel(context.Background())
	base := fx.d.StepRunner
	fx.d.StepRunner = func(c context.Context, vmid int, st ciproj.StepSpec, wt assert.Witness) (StepOutcome, error) {
		if st.ID == "mutex" {
			cancel()
			return StepOutcome{}, context.Canceled
		}
		return base(c, vmid, st, wt)
	}
	v, code := Run(ctx, fx.d, fx.ci, RunOptions{})
	if v.FailureClass == nil || *v.FailureClass != verdict.FCCancelled {
		t.Fatalf("class = %v, want cancelled", v.FailureClass)
	}
	if code != 130 {
		t.Fatalf("code = %d, want 130 (SIGINT)", code)
	}
	if fx.w.index("destroy") < 0 {
		t.Fatal("cancelled run must still tear down its VM")
	}
}

func TestDestroyResidueNotGreen(t *testing.T) {
	fx := newRunFx(t)
	fx.w.KeepResidue = true
	v, code := fx.run(t, RunOptions{})
	if v.Status == verdict.StatusPassed {
		t.Fatal("residue volumes must not yield green")
	}
	if code != 20 || v.Checks.Teardown {
		t.Fatalf("code=%d teardown=%v, want 20/false", code, v.Checks.Teardown)
	}
	if fx.w.index("destroy") < 0 {
		t.Fatal("destroy attempt must still happen")
	}
}

func TestEvidenceMirrorBeforeTeardown(t *testing.T) {
	fx := newRunFx(t)
	if _, code := fx.run(t, RunOptions{}); code != 0 {
		t.Fatalf("code=%d", code)
	}
	if i, j := fx.w.index("mirror"), fx.w.index("destroy"); i < 0 || j < 0 || i > j {
		t.Fatalf("mirror(%d) must precede destroy(%d)", i, j)
	}
}

// 反例必红表（v3 §23.2 负向测试必须红的流水线级覆盖）。
func TestNegativeScenariosNeverGreen(t *testing.T) {
	cases := []struct {
		name      string
		mutate    func(fx *runFx)
		wantClass string
	}{
		{"log-success-but-exit-1", func(fx *runFx) {
			base := fx.d.StepRunner
			fx.d.StepRunner = func(ctx context.Context, vmid int, st ciproj.StepSpec, wt assert.Witness) (StepOutcome, error) {
				o, err := base(ctx, vmid, st, wt)
				if st.ID == "selftest" {
					o.ExitCode = 1 // 日志里成功字样齐全，但退出码非 0
				}
				return o, err
			}
		}, verdict.FCTestFailed},
		{"exit-0-but-marker-missing", func(fx *runFx) {
			base := fx.d.StepRunner
			fx.d.StepRunner = func(ctx context.Context, vmid int, st ciproj.StepSpec, wt assert.Witness) (StepOutcome, error) {
				o, err := base(ctx, vmid, st, wt)
				if st.ID == "fixture-amd64-test" {
					o.AppLog = bytes.ReplaceAll(o.AppLog, []byte("fixture assertion ok"), []byte("xx"))
				}
				return o, err
			}
		}, verdict.FCTestFailed},
		{"empty-log", func(fx *runFx) {
			base := fx.d.StepRunner
			fx.d.StepRunner = func(ctx context.Context, vmid int, st ciproj.StepSpec, wt assert.Witness) (StepOutcome, error) {
				o, err := base(ctx, vmid, st, wt)
				if st.ID == "selftest" {
					o.Stdout = nil
				}
				return o, err
			}
		}, verdict.FCInfraFailed},
		{"stale-nonce-log", func(fx *runFx) {
			base := fx.d.StepRunner
			fx.d.StepRunner = func(ctx context.Context, vmid int, st ciproj.StepSpec, wt assert.Witness) (StepOutcome, error) {
				o, err := base(ctx, vmid, st, wt)
				if st.ID == "mutex" {
					o.AppLog = bytes.ReplaceAll(o.AppLog, []byte(wt.Nonce), []byte("nonce-OLD"))
				}
				return o, err
			}
		}, verdict.FCAborted},
		{"stage-hash-tamper", func(fx *runFx) {
			fx.w.StageExit = 5
		}, verdict.FCInfraFailed},
		{"scsi1-pending", func(fx *runFx) {
			fx.w.PendingScsi = true
		}, verdict.FCInfraFailed},
		{"protection-not-cleared", func(fx *runFx) {
			fx.w.DestroyErr = fmt.Errorf("vm is protected")
		}, verdict.FCInfraFailed},
		{"truncated-log", func(fx *runFx) {
			base := fx.d.StepRunner
			fx.d.StepRunner = func(ctx context.Context, vmid int, st ciproj.StepSpec, wt assert.Witness) (StepOutcome, error) {
				if st.ID == "fixture-x86-test" {
					return StepOutcome{}, fmt.Errorf("truncated log: evidence_overflow")
				}
				return base(ctx, vmid, st, wt)
			}
		}, verdict.FCInfraFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx := newRunFx(t)
			tc.mutate(fx)
			v, code := fx.run(t, RunOptions{})
			if v.Status == verdict.StatusPassed {
				t.Fatalf("scenario must not be green")
			}
			if code != 10 && code != 20 {
				t.Fatalf("code=%d", code)
			}
			if v.FailureClass == nil || *v.FailureClass != tc.wantClass {
				t.Fatalf("class = %v, want %s", v.FailureClass, tc.wantClass)
			}
		})
	}
}

// 编译护栏：runFx.run 里用的 cancel 注入（SIGINT 用）
var _ = utf16.Encode

// verdict.timings 的 boot/teardown 不能恒为 0：boot 从 QmStart 到 QGA 就绪，
// teardown 从 teardown_started 到销毁证明结束。这里用每秒递增的时钟驱动，
// 断言两段都被测量（此前两个字段从未赋值）。
func TestVerdictTimingsMeasureBootAndTeardown(t *testing.T) {
	fx := newRunFx(t)
	tick := fx.clk.wall
	fx.d.Now = func() time.Time { tick = tick.Add(time.Second); return tick }
	v, code := fx.run(t, RunOptions{})
	if code != 0 || v.Status != verdict.StatusPassed {
		t.Fatalf("code=%d status=%s attempts=%+v", code, v.Status, v.Attempts)
	}
	if v.Timings.Boot <= 0 {
		t.Fatalf("boot timing = %d, want > 0", v.Timings.Boot)
	}
	if v.Timings.Teardown <= 0 {
		t.Fatalf("teardown timing = %d, want > 0", v.Timings.Teardown)
	}
	if v.Timings.Steps <= 0 {
		t.Fatalf("steps timing = %d, want > 0", v.Timings.Steps)
	}
}

type failingJournal struct{ typ string }

func (f failingJournal) Append(_ context.Context, typ string, _ any) error {
	if typ == f.typ {
		return errors.New("journal down")
	}
	return nil
}
func (f failingJournal) Events() ([]ledger.Event, error) { return nil, nil }
func (f failingJournal) CurrentEpoch() int               { return 1 }
func (f failingJournal) RetainUntil() time.Time          { return time.Time{} }

// 意图先写后执行：journal 写入失败时，对应的破坏性动词一次都不能发生。
func TestIntentFailureStopsEachDestructiveVerb(t *testing.T) {
	cases := []struct{ name, typ, verb string }{
		{"clone", "clone_started", "clone"},
		{"start", "start_issued", "start"},
		{"destroy", "destroy_issued", "destroy"},
		{"iso", "iso_delete_issued", "iso-delete"},
	}
	for _, c := range cases {
		fx := newRunFx(t)
		fx.d.J = failingJournal{typ: c.typ}
		v, _ := fx.run(t, RunOptions{})
		if fx.w.index(c.verb) >= 0 {
			t.Fatalf("%s: %s must not run after a failed intent write", c.name, c.verb)
		}
		if v.FailureClass == nil || *v.FailureClass != verdict.FCInfraFailed {
			t.Fatalf("%s: class = %v, want infra_failed", c.name, v.FailureClass)
		}
	}
}

// 两段互不跳过：destroy 失败不影响 ISO 删除；正常路径先 destroy 后 ISO。
func TestTeardownOrderAndNoSkip(t *testing.T) {
	fx := newRunFx(t)
	_, _ = fx.run(t, RunOptions{})
	seq := fx.w.Calls
	if i, j := fx.w.index("destroy"), fx.w.index("iso-delete"); i < 0 || j < 0 || i > j {
		t.Fatalf("teardown must destroy before ISO delete: %v", seq)
	}
	fx2 := newRunFx(t)
	fx2.w.DestroyErr = errors.New("busy")
	_, _ = fx2.run(t, RunOptions{})
	if fx2.w.index("iso-delete") < 0 {
		t.Fatalf("ISO delete must still run when destroy fails: %v", fx2.w.Calls)
	}
}

// 构建失败分类：编译失败 → build_failed（不重试）；构建机离线/SSH（transient）→ build_infra_failed（可重试）；都不进 VM。
func TestBuildErrorMappingAndNoSpare(t *testing.T) {
	fx := newRunFx(t)
	fx.d.BuildFn = func(context.Context) (string, error) { return "", buildbackend.ErrBuildFailed }
	v, _ := fx.run(t, RunOptions{})
	if v.FailureClass == nil || *v.FailureClass != verdict.FCBuildFailed || v.Retryable {
		t.Fatalf("build_failed: %+v retryable=%v", v.FailureClass, v.Retryable)
	}
	if fx.w.index("clone") >= 0 {
		t.Fatal("build_failed must not reach any VM")
	}
	fx2 := newRunFx(t)
	fx2.d.BuildFn = func(context.Context) (string, error) {
		return "", fmt.Errorf("%w: %w: ssh", buildbackend.ErrBuildInfra, buildbackend.ErrBuildInfraTransient)
	}
	v2, _ := fx2.run(t, RunOptions{})
	if v2.FailureClass == nil || *v2.FailureClass != verdict.FCBuildInfraFailed || !v2.Retryable {
		t.Fatalf("build_infra_failed: %+v retryable=%v", v2.FailureClass, v2.Retryable)
	}
}

// 归档写入即脱敏：guest 输出里的 token/密钥/私钥块不得以原文落盘。
func TestArchiveWrittenRedacted(t *testing.T) {
	fx := newRunFx(t)
	v := &verdict.Verdict{RunID: "20261213T023000-testproj-abcd"}
	collected := []stepEvidence{{
		id:     "s1",
		stdout: []byte("ok\nPVEAPIToken=PVE:ci@pam!t=8f3a-secret token=abc123\n"),
		appLog: []byte("-----BEGIN OPENSSH PRIVATE KEY-----\nAAAA\n-----END OPENSSH PRIVATE KEY-----\n"),
	}}
	if err := writeRunArchive(fx.d, fx.ci, v, "", collected); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(fx.d.StateDir, filepath.FromSlash(v.Archive), "steps", "s1.log"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, bad := range []string{"8f3a-secret", "abc123", "AAAA\n-----END"} {
		if strings.Contains(s, bad) {
			t.Fatalf("archive log leaked %q: %s", bad, s)
		}
	}
	for _, want := range []string{"PVEAPIToken=[REDACTED]", "[REDACTED-PRIVATE-KEY]"} {
		if !strings.Contains(s, want) {
			t.Fatalf("archive log missing %q: %s", want, s)
		}
	}
	if !archive.Sealed(filepath.Join(fx.d.StateDir, filepath.FromSlash(v.Archive))) {
		t.Fatal("archive must stay sealed (checksums over redacted content)")
	}
}

// 归档目录必须留在 StateDir 之内：writeRunArchive 是唯一写入口，即使调用方绕过
// ciproj.Parse 构造出带 ../ 的 project，也不得在状态目录外建目录或写文件。
func TestWriteRunArchiveRefusesEscapingProject(t *testing.T) {
	fx := newRunFx(t)
	base := t.TempDir()
	fx.d.StateDir = filepath.Join(base, "state")
	if err := os.MkdirAll(fx.d.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ci := *fx.ci
	ci.Project = "../escape"
	v := &verdict.Verdict{RunID: "20261213T023000-testproj-abcd"}
	if err := writeRunArchive(fx.d, &ci, v, "", nil); err == nil {
		t.Fatalf("escaping project must be refused, archive=%q", v.Archive)
	}
	if v.Archive != "" {
		t.Fatalf("refused archive must leave verdict.archive empty, got %q", v.Archive)
	}
	if _, err := os.Stat(filepath.Join(base, "escape")); !os.IsNotExist(err) {
		t.Fatalf("archive escaped state dir: %v", err)
	}
}

// 镜像出口脱敏：影子账本里的 token/私钥不得以原文上传到宿主镜像。
func TestMirrorPayloadRedacted(t *testing.T) {
	fx := newRunFx(t)
	_ = fx.d.L.Append(ledger.Event{Type: ledger.TypeUnknownOp, RunID: fx.d.RunID, OwnerEpoch: 1,
		Data: map[string]any{"err": "PVEAPIToken=PVE:ci@pam!t=deadbeef token=topsecret"}})
	mirrorEvidence(context.Background(), fx.d, fx.d.RunID)
	if strings.Contains(fx.w.MirrorPayload, "topsecret") || strings.Contains(fx.w.MirrorPayload, "deadbeef") {
		t.Fatalf("mirror payload leaked secrets: %s", fx.w.MirrorPayload)
	}
	if !strings.Contains(fx.w.MirrorPayload, "[REDACTED]") {
		t.Fatalf("mirror payload must show redaction: %s", fx.w.MirrorPayload)
	}
}

// v3：AllocVM 注入后 pipeline 不再自己扫空号（worker 是唯一分配层）。
func TestAllocVMInjectionSkipsScan(t *testing.T) {
	fx := newRunFx(t)
	calls := 0
	fx.d.AllocVM = func(context.Context) (int, error) { calls++; return 950, nil }
	v, code := fx.run(t, RunOptions{})
	if code != 0 {
		t.Fatalf("code=%d status=%s class=%v", code, v.Status, v.FailureClass)
	}
	if calls != 1 {
		t.Fatalf("AllocVM calls = %d, want 1", calls)
	}
	if fx.w.LastCloneVMID != 950 {
		t.Fatalf("clone vmid = %d, want injected 950", fx.w.LastCloneVMID)
	}
}

// 归档里的最终判定同样要脱敏：errorKind 可能带构建机/ssh 的 stderr（含内网地址）。
func TestRefreshArchiveVerdictRedactsErrorKind(t *testing.T) {
	fx := newRunFx(t)
	kind := "build: ssh: connect to host 192.0.2.88 port 8164: refused"
	v := &verdict.Verdict{RunID: "20261213T023000-testproj-abcd", ErrorKind: &kind}
	if err := writeRunArchive(fx.d, fx.ci, v, verdict.FCBuildFailed, nil); err != nil {
		t.Fatal(err)
	}
	if err := refreshArchiveVerdict(fx.d, v); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(fx.d.StateDir, filepath.FromSlash(v.Archive), "verdict.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "192.0.2.88") {
		t.Fatalf("archive verdict leaked host: %s", b)
	}
}

// 归档在 finalize 前写入：明确失败写 failed；尚不能确认的写 pending（绝不预写 passed），
// 由 refreshArchiveVerdict 在 teardown 后写最终判定。
func TestArchiveVerdictRecordsStatus(t *testing.T) {
	fx := newRunFx(t)
	checks := verdict.Checks{HashReconcile: true, PreChecks: true}
	failed := &verdict.Verdict{RunID: "20261213T023000-testproj-abcd", Checks: checks}
	if err := writeRunArchive(fx.d, fx.ci, failed, verdict.FCTestFailed, nil); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(fx.d.StateDir, filepath.FromSlash(failed.Archive), "verdict.json"))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Status       string `json:"status"`
		FailureClass string `json:"failureClass"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status != "failed" || got.FailureClass != verdict.FCTestFailed {
		t.Fatalf("failed archive verdict = %+v", got)
	}
	passed := &verdict.Verdict{RunID: "20261213T023001-testproj-abcd", Checks: checks}
	if err := writeRunArchive(fx.d, fx.ci, passed, "", nil); err != nil {
		t.Fatal(err)
	}
	b, err = os.ReadFile(filepath.Join(fx.d.StateDir, filepath.FromSlash(passed.Archive), "verdict.json"))
	if err != nil {
		t.Fatal(err)
	}
	got = struct {
		Status       string `json:"status"`
		FailureClass string `json:"failureClass"`
	}{}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status != "pending" || got.FailureClass != "" {
		t.Fatalf("pre-final archive verdict = %+v, want pending", got)
	}
}

// VM 未建成（vmid 归零）时 finalize 走不到默认 teardown 分支，本地 ISO/staging 也必须清。
func TestLocalArtifactsCleanedWhenPrepareFails(t *testing.T) {
	fx := newRunFx(t)
	var isoPath, tmpDir string
	fx.d.ISOBuild = func(staging.BuildRequest) (staging.ISOInfo, error) {
		tmpDir = t.TempDir()
		isoPath = filepath.Join(t.TempDir(), "ci.iso")
		if err := os.WriteFile(isoPath, []byte("iso"), 0o600); err != nil {
			t.Fatal(err)
		}
		return staging.ISOInfo{Path: isoPath, SHA256: fx.w.ISOSha, Size: 3, TempDir: tmpDir}, nil
	}
	fx.w.StageExit = 5
	v, code := fx.run(t, RunOptions{})
	if code != 20 || v.Status != verdict.StatusFailed {
		t.Fatalf("code=%d status=%s", code, v.Status)
	}
	if _, err := os.Stat(isoPath); !os.IsNotExist(err) {
		t.Fatalf("local iso must be cleaned after prepare failure (stat err=%v)", err)
	}
	if _, err := os.Stat(tmpDir); !os.IsNotExist(err) {
		t.Fatalf("staging temp dir must be cleaned after prepare failure (stat err=%v)", err)
	}
}

// failingWriter 模拟 stdout 写失败（管道断开、磁盘满）。
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("stdout closed") }

// 终态落账失败、终帧发送失败都是流水线内部缺陷（failureClass=internal）：
// 退出码必须是 50（cliexit 码表里 internal 的唯一归属，远端 run wait 同表），
// 且 journal 失败时 stdout 仍要发出一帧降级后的 final verdict——不能一帧都没有。
func TestInternalFailureUsesExit50AndEmitsFinalFrame(t *testing.T) {
	t.Run("journal", func(t *testing.T) {
		fx := newRunFx(t)
		fx.d.J = failingJournal{typ: "verdict_final"}
		v, code := fx.run(t, RunOptions{})
		if code != 50 {
			t.Fatalf("internal failure must exit 50 (cliexit), got %d", code)
		}
		if v == nil || v.FailureClass == nil || *v.FailureClass != verdict.FCInternal {
			t.Fatalf("verdict must be downgraded to internal: %+v", v)
		}
		frame := strings.TrimSpace(fx.out.String())
		if frame == "" || strings.Contains(frame, "\n") {
			t.Fatalf("stdout must carry exactly one final verdict frame, got %q", fx.out.String())
		}
		var back verdict.Verdict
		if err := json.Unmarshal([]byte(frame), &back); err != nil {
			t.Fatalf("final frame is not valid JSON: %v (%q)", err, frame)
		}
		if back.Status != verdict.StatusFailed || back.FailureClass == nil || *back.FailureClass != verdict.FCInternal {
			t.Fatalf("final frame must carry the downgraded verdict: %+v", back)
		}
	})
	t.Run("emit", func(t *testing.T) {
		fx := newRunFx(t)
		fx.d.Emit = verdict.NewEmitter(failingWriter{}, &fx.errw)
		_, code := fx.run(t, RunOptions{})
		if code != 50 {
			t.Fatalf("final-frame send failure must exit 50 (internal), got %d", code)
		}
	})
}

// verdict_final 写不进账本/存储就不能回报成功：终端事实缺失会让 run 永远停在非终态。
func TestVerdictFinalJournalFailureIsNotSwallowed(t *testing.T) {
	fx := newRunFx(t)
	fx.d.J = failingJournal{typ: "verdict_final"}
	v, code := fx.run(t, RunOptions{})
	if code == 0 {
		t.Fatal("verdict_final journal failure must yield a non-zero exit")
	}
	// v3 worker 只看 verdict 不看退出码：终态没落账时 verdict 本身必须是失败。
	if v == nil || v.Status != verdict.StatusFailed || v.FailureClass == nil || *v.FailureClass != verdict.FCInternal {
		t.Fatalf("verdict_final failure must downgrade verdict to failed/internal: %+v", v)
	}
	if v.Retryable {
		t.Fatal("journal failure must not be retryable")
	}
}

// 后端按 ci.json 执行不了（非法 build[].timeout 等）必须归 config_invalid：
// 既不能当编译失败（用户会去查代码），也不能当 infra（会被重试预算反复重跑）。
func TestBuildConfigInvalidClassification(t *testing.T) {
	fx := newRunFx(t)
	fx.d.BuildFn = func(context.Context) (string, error) {
		return "", fmt.Errorf("%w: build step timeout \"0s\" must be positive", buildbackend.ErrConfigInvalid)
	}
	v, code := fx.run(t, RunOptions{})
	if v.FailureClass == nil || *v.FailureClass != verdict.FCConfigInvalid {
		t.Fatalf("class = %v, want config_invalid", v.FailureClass)
	}
	if v.Retryable {
		t.Fatal("config_invalid must not be retryable")
	}
	if code != 30 {
		t.Fatalf("code = %d, want 30", code)
	}
	if fx.w.index("clone") >= 0 {
		t.Fatal("config_invalid must not reach any VM")
	}
}

func classOf(v *verdict.Verdict) string {
	if v.FailureClass == nil {
		return "<nil>"
	}
	return *v.FailureClass
}

// WRK-P2-1 的后半：工具链指纹探测失败此前被 runner 吞掉（buildEnv 落成空串进缓存键），
// 修好上抛之后它落在 identity 分支，一律归 infra_failed —— 而一期重试预算只覆盖
// build_infra_failed，构建机瞬断就此变成一次即终的失败。探测走的是 SSH 到构建机，
// 语义就是 build infra，必须按可重试类归。
func TestIdentityBuildInfraErrorIsRetryable(t *testing.T) {
	fx := newRunFx(t)
	fx.d.IdentityFn = func(context.Context) (IdentityResult, error) {
		return IdentityResult{}, fmt.Errorf("%w: %w: build env fingerprint: dial tcp: connection refused",
			buildbackend.ErrBuildInfra, buildbackend.ErrBuildInfraTransient)
	}
	v, _ := fx.run(t, RunOptions{})
	if v.FailureClass == nil || *v.FailureClass != verdict.FCBuildInfraFailed {
		t.Fatalf("class = %s, want build_infra_failed", classOf(v))
	}
	if !v.Retryable {
		t.Fatal("a transient build-host probe failure must be covered by the retry budget")
	}
	if fx.w.index("clone") >= 0 {
		t.Fatal("identity failure must not reach any VM")
	}
}

// 但 identity 分支不能整体改判：模板配置读不到、pvesh 不可达属于控制器侧 infra，
// 一期不在构建重试预算内（改了会把每次 PVE API 故障塞进构建重试循环）。
func TestIdentityNonBuildErrorStaysInfraFailed(t *testing.T) {
	fx := newRunFx(t)
	fx.d.IdentityFn = func(context.Context) (IdentityResult, error) {
		return IdentityResult{}, fmt.Errorf("template digest: exit status 255")
	}
	v, _ := fx.run(t, RunOptions{})
	if v.FailureClass == nil || *v.FailureClass != verdict.FCInfraFailed {
		t.Fatalf("class = %s, want infra_failed", classOf(v))
	}
	if v.Retryable {
		t.Fatal("controller-side identity failure is not covered by the build retry budget in v1")
	}
}

// WRK-P2-3：归档重封失败时 verdict 仍然绿。spec §20.5 要求「证据没封存成功，整体不绿、
// 缓存不写」——留着 passed 会让 GC 按 passed 把这份缺证据的归档在保留期一过就回收，
// 缓存也会记一条 passed，下次同 fullKey 直接命中一个拿不出证据的「通过」。
func TestArchiveVerdictRefreshFailureIsNotGreen(t *testing.T) {
	fx := newRunFx(t)
	fx.d.RefreshArchive = func(Deps, *verdict.Verdict) error {
		return errors.New("seal: no space left on device")
	}
	v, code := fx.run(t, RunOptions{})
	if v.Status != verdict.StatusFailed {
		t.Fatalf("status = %s, want failed (archive verdict not sealed)", v.Status)
	}
	if v.FailureClass == nil || *v.FailureClass != verdict.FCInfraFailed {
		t.Fatalf("class = %s, want infra_failed", classOf(v))
	}
	if v.ErrorKind == nil || *v.ErrorKind != "evidence:archive-verdict" {
		t.Fatalf("errorKind = %v, want evidence:archive-verdict", v.ErrorKind)
	}
	if code == 0 {
		t.Fatal("a run whose evidence archive is stale must not exit 0")
	}
	// 缓存里不能有这条 passed：下一次同 fullKey 会直接命中一个拿不出证据的「通过」。
	b, err := os.ReadFile(fx.cachePath)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if strings.Contains(string(b), `"`+`status`+`":"passed"`) {
		t.Fatalf("cache recorded a passed result without sealed evidence: %s", b)
	}
}

// R2-PIPE-4：attempt/run 期限耗尽不是「用户取消」。此前 ctx.Err() != nil 一律记
// cancelled（不可重试），把超时伪装成取消；构建阶段必须先认 Canceled 再看 Deadline。
func TestBuildDeadlineIsInfraTimeoutNotCancelled(t *testing.T) {
	fx := newRunFx(t)
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(50*time.Millisecond))
	defer cancel()
	fx.d.BuildFn = func(c context.Context) (string, error) {
		<-c.Done()
		return "", c.Err()
	}
	v, code := Run(ctx, fx.d, fx.ci, RunOptions{})
	if v.FailureClass == nil || *v.FailureClass != verdict.FCInfraTimeout {
		t.Fatalf("class = %v, want infra_timeout (deadline is not a user cancel)", v.FailureClass)
	}
	if code != 20 {
		t.Fatalf("code = %d, want 20", code)
	}
}

// 步骤阶段同理：guest 步骤因 ctx deadline 中断必须记 infra_timeout。
func TestStepDeadlineIsInfraTimeout(t *testing.T) {
	fx := newRunFx(t)
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(200*time.Millisecond))
	defer cancel()
	base := fx.d.StepRunner
	fx.d.StepRunner = func(c context.Context, vmid int, st ciproj.StepSpec, wt assert.Witness) (StepOutcome, error) {
		if st.ID == "mutex" {
			<-c.Done()
			return StepOutcome{}, c.Err()
		}
		return base(c, vmid, st, wt)
	}
	v, code := Run(ctx, fx.d, fx.ci, RunOptions{})
	if v.FailureClass == nil || *v.FailureClass != verdict.FCInfraTimeout {
		t.Fatalf("class = %v, want infra_timeout", v.FailureClass)
	}
	if code != 20 {
		t.Fatalf("code = %d, want 20", code)
	}
}

// R2-PIPE-5：第一次尝试分配了 VM 但清理失败（vmid 已清零），第二次尝试在分配前失败时，
// verdict 不能因为 vmid==0 就声称 checks.teardown=true——残留 VM 还在，nextAction 必须是 run-reap。
func TestRetryLeakedVMDoesNotClaimTeardown(t *testing.T) {
	fx := newRunFx(t)
	fx.w.PingFail = true                         // 准备在 clone/start 之后失败
	fx.w.DestroyErr = errors.New("destroy busy") // 重试前的清理失败 → VM 残留
	fx.d.AllocVM = func(context.Context) (int, error) { return 901, nil }

	v, _ := Run(context.Background(), fx.d, fx.ci, RunOptions{})
	if v.Checks.Teardown {
		t.Fatalf("verdict claims teardown done although VM %d was leaked and cleanup failed", v.VM.VMID)
	}
	if v.NextAction == nil || *v.NextAction != "run-reap" {
		t.Fatalf("nextAction = %v, want run-reap (a leaked VM needs reaping)", v.NextAction)
	}
}

// R3-3：重试轮的清理失败不能被后一轮的成功覆盖。verdict.cleanup 是本 run「有没有留下 VM」
// 的唯一证明：谎报 destroyed=true 会让泄漏的 VM 无人回收，还会带着这个假证明进结果缓存。
func TestRetryRoundCleanupFailureIsNotOverwrittenByLaterSuccess(t *testing.T) {
	fx := newRunFx(t)
	fx.w.StageExitQueue = []int{5, 0} // 第一轮 stage 失败触发重试，第二轮走通
	fx.w.DestroyErrQueue = []error{errors.New("destroy busy")}
	// v1 扫描取号：第二轮拿到另一个号，于是第一轮漏下的那台只能靠 cleanup 证据追认。
	next := 900
	fx.d.AllocVM = func(context.Context) (int, error) { next++; return next, nil }

	v, _ := fx.run(t, RunOptions{})
	if len(v.Attempts) != 1 {
		t.Fatalf("attempts = %+v, want 1（第一轮失败，第二轮成功不记入 attempts）", v.Attempts)
	}
	// 第二轮步骤虽然走通，但第一轮漏下的 VM 还在：终态不能是 passed（那样会带病进
	// 结果缓存），必须降为 infra_failed 并给出 run-reap。
	if v.Status != verdict.StatusFailed || v.FailureClass == nil || *v.FailureClass != verdict.FCInfraFailed {
		t.Fatalf("status=%s class=%v, want failed/infra_failed（第一轮泄漏的 VM 未被回收）", v.Status, v.FailureClass)
	}
	if v.Cleanup.Destroyed {
		t.Fatalf("cleanup 声称销毁完成，但第一轮留下了一台 VM：%+v", v.Cleanup)
	}
	if v.Checks.Teardown {
		t.Fatal("checks.teardown 必须保持 false：任何一轮漏清都不是「清理完成」")
	}
	if v.NextAction == nil || *v.NextAction != "run-reap" {
		t.Fatalf("nextAction = %v, want run-reap（残留 VM 要有人收）", v.NextAction)
	}
}
