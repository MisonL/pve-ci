// Runner 把 v1 pipeline 接到 v3 的注入面：源码快照、windows-ci 构建后端、
// store 事件视界与产物内容寻址。控制器不执行项目构建。
package runner

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"time"

	"github.com/MisonL/pve-ci/internal/assert"
	"github.com/MisonL/pve-ci/internal/buildbackend"
	"github.com/MisonL/pve-ci/internal/ciproj"
	"github.com/MisonL/pve-ci/internal/cliexit"
	"github.com/MisonL/pve-ci/internal/config"
	"github.com/MisonL/pve-ci/internal/guestassets"
	"github.com/MisonL/pve-ci/internal/journal"
	"github.com/MisonL/pve-ci/internal/ledger"
	"github.com/MisonL/pve-ci/internal/pipeline"
	"github.com/MisonL/pve-ci/internal/pvetransport"
	"github.com/MisonL/pve-ci/internal/secrets"
	"github.com/MisonL/pve-ci/internal/staging"
	"github.com/MisonL/pve-ci/internal/store"
	"github.com/MisonL/pve-ci/internal/verdict"
	"github.com/MisonL/pve-ci/internal/version"
)

type Request struct {
	RunID     string
	Project   string
	SourceDir string
	SourceTar string
	// ContentSHA 是服务端解包清单的内容摘要（与 pre_key 同源）。
	// 为空时才回退到对 tar 字节做 sha（本地 CLI 路径）。
	ContentSHA  string
	CIConfig    []byte
	VMID, Epoch int
	Flags       pipeline.RunOptions
}

type Result struct {
	RunID       string
	Verdict     *verdict.Verdict
	ArchivePath string

	// 身份与构建环境（worker 用它们 SealRun；preKey 已由 Submit 预先算好）。
	PreKey         string
	FullKey        string
	EnvFingerprint string
	BuildEnv       string
}

type Deps struct {
	T             pvetransport.Transport
	J             journal.View
	Store         *store.Store
	Cache         *pipeline.Cache
	StateDir      string
	Cfg           *config.Config
	Backend       buildbackend.Backend
	ISOBuild      func(staging.BuildRequest) (staging.ISOInfo, error)
	HMACKey       *secrets.Key
	AllocVM       func(ctx context.Context) (int, error)
	ProductsExist func(sha string) bool
	ProductsRoot  string
	Now           func() time.Time
	Loc           *time.Location
	Emit          io.Writer
}

type Runner struct{ d Deps }

func New(d Deps) *Runner { return &Runner{d: d} }

func strp(s string) *string { return &s }

// applyPhase1Policy 强制一期策略：不做 warm spare，每个 run 自己冷启动（spec D8 二期再说）。
func applyPhase1Policy(ci *ciproj.Project) {
	ci.Policy.Reuse.WarmSpare = 0
}

