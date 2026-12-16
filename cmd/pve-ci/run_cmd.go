// pve-ci run 的生产接线：真实 transport/lock/ledger/cache/identity/build/steps。
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"

	"github.com/MisonL/pve-ci/internal/assert"
	"github.com/MisonL/pve-ci/internal/ciproj"
	"github.com/MisonL/pve-ci/internal/cliexit"
	"github.com/MisonL/pve-ci/internal/clock"
	"github.com/MisonL/pve-ci/internal/config"
	"github.com/MisonL/pve-ci/internal/ledger"
	"github.com/MisonL/pve-ci/internal/lock"
	"github.com/MisonL/pve-ci/internal/paths"
	"github.com/MisonL/pve-ci/internal/pipeline"
	"github.com/MisonL/pve-ci/internal/preflight"
	"github.com/MisonL/pve-ci/internal/pvetransport"
	"github.com/MisonL/pve-ci/internal/qga"
	"github.com/MisonL/pve-ci/internal/secrets"
	"github.com/MisonL/pve-ci/internal/verdict"
	"github.com/MisonL/pve-ci/internal/version"
)

func runMain(args []string) int {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	ciFile := fs.String("ci-file", "ci.json", "project ci.json (any path; typically the target repo or an examples/ file)")
	keep := fs.Bool("keep-on-failure", false, "retain the failed VM")
	noDestroy := fs.Bool("no-destroy", false, "equal to keep-on-failure with retainUntil=2h")
	force := fs.Bool("force", false, "bypass result cache")
	jsonOut := fs.Bool("json", false, "output JSON verdict on stdout (always the case; flag accepted for scheduler/skill compatibility)")
	wait := fs.Duration("wait", 0, "queue wait limit")
	cfgPath := fs.String("config", filepath.Join(paths.ConfigDir(), "default.json"), "config path")
	_ = fs.Parse(args)
	_ = jsonOut

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "run: %v\n", err)
		return cliexit.PreflightNotReady
	}
	ci, err := ciproj.Load(*ciFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "run: %v\n", err)
		return cliexit.SchemaInvalid
	}
	tok, err := lock.AcquireWait(paths.StateDir(), lock.LeaseSpec{PID: os.Getpid(), TTL: 90 * time.Second}, *wait, 2*time.Second)
	if err != nil {
		fmt.Fprintf(os.Stderr, "run: %v (mode=attach/queue)\n", err)
		return cliexit.QueueRefused
	}
	defer tok.Release()
	l, err := ledger.Open(paths.LedgerPath(), tok, clock.System())
	if err != nil {
		fmt.Fprintf(os.Stderr, "run: %v\n", err)
		return cliexit.Infra
	}
	cache, err := pipeline.OpenCache(filepath.Join(paths.StateDir(), "cache.jsonl"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "run: %v\n", err)
		return cliexit.Infra
	}
	tr := pvetransport.New(cfg)
	hmacKey, err := loadHMACKey()
	if err != nil {
		fmt.Fprintf(os.Stderr, "run: hmac key: %v\n", err)
		return cliexit.Infra
	}
	keyrefresh()
	nonce := randomNonce()
	runID := makeRunID(time.Now(), ci.Project, nonce)
	em := verdict.NewEmitter(os.Stdout, os.Stderr)

	var idInputs pipeline.IdentityInputs
	stepRunner := func(ctx context.Context, vmid int, st ciproj.StepSpec, w assert.Witness) (pipeline.StepOutcome, error) {
		return runGuestStep(ctx, tr, vmid, st, w)
	}

	d := pipeline.Deps{
		T: tr, L: l, Cache: cache, Emit: em, Cfg: cfg, Now: time.Now, StateDir: paths.StateDir(),
		PreflightFn: func(ctx context.Context) error {
			keyrefresh()
			res, err := preflight.Run(ctx, tr, cfg, preflight.Options{
				Phase: "pre-run", Now: time.Now(), StateDir: paths.StateDir(),
				LedgerFile: paths.LedgerPath(), CIJSONPath: *ciFile,
			})
			if err != nil {
				return err
			}
			if !res.Ready {
				var bad []string
				for _, it := range res.Items {
					if it.State == "fail" {
						bad = append(bad, it.ID+": "+it.Reason)
					}
				}
				return fmt.Errorf("preflight not ready: %s", strings.Join(bad, "; "))
			}
			return nil
		},
		IdentityFn: func(ctx context.Context) (pipeline.IdentityResult, error) {
			in, err := computeIdentityInputs(ctx, tr, cfg, ci, *ciFile)
			if err != nil {
				return pipeline.IdentityResult{}, err
			}
			idInputs = in
			pre, full, id := pipeline.Compute(in)
			dirty := parseDirty(&in)
			return pipeline.IdentityResult{PreKey: pre, FullKey: full, Identity: id,
				SourceSHA: in.GitHead, TemplateDigest: in.TemplateDigest, Dirty: dirty}, nil
		},
		FullKeyFn: func(productsSHA string) string {
			in := idInputs
			in.ProductsSHA = productsSHA
			_, full, _ := pipeline.Compute(in)
			return full
		},
		BuildFn: func(ctx context.Context) (string, error) {
			return runBuild(ctx, ci)
		},
		StepRunner:    stepRunner,
		RandomNonce:   func() string { return nonce },
		RunID:         runID,
		HMACKey:       hmacKey,
		ProductsExist: productsExist,
	}
	// 租约心跳：每 30s 刷新 leader.json（design §5.4：run 进程持有者更新心跳）
	hbStop := make(chan struct{})
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-hbStop:
				return
			case <-t.C:
				_ = tok.Heartbeat()
			}
		}
	}()
	defer close(hbStop)
	ctx, stopSig := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSig()
	_, code := pipeline.Run(ctx, d, ci, pipeline.RunOptions{
		KeepOnFailure: *keep, NoDestroy: *noDestroy, Force: *force, Wait: *wait,
	})
	return code
}

