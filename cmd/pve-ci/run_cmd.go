// pve-ci run 的生产接线：真实 transport/lock/ledger/cache/identity/build/steps。
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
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

	"github.com/MisonL/pve-ci/internal/archive"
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
	"github.com/MisonL/pve-ci/internal/runner"
	"github.com/MisonL/pve-ci/internal/secrets"
	"github.com/MisonL/pve-ci/internal/verdict"
	"github.com/MisonL/pve-ci/internal/version"
)

func runMain(args []string) int {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	ciFile := fs.String("ci-file", "ci.json", "project ci.json (any path; typically the target repo or an examples/ file)")
	keep := fs.Bool("keep-on-failure", false, "retain the failed VM")
	noDestroy := fs.Bool("no-destroy", false, "same as --keep-on-failure: retain the failed VM for the configured retain window")
	force := fs.Bool("force", false, "bypass result cache")
	jsonOut := fs.Bool("json", false, "output JSON verdict on stdout (always the case; flag accepted for scheduler/skill compatibility)")
	wait := fs.Duration("wait", 0, "queue wait limit")
	cfgPath := fs.String("config", filepath.Join(paths.ConfigDir(), "default.json"), "config path")
	local := fs.Bool("local", false, "走 v1 本地路径（server 部署下必须显式加）")
	_ = fs.Parse(args)
	if fs.NArg() > 0 {
		eprintf("run: unexpected argument %q (remote run subcommands: %s)\n", fs.Arg(0), strings.Join(remoteRunVerbs, "|"))
		return cliexit.SchemaInvalid
	}
	// v1 的 run 会按本机 config 直连宿主 clone VM。在 server 部署上这会绕过 server 的归属视图
	// 与车道记账（同一台 VM 被两边认领），所以它必须比只读动词更早失败关闭——且在读配置之前，
	// 拒绝路径不产生任何外部副作用。
	if !*local && refuseV1VerbInServerMode("run", "`pve-ci run submit --project <p> --tar-sha <sha> --config-sha <sha>`（由 server 执行）；确认要走 v1 本地路径才加 --local") {
		return 30
	}
	_ = jsonOut

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		eprintf("run: %v\n", err)
		return cliexit.SchemaInvalid
	}
	ci, err := ciproj.Load(*ciFile)
	if err != nil {
		eprintf("run: %v\n", err)
		return cliexit.SchemaInvalid
	}
	tok, err := lock.AcquireWait(paths.StateDir(), lock.LeaseSpec{PID: os.Getpid(), TTL: 90 * time.Second}, *wait, 2*time.Second)
	if err != nil {
		eprintf("run: %v (mode=attach/queue)\n", err)
		return cliexit.QueueRefused
	}
	defer tok.Release()
	l, err := ledger.Open(paths.LedgerPath(), tok, clock.System())
	if err != nil {
		eprintf("run: %v\n", err)
		return cliexit.Infra
	}
	cache, err := pipeline.OpenCache(filepath.Join(paths.StateDir(), "cache.jsonl"))
	if err != nil {
		eprintf("run: %v\n", err)
		return cliexit.Infra
	}
	tr := pvetransport.New(cfg)
	hmacKey, err := loadHMACKey()
	if err != nil {
		eprintf("run: hmac key: %v\n", err)
		return cliexit.Infra
	}
	keyrefresh()
	nonce := randomNonce()
	runID := makeRunID(time.Now(), ci.Project, nonce)
	em := localRunEmitter(os.Stdout, os.Stderr)

	var idInputs pipeline.IdentityInputs
	stepRunner := func(ctx context.Context, vmid int, st ciproj.StepSpec, w assert.Witness) (pipeline.StepOutcome, error) {
		return runner.RunGuestStep(ctx, tr, vmid, st, w)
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
		ProductsExist: func(sha string) bool { return pipeline.ProductsExist(paths.StateDir(), sha) },
	}
	// 租约心跳：每 30s 刷新 leader.json（v3 §10.4：run 进程持有者更新心跳）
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

// localRunEmitter 是本地 run 的唯一输出口：stdout（verdict 帧）与 stderr（进度）都先过
// 统一脱敏，与服务端路径同口径。errorKind/进度里会带构建机或 ssh 的 stderr
// （内网地址、路径、token），不脱敏等于把服务端已堵的泄露面从本地出口重新打开。
func localRunEmitter(stdout, stderr io.Writer) *verdict.Emitter {
	return verdict.NewEmitter(archive.NewRedactingWriter(stdout), archive.NewRedactingWriter(stderr))
}

// makeRunID 生成项目无关的 runID：<ts>-<slug>-<nonce4>（v3 §7.3 / §25.2 schema.runIDRE 格式）。
func makeRunID(now time.Time, project, nonce string) string {
	return now.UTC().Format("20060102T150405") + "-" + slugFromProject(project) + "-" + nonce
}

// readGuestLog：日志读回的唯一入口（错误必须上浮，绝不静默；可单测注入故障）。