// Run 执行一次构建+VM 回归。ci.json 解析失败直接产出 config_invalid，不占 VM。
func (r *Runner) Run(ctx context.Context, req Request) (Result, error) {
	ci, err := ciproj.Parse(req.CIConfig, "upload")
	if err != nil {
		v := &verdict.Verdict{Status: verdict.StatusFailed, FailureClass: strp(verdict.FCConfigInvalid),
			ErrorKind: strp("ci.json: " + err.Error())}
		return Result{RunID: req.RunID, Verdict: v}, nil
	}
	// ci.json 的 project 是归档路径的第一段：必须与 run 所属项目一致，否则 A 项目的
	// run 能把自制证据写进 B 项目的归档树。服务端路径下 req.Project 来自鉴权后的 run，
	// 是权威值；本地 CLI 路径若未传 Project 则不校验（单用户场景）。
	if req.Project != "" && ci.Project != req.Project {
		v := &verdict.Verdict{Status: verdict.StatusFailed, FailureClass: strp(verdict.FCConfigInvalid),
			ErrorKind: strp(fmt.Sprintf("ci.json project %q does not match run project %q", ci.Project, req.Project))}
		return Result{RunID: req.RunID, Verdict: v}, nil
	}
	applyPhase1Policy(ci)

	now := r.d.Now
	if now == nil {
		now = time.Now
	}
	stateDir := r.d.StateDir

	// 账本只用于 pipeline 的回读投影（reconcile/mirror）；事件真相写 store 视界 J。
	// 它是 run 的临时物，放系统临时目录并随 run 一起回收，不落在状态卷里。
	tempL, cleanupLedger, err := openTempLedger(req.RunID, clockFn(now))
	if err != nil {
		return Result{}, fmt.Errorf("runner ledger: %w", err)
	}
	defer cleanupLedger()
	primary := r.d.J
	if r.d.Store != nil {
		primary = journal.NewStore(r.d.Store, req.RunID, req.Epoch, now)
	}
	j := newDualJournal(primary, journal.NewLedgerRun(tempL, req.RunID))

	// 单 run 取证读取预算：pipeline 与 guest step 共享同一个累计额度。
	tr := pvetransport.NewReadBudget(r.d.T, pvetransport.RunReadBudget)
	var (
		idIn             pipeline.IdentityInputs
		idPre, idFull    string
		idEnvFP, idBuild string
		productsDir      string
		buildDir         string
	)
	deps := pipeline.Deps{
		T: tr, L: tempL, J: j, Cache: r.d.Cache,
		Emit: verdict.NewEmitter(r.d.Emit, r.d.Emit),
		Cfg:  r.d.Cfg, Now: now, Loc: r.d.Loc, StateDir: stateDir,
		RunID: req.RunID, HMACKey: r.d.HMACKey, ISOBuild: r.d.ISOBuild,
		StepRunner: func(ctx context.Context, vmid int, st ciproj.StepSpec, w assert.Witness) (pipeline.StepOutcome, error) {
			return RunGuestStep(ctx, tr, vmid, st, w)
		},
	}
	deps.IdentityFn = func(ctx context.Context) (pipeline.IdentityResult, error) {
		in, err := r.identityInputs(ctx, ci, req)
		if err != nil {
			return pipeline.IdentityResult{}, err
		}
		idIn = in
		pre, full, id := pipeline.Compute(in)
		idPre, idFull = pre, full
		idEnvFP = pipeline.EnvFingerprint(in)
		idBuild = in.BuildEnvSHA
		return pipeline.IdentityResult{PreKey: pre, FullKey: full, Identity: id,
			SourceSHA: in.WorktreeSnapshot, TemplateDigest: in.TemplateDigest}, nil
	}
	deps.RandomNonce = randomNonce
	deps.FullKeyFn = func(productsSHA string) string {
		idIn.ProductsSHA = productsSHA
		_, full, _ := pipeline.Compute(idIn)
		idFull = full
		return full
	}
	deps.IdentityStage = func(stageManifestSHA string) string {
		idIn.StageManifestSHA = stageManifestSHA
		_, _, id := pipeline.Compute(idIn)
		return id
	}
	deps.BuildFn = func(ctx context.Context) (string, error) {
		if r.d.Backend == nil {
			return "", fmt.Errorf("%w: no build backend", buildbackend.ErrBuildInfra)
		}
		res, err := r.d.Backend.Build(ctx, buildRequest(req, ci, idIn))
		if err != nil {
			return "", err
		}
		// 构建守卫（编译/守卫失败不重试，spec §6.4）：v3 server 路径此前只在本地 CLI 执行，
		// 这里补齐所有已发布守卫；失败必须映射 build_failed（exit 10）。
		if gerr := checkBuildGuards(ci, res.ProductsDir, req.SourceDir); gerr != nil {
			_ = os.RemoveAll(buildCleanupPath(res))
			return "", fmt.Errorf("%w: %v", buildbackend.ErrBuildFailed, gerr)
		}
		productsDir = res.ProductsDir
		buildDir = buildCleanupPath(res)
		return pipeline.StoreProducts(r.d.ProductsRoot, ci, res.ProductsDir)
	}
	if r.d.ProductsExist != nil {
		deps.ProductsExist = r.d.ProductsExist
	} else if r.d.ProductsRoot != "" {
		// 生产接线必须启用产物存在性 + 哈希校验，否则 cache 命中会在产物丢失时返回 no_change。
		root := r.d.ProductsRoot
		deps.ProductsExist = func(sha string) bool { return pipeline.ProductsExist(root, sha) }
	}
	// v3 的 ISO stage 文件来自构建产物目录（构建发生在 VM 之前，目录此时已就绪）。
	if r.d.ISOBuild == nil {
		deps.ISOBuild = func(br staging.BuildRequest) (staging.ISOInfo, error) {
			if productsDir != "" && len(br.StageEntries) > 0 {
				br.RepoDir = productsDir
			}
			return staging.Build(br, nil)
		}
	}
	if req.VMID > 0 {
		id := req.VMID
		deps.AllocVM = func(context.Context) (int, error) { return id, nil }
	}

	// 构建产物已复制进内容寻址存储（StoreProducts）；ISO staging 在 Run 内完成，
	// 之后回传的临时产物树不再有消费者，Run 返回即清理（成功/失败/取消都走这里）。
	defer func() {
		if buildDir != "" {
			_ = os.RemoveAll(buildDir)
		} else if productsDir != "" {
			_ = os.RemoveAll(productsDir)
		}
	}()

	v, code := pipeline.Run(ctx, deps, ci, req.Flags)
	if v != nil && code != cliexit.OK && code != cliexit.NoChange && v.Status != verdict.StatusFailed {
		// pipeline 以非 0 退出却没把 verdict 判失败（例如终态事件写失败）：worker 只看 verdict，
		// 这里兜底降级，绝不让调用方按 passed 记账。
		v.Status = verdict.StatusFailed
		if v.FailureClass == nil {
			v.FailureClass = strp(verdict.FCInternal)
		}
		v.Retryable = false
		if v.ErrorKind == nil {
			v.ErrorKind = strp("pipeline:nonzero-exit-with-nonfailed-verdict")
		}
	}
	res := Result{RunID: req.RunID, Verdict: v,
		PreKey: idPre, FullKey: idFull, EnvFingerprint: idEnvFP, BuildEnv: idBuild}
	if v != nil && v.Archive != "" {
		res.ArchivePath = filepath.Join(stateDir, filepath.FromSlash(v.Archive))
	}
	return res, nil
}