// keyrefresh：把 pve-ci-keyrefresh 装回 agent（存在才调；失败不阻塞，随后 preflight 给真相）。
func keyrefresh() {
	if p, err := exec.LookPath("pve-ci-keyrefresh"); err == nil {
		_ = exec.Command(p).Run()
	}
}

// slugFromProject 把任意项目名收敛成 runID 的安全段：取首个分隔段、小写、≤8，空则 proj。
func slugFromProject(project string) string {
	lower := strings.ToLower(project)
	var b strings.Builder
	for _, r := range lower {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			continue
		}
		break
	}
	slug := b.String()
	if slug == "" {
		slug = "proj"
	}
	if len(slug) > 8 {
		slug = slug[:8]
	}
	return slug
}

// makeRunID 生成项目无关的 runID：<ts>-<slug>-<nonce4>（spec §5.6-B 格式）。
func makeRunID(now time.Time, project, nonce string) string {
	return now.UTC().Format("20060102T150405") + "-" + slugFromProject(project) + "-" + nonce
}

// readGuestLog：日志读回的唯一入口（错误必须上浮，绝不静默；可单测注入故障）。
func readGuestLog(ctx context.Context, tr pvetransport.Transport, vmid int, path string) ([]byte, error) {
	return tr.FileReadAll(ctx, vmid, path)
}

// probeFileExists：guest 侧 Test-Path；路径来自受信 ci.json，单引号字符串内嵌前校验。
func probeFileExists(ctx context.Context, tr pvetransport.Transport, vmid int, path string) (error, bool) {
	if strings.Contains(path, "'") {
		return fmt.Errorf("fileExists path %q contains single quote", path), false
	}
	script := "if (Test-Path '" + path + "') { exit 0 } else { exit 1 }"
	res, err := tr.GuestExecSync(ctx, vmid, 30, []string{"powershell", "-NoProfile", "-EncodedCommand",
		base64.StdEncoding.EncodeToString(utf16LEBytes(script))})
	if err != nil {
		return err, false
	}
	if res.Exited && res.ExitCode == 0 {
		return nil, true
	}
	return nil, false
}

func utf16LEBytes(s string) []byte {
	u := utf16.Encode([]rune(s))
	b := make([]byte, len(u)*2)
	for i, v := range u {
		b[i*2] = byte(v)
		b[i*2+1] = byte(v >> 8)
	}
	return b
}

// loadHMACKey：run 与 reap 必须共用同一把 key（reap-hmac.key），否则回收链断裂。
func loadHMACKey() (*secrets.Key, error) {
	return secrets.LoadOrCreate(filepath.Join(paths.ConfigDir(), "reap-hmac.key"))
}

func randomNonce() string {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		n := time.Now().UnixNano()
		for i := range b {
			b[i] = byte(n >> (8 * i))
		}
	}
	allowed := "abcdefghijklmnopqrstuvwxyz0123456789"
	out := make([]byte, 4)
	for i := range out {
		out[i] = allowed[int(b[i])%len(allowed)]
	}
	return string(out)
}

func gitOut(repo string, args ...string) (string, error) {
	full := append([]string{"-C", repo}, args...)
	cctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, "git", full...).Output()
	return strings.TrimSpace(string(out)), err
}