// probeFileExists：guest 侧 Test-Path；路径来自受信 ci.json，单引号字符串内嵌前校验。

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
	return secrets.LoadOrCreateChecked(filepath.Join(paths.StateDir(), "reap-hmac.key"), paths.StateDir())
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

// gitStatusZ 取未做引号转义的 porcelain 记录（NUL 分隔）。不能用 gitOut：
// TrimSpace 会吃掉首条记录的状态列前导空格，破坏解析。
func gitStatusZ(repo string) (string, error) {
	cctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, "git", "-C", repo, "status", "--porcelain", "-z", "-uall").Output()
	return string(out), err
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
	// -z：路径按原样给出，不做 git 的 C 引号转义（非 ASCII/含空格的文件名此前会被
	// 引号包住，快照与预检拿到的路径都与磁盘对不上）。-uall：未跟踪目录展开成文件，
	// 目录本身进不了内容哈希。
	status, err := gitStatusZ(ci.RepoDir)
	if err != nil {
		return pipeline.IdentityInputs{}, fmt.Errorf("git status: %w", err)
	}
	dirty := dirtyPaths(status)
	if err := pipeline.CheckDirty(ci.Source.AllowedDirty, dirty); err != nil {
		return pipeline.IdentityInputs{}, err
	}
	wtSnap, err := worktreeSnapshot(ci.RepoDir, dirty)
	if err != nil {
		return pipeline.IdentityInputs{}, err
	}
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
		Project: ci.Project,
		GitHead: head, TrackedDiff: status, WorktreeSnapshot: wtSnap,
		CIJSONRaw: ciRaw, CLIVersion: version.Version, GuestScriptsSHA: set,
		TemplateSelect: pipeline.TemplateSelect(cfg.VMID.Template),
		TemplateDigest: hex.EncodeToString(tplSum[:]),
		PVEVersion:     pveVer, MachineType: "q35",
		BuildEnvSHA: buildEnv,
	}, nil
}

// collectBuildEnv：构建环境摘要（v3 §13.1 buildEnv：go/python3/bash/go-winres/shasum 版本 + 有效环境）。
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

// dirtyPaths 解析 `git status --porcelain -z` 的 NUL 记录：路径原样返回（无引号
// 转义、无需反转义），重命名/复制只取目标路径，并跳过其后的原路径记录。
func dirtyPaths(porcelainZ string) []string {
	recs := strings.Split(porcelainZ, "\x00")
	var out []string
	for i := 0; i < len(recs); i++ {
		rec := recs[i]
		if len(rec) < 4 {
			continue
		}
		out = append(out, rec[3:])
		if rec[0] == 'R' || rec[0] == 'C' || rec[1] == 'R' || rec[1] == 'C' {
			i++
		}
	}
	sort.Strings(out)
	return out
}

// worktreeSnapshot 对脏路径的内容做哈希。删除的脏路径记成 :<deleted>，读不出来的
// 路径直接报错——静默跳过会让两棵不同的树得到同一个快照键。
func worktreeSnapshot(repoDir string, dirty []string) (string, error) {
	h := sha256.New()
	for _, d := range dirty {
		p := filepath.Join(repoDir, d)
		b, rerr := os.ReadFile(p)
		switch {
		case rerr == nil:
			sum := sha256.Sum256(b)
			fmt.Fprintf(h, "%s:%s\n", d, hex.EncodeToString(sum[:]))
		case errors.Is(rerr, fs.ErrNotExist):
			fmt.Fprintf(h, "%s:<deleted>\n", d)
		default:
			return "", fmt.Errorf("hash dirty path %s: %w", d, rerr)
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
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

// localGuardRootCheck 校验 v1 本地路径的 buildGuards root，并在 root 真的被写出来时
// 返回一句提示。本地只有一棵树（repoDir 既是源码也是产物），远端 worker 才会把
// products 与 source 分开：静默按同一棵树求值会得到「本地绿、远端红」这种最难查的结果，
// 所以要说出来；拼错的 root 也不能走默认分支悄悄放过。
func localGuardRootCheck(guards []assert.GuardSpec) (string, error) {
	var note string
	for _, g := range guards {
		switch g.Root {
		case "":
		case "products", "source":
			note = "build guard root=" + g.Root + ": v1 本地构建只有一棵树（repoDir 既是源码也是产物），" +
				"root 不改变本地求值对象；远端 worker 才分开两棵树。"
		default:
			return "", fmt.Errorf("build guard %s: unknown root %q (want products or source)", g.Type, g.Root)
		}
	}
	return note, nil
}

func runBuild(ctx context.Context, ci *ciproj.Project) (string, error) {
	note, gerr := localGuardRootCheck(ci.BuildGuards)
	if gerr != nil {
		return "", gerr
	}
	if note != "" {
		eprintln(note)
	}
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
	return pipeline.StoreProducts(paths.StateDir(), ci, ci.RepoDir)
}

// runGuestStep：经 run-step.ps1 异步执行；读回 stdout/appLog；fileExists 探测。