// buildBudget 汇总 ci.json 声明的每步构建预算，作为整次构建的传输上限：
// 后端只会把它和自己配置的超时取较小值，所以这里给的是「项目愿意花多久」。
func buildBudget(ci *ciproj.Project) time.Duration {
	if ci == nil {
		return 0
	}
	var total time.Duration
	for _, b := range ci.Build {
		total += b.TimeoutDuration()
	}
	return total
}

// buildRequest 组装给构建后端的请求。此前 runner 既不传 Timeout 也不传已探到的
// 工具链指纹：ci.json 的每步预算到不了后端，身份阶段探过一次、构建阶段又探一次。
func buildRequest(req Request, ci *ciproj.Project, idIn pipeline.IdentityInputs) buildbackend.Request {
	return buildbackend.Request{
		RunID: req.RunID, Project: req.Project, SourceTar: req.SourceTar, CIJSON: req.CIConfig,
		Timeout: buildBudget(ci), EnvFingerprint: idIn.BuildEnvSHA,
	}
}

func (r *Runner) identityInputs(ctx context.Context, ci *ciproj.Project, req Request) (pipeline.IdentityInputs, error) {
	srcSHA := req.ContentSHA
	if srcSHA == "" {
		var err error
		srcSHA, err = fileSHA(req.SourceTar)
		if err != nil {
			return pipeline.IdentityInputs{}, fmt.Errorf("source sha: %w", err)
		}
	}
	tplCfg, err := r.d.T.QmConfig(ctx, r.d.Cfg.VMID.Template)
	if err != nil {
		return pipeline.IdentityInputs{}, fmt.Errorf("template digest: %w", err)
	}
	tplSum := sha256.Sum256(tplCfg)
	nodeOut, err := r.d.T.PveshGet(ctx, pvetransport.PveshPath{Kind: pvetransport.PNodeStatus})
	if err != nil {
		return pipeline.IdentityInputs{}, fmt.Errorf("node status: %w", err)
	}
	var st struct {
		PVEVersion string `json:"pveversion"`
		CPUInfo    struct {
			Model string `json:"model"`
		} `json:"cpuinfo"`
	}
	// 与本地 run 的 parsePVEVersion 同口径：坏 JSON/缺 pveversion 直接报错，
	// 否则两条路径生成的 EnvFingerprint 键强度不一致（缓存错误命中或该命中不命中）。
	if err := json.Unmarshal(nodeOut, &st); err != nil {
		return pipeline.IdentityInputs{}, fmt.Errorf("parse node status (identity): %w", err)
	}
	if st.PVEVersion == "" {
		return pipeline.IdentityInputs{}, fmt.Errorf("node status missing pveversion (identity)")
	}
	// VM 配置摘要：绑定 ci.json 的 vm 段（模板/CPU/内存/网络等执行环境），
	// 与模板摘要、CPU 型号一起进入 EnvFingerprint。
	var vmSum [sha256.Size]byte
	if ci != nil {
		vmCfg, _ := json.Marshal(ci.VM)
		vmSum = sha256.Sum256(vmCfg)
	}
	// 工具链指纹探测失败必须上抛：吞掉它会让 buildEnv 落成空串进 fullKey/identity/账本，
	// 缓存键就此失去工具链维度（换了 Go/bash 也算同一身份，命中旧结论）。
	buildEnv := ""
	if r.d.Backend != nil {
		fp, ferr := r.d.Backend.EnvFingerprint(ctx)
		if ferr != nil {
			return pipeline.IdentityInputs{}, fmt.Errorf("build env fingerprint: %w", ferr)
		}
		buildEnv = fp
	}
	guestSHA, err := GuestAssetsSHA()
	if err != nil {
		return pipeline.IdentityInputs{}, err
	}
	_ = ci
	return pipeline.IdentityInputs{
		Project: req.Project,
		GitHead: "", TrackedDiff: "", WorktreeSnapshot: srcSHA,
		CIJSONRaw: req.CIConfig, CLIVersion: version.Version, GuestScriptsSHA: guestSHA,
		TemplateSelect: pipeline.TemplateSelect(r.d.Cfg.VMID.Template),
		TemplateDigest: hex.EncodeToString(tplSum[:]), PVEVersion: st.PVEVersion,
		MachineType: "q35", CPUModel: st.CPUInfo.Model, VMConfigSHA: hex.EncodeToString(vmSum[:]),
		BuildEnvSHA: buildEnv,
	}, nil
}