func computeIdentityInputs(ctx context.Context, tr pvetransport.Transport, cfg *config.Config, ci *ciproj.Project, ciFilePath string) (pipeline.IdentityInputs, error) {
	head, err := gitOut(ci.RepoDir, "rev-parse", "HEAD")
	if err != nil {
		return pipeline.IdentityInputs{}, fmt.Errorf("git head: %w", err)
	}
	status, err := gitOut(ci.RepoDir, "status", "--porcelain")
	if err != nil {
		return pipeline.IdentityInputs{}, fmt.Errorf("git status: %w", err)
	}
	dirty := dirtyPaths(status)
	if err := pipeline.CheckDirty(ci.Source.AllowedDirty, dirty); err != nil {
		return pipeline.IdentityInputs{}, err
	}
	// 工作树快照：脏文件内容哈希集合
	h := sha256.New()
	for _, d := range append([]string{}, dirty...) {
		p := filepath.Join(ci.RepoDir, d)
		if b, err := os.ReadFile(p); err == nil {
			sum := sha256.Sum256(b)
			fmt.Fprintf(h, "%s:%s\n", d, hex.EncodeToString(sum[:]))
		}
	}
	wtSnap := hex.EncodeToString(h.Sum(nil))
	// guest 脚本摘要
	set, err := guestScriptSHA()
	if err != nil {
		return pipeline.IdentityInputs{}, err
	}
	// 模板内容摘要
	tplCfg, err := tr.QmConfig(ctx, cfg.VMID.Template)
	if err != nil {
		return pipeline.IdentityInputs{}, fmt.Errorf("template digest: %w", err)
	}
	tplSum := sha256.Sum256(tplCfg)
	ciRaw, err := os.ReadFile(ciFilePath)
	if err != nil {
		return pipeline.IdentityInputs{}, fmt.Errorf("read ci.json %s: %w", ciFilePath, err)
	}
	nodeOut, err := tr.PveshGet(ctx, pvetransport.PveshPath{Kind: pvetransport.PNodeStatus})
	if err != nil {
		return pipeline.IdentityInputs{}, fmt.Errorf("node status (identity): %w", err)
	}
	// 只取稳定字段进身份（node status 含 time/uptime，全量会把 preKey 变成每轮必变 → 缓存永不命中）
	pveVer, err := parsePVEVersion(nodeOut)
	if err != nil {
		return pipeline.IdentityInputs{}, err
	}
	buildEnv := collectBuildEnv()
	return pipeline.IdentityInputs{
		GitHead: head, TrackedDiff: status, WorktreeSnapshot: wtSnap,
		CIJSONRaw: ciRaw, CLIVersion: version.Version, GuestScriptsSHA: set,
		TemplateDigest: hex.EncodeToString(tplSum[:]),
		PVEVersion:     pveVer, MachineType: "q35",
		BuildEnvSHA: buildEnv,
	}, nil
}

// collectBuildEnv：构建环境摘要（spec D8：go/python3/bash/go-winres/shasum 版本 + 有效环境）。
func collectBuildEnv() string {
	parts := []string{runtime.Version(), os.Getenv("GOFLAGS"), os.Getenv("CGO_ENABLED")}
	for _, cmdline := range [][]string{
		{"go", "version"}, {"python3", "--version"}, {"bash", "--version"},
		{"go-winres", "--version"}, {"shasum", "--version"}, {"hdiutil", "version"},
	} {
		cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		out, err := exec.CommandContext(cctx, cmdline[0], cmdline[1:]...).Output()
		cancel()
		if err != nil {
			parts = append(parts, cmdline[0]+":missing")
			continue
		}
		first := strings.SplitN(strings.TrimSpace(string(out)), "\n", 2)[0]
		parts = append(parts, first)
	}
	return strings.Join(parts, "|")
}

// parsePVEVersion：节点状态必须给出 pveversion，缺失/坏 JSON 时身份不得带空值继续（防缓存假绿入口）。
func parsePVEVersion(nodeOut []byte) (string, error) {
	var info struct {
		PVEVersion string `json:"pveversion"`
	}
	if err := json.Unmarshal(nodeOut, &info); err != nil {
		return "", fmt.Errorf("parse node status (identity): %w", err)
	}
	if info.PVEVersion == "" {
		return "", fmt.Errorf("node status missing pveversion (identity)")
	}
	return info.PVEVersion, nil
}