// randomNonce 生成每轮唯一的取证 nonce；随机源不可用时退回纳秒时间戳（仍唯一性优先）。
func randomNonce() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("nonce-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// checkBuildGuards 执行 ci.json buildGuards（spec §5.5 闭集）。
// 默认在构建产物树上求值；g.Root=="source" 时才读源码快照。
// 绝不"任一树通过即绿"：源码快照里的旧文件不能替产物通过守卫。
func checkBuildGuards(ci *ciproj.Project, productsDir, sourceDir string) error {
	if len(ci.BuildGuards) == 0 {
		return nil
	}
	for _, g := range ci.BuildGuards {
		var root string
		switch g.Root {
		case "", "products":
			root = productsDir
		case "source":
			root = sourceDir
		default:
			return fmt.Errorf("buildGuard %s: unknown root %q", g.Type, g.Root)
		}
		if root == "" {
			return fmt.Errorf("buildGuard %s: root %q tree not available", g.Type, g.Root)
		}
		if err := assert.Check(g, root); err != nil {
			return fmt.Errorf("buildGuard %s: %w", g.Type, err)
		}
	}
	return nil
}

// guestAssetsSHA 对内置 guest 脚本集合做稳定摘要。
func GuestAssetsSHA() (string, error) {
	var names []string
	fsys := guestassets.FS()
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			names = append(names, p)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(names)
	h := sha256.New()
	for _, name := range names {
		b, err := fs.ReadFile(fsys, name)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "%d:%s%d:", len(name), path.Base(name), len(b))
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func fileSHA(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type nowClock struct{ now func() time.Time }

func (c nowClock) Now() time.Time { return c.now() }
func (c nowClock) MonoNS() int64  { return c.now().UnixNano() }

func clockFn(f func() time.Time) nowClock { return nowClock{now: f} }

type runnerEpoch struct{}

func (runnerEpoch) Epoch() uint64 { return 1 }

// dualJournal 把事件同时写 store（真相）与临时账本（pipeline 的读投影）。
type dualJournal struct {
	primary journal.View
	shadow  journal.View
}

func newDualJournal(primary, shadow journal.View) journal.View {
	if primary == nil {
		return shadow
	}
	return &dualJournal{primary: primary, shadow: shadow}
}

func (d *dualJournal) Append(ctx context.Context, typ string, data any) error {
	if err := d.primary.Append(ctx, typ, data); err != nil {
		return err
	}
	return d.shadow.Append(ctx, typ, data)
}

func (d *dualJournal) Events() ([]ledger.Event, error) { return d.shadow.Events() }
func (d *dualJournal) CurrentEpoch() int               { return d.shadow.CurrentEpoch() }
func (d *dualJournal) RetainUntil() time.Time          { return d.shadow.RetainUntil() }

// openTempLedger 在临时目录里开一份 run 账本，返回的 cleanup 关闭并删除它。
func openTempLedger(runID string, clk nowClock) (*ledger.Ledger, func(), error) {
	dir, err := os.MkdirTemp("", "pve-ci-run-")
	if err != nil {
		return nil, nil, err
	}
	l, err := ledger.Open(filepath.Join(dir, "runner-"+runID+".jsonl"), runnerEpoch{}, clk)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, nil, err
	}
	return l, func() {
		_ = l.Close()
		_ = os.RemoveAll(dir)
	}, nil
}

// buildCleanupPath 是构建气泡目录的清理根：优先后端给出的 RootDir
// （manifest/build.log 与 ProductsDir 同级），退化时才只删 ProductsDir。
func buildCleanupPath(res buildbackend.Result) string {
	if res.RootDir != "" {
		return res.RootDir
	}
	return res.ProductsDir
}