func dirtyPaths(porcelain string) []string {
	var out []string
	for _, line := range strings.Split(porcelain, "\n") {
		if len(line) < 4 {
			continue
		}
		p := strings.TrimSpace(line[3:])
		if i := strings.Index(p, " -> "); i >= 0 {
			p = p[i+4:]
		}
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func parseDirty(in *pipeline.IdentityInputs) []string { return dirtyPaths(in.TrackedDiff) }

func guestScriptSHA() (string, error) {
	set, err := guestassetsSHA()
	if err != nil {
		return "", err
	}
	var keys []string
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		fmt.Fprintf(h, "%s:%s\n", k, set[k])
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func runBuild(ctx context.Context, ci *ciproj.Project) (string, error) {
	var steps []pipeline.BuildStep
	for _, b := range ci.Build {
		steps = append(steps, pipeline.BuildStep{ID: b.ID, Cmd: b.Cmd, Cwd: b.Cwd, Shell: b.Shell,
			Timeout: b.TimeoutDuration(), Env: b.Env})
	}
	if err := pipeline.RunBuild(ctx, ci.RepoDir, steps); err != nil {
		return "", err
	}
	for _, g := range ci.BuildGuards {
		if err := assert.Check(g, ci.RepoDir); err != nil {
			return "", fmt.Errorf("build guard %s: %w", g.Type, err)
		}
	}
	// 产物写入内容寻址存储（缓存 no_change 的第三道门在生产真实生效）
	return storeProducts(ci)
}

// runGuestStep：经 run-step.ps1 异步执行；读回 stdout/appLog；fileExists 探测。
func runGuestStep(ctx context.Context, tr pvetransport.Transport, vmid int, st ciproj.StepSpec, w assert.Witness) (pipeline.StepOutcome, error) {
	var cmdLine string
	if st.Run.Shell == "ps1" {
		cmdLine = st.Run.Script
	} else {
		cmdLine = st.Run.Command
	}
	b64 := base64.StdEncoding.EncodeToString([]byte(cmdLine))
	args := []string{"powershell", "-NoProfile", "-ExecutionPolicy", "Bypass",
		"-File", `C:\ci\run-step.ps1`,
		"-Id", st.ID, "-Shell", st.Run.Shell, "-CommandB64", b64,
		"-LogDir", `C:\ci\logs`, "-Nonce", w.Nonce}
	if st.LogPath != "" {
		args = append(args, "-AppLog", st.LogPath)
	}
	r := &qga.Runner{T: tr, PollInterval: 2 * time.Second}
	res, err := r.RunStep(ctx, vmid, qga.StepExec{ID: st.ID, Args: args, Timeout: st.TimeoutDuration()})
	if err != nil {
		if strings.Contains(err.Error(), "timeout") {
			return pipeline.StepOutcome{}, fmt.Errorf("%w: %v", pipeline.ErrStepTimeout, err)
		}
		return pipeline.StepOutcome{}, err
	}
	out := pipeline.StepOutcome{ExitCode: res.ExitCode, Files: map[string][]byte{}}
	stdout, err := readGuestLog(ctx, tr, vmid, `C:\ci\logs\`+st.ID+`.out.log`)
	if err != nil {
		return pipeline.StepOutcome{}, fmt.Errorf("read stdout log (infra): %w", err)
	}
	out.Stdout = stdout
	if st.LogPath != "" {
		appLog, err := readGuestLog(ctx, tr, vmid, st.LogPath)
		if err != nil {
			return pipeline.StepOutcome{}, fmt.Errorf("read app log %s (infra): %w", st.LogPath, err)
		}
		out.AppLog = appLog
	}
	if st.Assert != nil {
		for _, f := range append(append([]string{}, st.Assert.FileExists...), st.Assert.FileAbsent...) {
			if err, found := probeFileExists(ctx, tr, vmid, f); err != nil {
				out.Files["probe-error:"+f] = []byte(err.Error())
			} else if found {
				out.Files[f] = []byte("exists")
			}
		}
		if st.Assert.RecordProbe != "" {
			b, rerr := tr.FileReadAll(ctx, vmid, `C:\ci\evidence\`+st.Assert.RecordProbe)
			if rerr != nil {
				out.Files["probe-error:"+st.Assert.RecordProbe] = []byte(rerr.Error())
			} else {
				out.Files["probe:"+st.Assert.RecordProbe] = b
			}
		}
		if st.Assert.Powershell != nil {
			res, err := tr.GuestExecSync(ctx, vmid, 60, []string{"powershell", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", `C:\ci\` + st.Assert.Powershell.Script})
			if err != nil {
				out.Files["ps-error:"+st.Assert.Powershell.Script] = []byte(err.Error())
			} else {
				out.Files["psresult:"+st.Assert.Powershell.Script] = []byte(fmt.Sprintf("%d", res.ExitCode))
			}
		}
	}
	return out, nil
}
