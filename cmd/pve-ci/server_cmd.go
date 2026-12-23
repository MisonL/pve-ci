// pve-ci server：单写者常驻进程（SQLite + 本地账号 + worker + HTTP API）。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/MisonL/pve-ci/internal/archive"
	"github.com/MisonL/pve-ci/internal/auth"
	"github.com/MisonL/pve-ci/internal/buildbackend"
	"github.com/MisonL/pve-ci/internal/config"
	"github.com/MisonL/pve-ci/internal/lock"
	"github.com/MisonL/pve-ci/internal/logging"
	"github.com/MisonL/pve-ci/internal/paths"
	"github.com/MisonL/pve-ci/internal/pipeline"
	"github.com/MisonL/pve-ci/internal/preflight"
	"github.com/MisonL/pve-ci/internal/pvetransport"
	"github.com/MisonL/pve-ci/internal/runner"
	"github.com/MisonL/pve-ci/internal/secrets"
	"github.com/MisonL/pve-ci/internal/server"
	"github.com/MisonL/pve-ci/internal/source"
	"github.com/MisonL/pve-ci/internal/store"
	"github.com/MisonL/pve-ci/internal/worker"
)

func runServer(args []string) int {
	if len(args) > 0 && args[0] == "migrate" {
		return runServerMigrate(args[1:])
	}
	fs := flag.NewFlagSet("server", flag.ExitOnError)
	cfgPath := fs.String("config", filepath.Join(paths.ConfigDir(), "default.json"), "config path")
	addr := fs.String("addr", "", "listen address override")
	tlsCert := fs.String("tls-cert", "", "TLS certificate (PEM)")
	tlsKey := fs.String("tls-key", "", "TLS key (PEM)")
	cluster := fs.String("cluster", "default", "cluster id served by this instance")
	instanceID := fs.String("instance-id", "", "instance id (default: hostname)")
	runDeadline := fs.Duration("run-deadline", 2*time.Hour, "per-run budget")
	queueDeadline := fs.Duration("queue-deadline", 0, "max queue wait (default: config queueDeadline)")
	stopGrace := fs.Duration("stop-grace", 5*time.Minute, "SIGTERM grace before forced shutdown")
	interval := fs.Duration("interval", 5*time.Second, "worker tick")
	reconcileEvery := fs.Duration("reconcile-interval", time.Minute, "crash-recovery sweep interval")
	fs.Parse(args)
	if rejectPositional(fs) {
		return 30
	}
	if qderr := validateQueueDeadline(fs, *queueDeadline); qderr != nil {
		eprintln("server:", qderr)
		return 30
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		eprintln("server:", err)
		return 30
	}
	// 故障注入是验收用的显式开关；一旦被设置必须留在启动日志里，绝不静默生效。
	if os.Getenv("PVE_CI_FAULT_ALLOW") == "1" {
		eprintf("server: WARNING fault injection armed (PVE_CI_FAULT=%q)\n", os.Getenv("PVE_CI_FAULT"))
	}
	// 证据镜像的挂载根必须显式配置：server 模式没有 preflight 兜底，空 mirrorRoot
	// 会让 mirrorEvidence 每次 run 都被宿主 wrapper 拒绝，证据静默丢失（fail closed）。
	if cfg.MirrorRoot == "" {
		eprintln("server: mirrorRoot is required (see deploy/lxc/config.example.json)")
		return 30
	}
	dir := paths.StateDir()
	inst := *instanceID
	if inst == "" {
		inst, _ = os.Hostname()
	}
	tok, err := lock.Acquire(dir, lock.LeaseSpec{PID: os.Getpid(), TTL: 2 * time.Minute})
	if err != nil {
		var held *lock.ErrHeld
		if errors.As(err, &held) {
			eprintln("server: another instance holds the writer lock:", err)
			return 22
		}
		eprintln("server:", err)
		return 20
	}
	defer func() { _ = tok.Release() }()

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	st, err := store.Open(filepath.Join(dir, "ci.db"), store.Options{})
	if err != nil {
		eprintln("server:", err)
		return 20
	}
	defer func() { _ = st.Close() }()
	// 启动只校验 schema 版本；迁移必须显式 `pve-ci server migrate`。
	if v, verr := st.SchemaVersion(ctx); verr != nil {
		eprintln("server: schema:", verr)
		return 20
	} else if msg, code := serverSchemaGate(v); msg != "" {
		eprintln(msg)
		return code
	}
	authr := auth.NewLocal(st, nil)
	src := source.NewStore(dir, st)
	tr := pvetransport.New(cfg)
	key, err := secrets.LoadOrCreateChecked(filepath.Join(dir, "reap-hmac.key"), dir)
	if err != nil {
		eprintln("server: hmac key:", err)
		return 30
	}
	cache, err := pipeline.OpenCache(filepath.Join(dir, "cache.jsonl"))
	if err != nil {
		eprintln("server: cache:", err)
		return 20
	}
	if cfg.Build.WindowsCI.Host == "" {
		eprintln("server: build.windowsCI is required in server mode")
		return 30
	}
	backend := buildbackend.NewWindowsCI(cfg.Build.WindowsCI)
	logW, err := logging.Open(filepath.Join(dir, "logs", "server.log"), 50<<20, 5, 14, time.Now)
	if err != nil {
		eprintln("server: log:", err)
		return 20
	}
	defer func() { _ = logW.Close() }()
	// 所有服务端出口（verdict 输出、GC 日志、net/http 内部错误、致命错误 stderr）统一先脱敏。
	redLog := archive.NewRedactingWriter(logW)
	redErr := archive.NewRedactingWriter(os.Stderr)
	go logging.ReportRotateErrors(ctx, logW, redErr, time.Minute)
	// 探针放后台：PVE 不可达时不能拖住 HTTP 就绪（P1-3）。
	startMirrorProbe(ctx, tr, cfg, st, redLog)
	r := runner.New(runner.Deps{
		T: tr, Store: st, Cache: cache, StateDir: dir, Cfg: cfg, Backend: backend,
		HMACKey: key, ProductsRoot: dir, Now: time.Now, Loc: time.Local, Emit: redLog,
	})
	wk := worker.New(worker.Deps{
		Store: st, Source: src, Runner: r, Transport: tr, Key: key, Cfg: cfg,
		StateDir: dir, Now: time.Now, Log: redLog,
	}, worker.Config{
		Cluster: *cluster, InstanceID: inst, Interval: *interval,
		ReconcileInterval: *reconcileEvery, RunDeadline: *runDeadline,
		QueueDeadline: resolveQueueDeadline(fs, *queueDeadline, cfg.QueueDeadline),
	})

	listen := cfg.Addr
	if *addr != "" {
		listen = *addr
	}
	if listen == "" {
		listen = "127.0.0.1:8165"
	}
	cert, kpath := cfg.TLSCert, cfg.TLSKey
	if *tlsCert != "" {
		cert = *tlsCert
	}
	if *tlsKey != "" {
		kpath = *tlsKey
	}
	srv, err := server.New(server.Config{
		Addr: listen, TLSCert: cert, TLSKey: kpath, StateDir: dir,
		Store: st, Auth: authr.WithLog(logW), Worker: wk, Source: src, Log: logW,
		MaxSourceBytes: cfg.MaxSourceBytes,
	})
	if err != nil {
		eprintln("server:", err)
		return 30
	}
	httpSrv := server.NewHTTPServer(listen, srv.Handler(), redLog)

	// 单写者租约的 TTL 只有 2 分钟：不刷心跳，leader.json 在启动 2 分钟后就是过期状态，
	// 「谁持锁」这个事实对 supervisor / 运维不再可信（跨机接管检查、告警都读它）。
	go heartbeatLoop(ctx, tok, time.Minute, redErr)
	go gcLoop(ctx, dir, cfg, st, cache, redLog)
	workerDone := make(chan error, 1)
	go func() { workerDone <- wk.Run(ctx) }()
	errCh := make(chan error, 1)
	go func() {
		if cert != "" && kpath != "" {
			errCh <- httpSrv.ListenAndServeTLS(cert, kpath)
			return
		}
		errCh <- httpSrv.ListenAndServe()
	}()
	exit := supervise(ctx, cancel, workerDone, errCh, *stopGrace, redErr)
	shutCtx, shcancel := context.WithTimeout(context.Background(), *stopGrace)
	defer shcancel()
	_ = httpSrv.Shutdown(shutCtx)
	return exit
}

// supervise 等三件事之一（信号 / worker 退出 / 监听失败）并给出进程退出码。
// 两条故障路径都必须先 cancel 再等 worker 收尾完：提前返回会在 teardown 还没做完时
// 释放写锁，第二个实例于是能带着半死的 VM 现场接管。
func supervise(ctx context.Context, cancel context.CancelFunc, workerDone <-chan error,
	errCh <-chan error, stopGrace time.Duration, redErr io.Writer) int {
	select {
	case <-ctx.Done():
		// SIGTERM/SIGINT：先取消（worker 停新活、运行中的 run 走取消），再等 worker
		// 完成 teardown（最多 stopGrace），不能只等 HTTP 关闭就把进程退掉。
		return stopExitCode(workerDone, stopGrace, redErr)
	case werr := <-workerDone:
		// worker 循环异常退出：必须以非 0 退出，否则 systemd Restart=on-failure 不会重启，
		// 控制器停摆且 queued/running run 无人收敛。
		cancel()
		if werr != nil {
			fmt.Fprintln(redErr, "server: worker:", werr)
			return 20
		}
		return 0
	case err := <-errCh:
		if err == nil || errors.Is(err, http.ErrServerClosed) {
			return 0 // 优雅关闭：按计划停止，不是故障
		}
		fmt.Fprintln(redErr, "server: listen:", err)
		cancel()
		if wexit := stopExitCode(workerDone, stopGrace, redErr); wexit != 0 {
			return wexit
		}
		return 20
	}
}

// heartbeatLoop 定期刷新租约心跳。写失败只记日志不退出：flock 仍在本进程手里，
// 同机接管不可能；跨机接管还要过 epoch fencing，误刷一次不该把控制器打挂。
func heartbeatLoop(ctx context.Context, tok *lock.Token, every time.Duration, errW io.Writer) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := tok.Heartbeat(); err != nil {
				fmt.Fprintln(errW, "server: lease heartbeat:", err)
			}
		}
	}
}

// stopExitCode 在收到 SIGTERM 后等 worker 收尾：正常停返回 0；worker 报错或超过
// stopGrace 仍未停（teardown 可能没做完、VM 可能留下）返回 20，让 systemd 记为失败并
// 触发 OnFailure 告警，而不是伪装成正常停止。
func stopExitCode(workerDone <-chan error, stopGrace time.Duration, redErr io.Writer) int {
	select {
	case werr := <-workerDone:
		if werr != nil {
			fmt.Fprintln(redErr, "server: worker:", werr)
			return 20
		}
		return 0
	case <-time.After(stopGrace):
		fmt.Fprintln(redErr, "server: worker did not stop within stop-grace")
		return 20
	}
}

// gcLoop 每 6 小时跑一次：归档 GC（成功归档保留 30 天，失败/未知归档按天保留，2GiB 水位才回收非 steps）
// 与产物 GC（内容寻址 products/ 按缓存引用 + 保留窗清理；spec §25.7 / §22.2）。
// archiveRefs 列出 GC 不得整份回收的归档目录名（= run id）：
//   - 非终态 run（running/unreachable）：adopt/人工核对仍需归档证据；
//   - 保留现场未到期的 done run（verdict.cleanup.retainUntil > now）：保留期就是它存在的意义。
func archiveRefs(ctx context.Context, st *store.Store, now time.Time) (map[string]bool, error) {
	runs, err := st.NonTerminalRuns(ctx)
	if err != nil {
		return nil, err
	}
	refs := make(map[string]bool, len(runs))
	for _, r := range runs {
		refs[r.ID] = true
	}
	retained, err := st.RetainedRunIDs(ctx, now)
	if err != nil {
		return nil, err
	}
	for _, id := range retained {
		refs[id] = true
	}
	return refs, nil
}

func gcLoop(ctx context.Context, stateDir string, cfg *config.Config, st *store.Store, cache *pipeline.Cache, logW io.Writer) {
	t := time.NewTicker(6 * time.Hour)
	defer t.Stop()
	for {
		now := time.Now()
		// 取引用集失败时本轮跳过归档 GC（宁可不删，不能误删仍需要证据的归档）。
		refs, rerr := archiveRefs(ctx, st, now)
		if rerr != nil {
			fmt.Fprintf(logW, "archive gc: refs: %v (skipped)\n", rerr)
		} else if gone, err := archive.Collect(stateDir, 30*24*time.Hour, now, refs,
			func() (int64, error) { return diskFree(stateDir) }, 2<<30); err != nil {
			// 出错前已经 rename 走的归档也算回收：别让错误分支把它一起吞掉。
			fmt.Fprintf(logW, "archive gc: %v (reclaimed %d before error)\n", err, len(gone))
		} else if len(gone) > 0 {
			fmt.Fprintf(logW, "archive gc: reclaimed %d archives\n", len(gone))
		}
		window := productGCWindow(cfg)
		pruned, perr := pruneProducts(stateDir, window, now, cache)
		if perr != nil {
			fmt.Fprintf(logW, "products gc: %v\n", perr)
		} else if len(pruned) > 0 {
			fmt.Fprintf(logW, "products gc: pruned %d products\n", len(pruned))
		}
		if gone, serr := source.PruneSnapshots(ctx, stateDir, st, source.SnapshotRetentionWindow, now); serr != nil {
			fmt.Fprintf(logW, "sources gc: removed %d snapshots: %v\n", len(gone), serr)
		} else if len(gone) > 0 {
			fmt.Fprintf(logW, "sources gc: reclaimed %d snapshots\n", len(gone))
		}
		// 被杀死的上传留下的 `.upload-*` 临时文件（save 的 defer 没跑到）。
		if gone, uerr := source.PruneUploads(ctx, stateDir, source.UploadTempRetentionWindow, now); uerr != nil {
			fmt.Fprintf(logW, "upload temp gc: removed %d files: %v\n", len(gone), uerr)
		} else if len(gone) > 0 {
			fmt.Fprintf(logW, "upload temp gc: reclaimed %d files\n", len(gone))
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// mirrorProbeTimeout 限制启动探针的最长占用时间（探针只是诊断，不能无限期挂着）。
// 探针是 3 个顺序 SSH 动词（put / get / probe-delete），单次 ConnectTimeout 10s：
// 2 分钟覆盖慢宿主下三次往返，又不会拖到下次重启周期。
const mirrorProbeTimeout = 120 * time.Second

// startMirrorProbe 在后台跑一次 mirror 探针：PVE 不可达或卡住时不能挡住 HTTP 就绪。
func startMirrorProbe(ctx context.Context, tr pvetransport.Transport, cfg *config.Config, st *store.Store, logW io.Writer) {
	go func() {
		pctx, pcancel := context.WithTimeout(ctx, mirrorProbeTimeout)
		defer pcancel()
		checkMirrorOnStartup(pctx, tr, cfg, st, logW)
	}()
}

// checkMirrorOnStartup 只做一次真实 put/get/probe-delete 往返。探针失败时保留 server，
// 但把状态写入日志和审计，避免 mirrorRoot 不一致直到 run 才以 unknown_op 静默暴露。
func checkMirrorOnStartup(ctx context.Context, tr pvetransport.Transport, cfg *config.Config, st *store.Store, logW io.Writer) {
	item := preflight.CheckLogMirror(ctx, tr, cfg, false)
	if item.Reason == "" {
		fmt.Fprintf(logW, "mirror probe: state=%s\n", item.State)
	} else {
		fmt.Fprintf(logW, "mirror probe: state=%s reason=%s\n", item.State, item.Reason)
	}
	// audit_log 的结果词表统一为 ok/denied/failed/error（其余入口同表）：预检的
	// fail 状态落库时写成 failed。CheckLogMirror 只会给 ok/fail/skipped，无需空值兜底。
	result := item.State
	if result == "fail" {
		result = "failed"
	}
	detail := map[string]any{"state": item.State}
	if item.Reason != "" {
		detail["reason"] = item.Reason
	}
	// 探针可能因超时/关停而 ctx 已取消：审计要照写（WithoutCancel），否则失败被静默吞掉。
	if err := st.AppendAudit(context.WithoutCancel(ctx), "server", "mirror_probe", "log-mirror", result,
		detail); err != nil {
		fmt.Fprintf(logW, "mirror probe audit: %v\n", err)
	}
}

// productGCWindow 取配置缓存窗口且不低于 7 天（宁多留不误删仍可命中的产物）。
func productGCWindow(cfg *config.Config) time.Duration {
	window := time.Duration(cfg.Reuse.MaxCacheAgeHours) * time.Hour
	if window < 7*24*time.Hour {
		window = 7 * 24 * time.Hour
	}
	return window
}

// localProductsGC 在 CLI 本地 reap 的 --execute 路径（已持 stateDir 排他锁、无常驻 server
// writer）里回收内容寻址产物：此时重新打开 cache.jsonl 不会读到压缩中间态。
func localProductsGC(stateDir string, cfg *config.Config, now time.Time) ([]string, error) {
	return pruneProducts(stateDir, productGCWindow(cfg), now, nil)
}

// pruneProducts 删除 products/<sha> 中未被缓存保留窗引用且 mtime 超过 window 的目录。
// cache 必须是当前 writer 持有的实例：重新打开 cache.jsonl 会在 writer 压缩文件时
// 读到压缩中途/旧快照，误删仍被缓存命中的产物。nil 留给旧调用方（离线 reap 路径），
// 但离线场景必须由调用方确认没有并发 writer。
func pruneProducts(stateDir string, window time.Duration, now time.Time, cache *pipeline.Cache) ([]string, error) {
	if cache == nil {
		var err error
		cache, err = pipeline.OpenCache(filepath.Join(stateDir, "cache.jsonl"))
		if err != nil {
			return nil, err
		}
	}
	keep := map[string]bool{}
	for _, e := range cache.Entries() {
		if now.Sub(e.TerminalAt) <= window && e.ProductsSHA != "" {
			keep[e.ProductsSHA] = true
		}
	}
	return pipeline.PruneProducts(filepath.Join(stateDir, "products"), keep, window, now)
}

func diskFree(dir string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}

// serverSchemaGate 把「启动只校验 schema_version，不匹配就拒绝启动」（v3 §17.5 / §25.7）集中一处：
// 落后 → 提示显式跑 server migrate；超前 → 提示二进制太旧（绝不让旧二进制按更新的库结构跑）。
func serverSchemaGate(v int) (msg string, code int) {
	switch {
	case v < store.SchemaTargetVersion:
		return fmt.Sprintf("server: schema version %d is behind this binary (%d); run `pve-ci server migrate` first", v, store.SchemaTargetVersion), 30
	case v > store.SchemaTargetVersion:
		return fmt.Sprintf("server: schema version %d is newer than this binary supports (%d); upgrade pve-ci", v, store.SchemaTargetVersion), 30
	}
	return "", 0
}

// runServerMigrate 显式建库/迁移（幂等），打印版本与密钥指纹供备份对账。
func runServerMigrate(args []string) int {
	fs := flag.NewFlagSet("server migrate", flag.ExitOnError)
	_ = fs.Parse(args)
	if rejectPositional(fs) {
		return 30
	}
	// 状态目录统一走全局 --state-dir / PVE_CI_STATE_DIR（stripStateDirFlag 已设环境变量）。
	dir := paths.StateDir()
	tok, err := lock.Acquire(dir, lock.LeaseSpec{PID: os.Getpid(), TTL: time.Minute})
	if err != nil {
		eprintln("server migrate: writer lock:", err)
		return 22
	}
	defer func() { _ = tok.Release() }()
	// key 先于建库处理：新状态目录没有历史，可以铸造；已有 ci.db/账本却没有 key 必须拒绝。
	key, err := secrets.LoadOrCreateChecked(filepath.Join(dir, "reap-hmac.key"), dir)
	if err != nil {
		eprintln("server migrate: hmac key:", err)
		return 20
	}
	st, err := store.Open(filepath.Join(dir, "ci.db"), store.Options{})
	if err != nil {
		eprintln("server migrate:", err)
		return 20
	}
	defer func() { _ = st.Close() }()
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		eprintln("server migrate:", err)
		return 20
	}
	v, err := st.SchemaVersion(ctx)
	if err != nil {
		eprintln("server migrate:", err)
		return 20
	}
	fmt.Printf("schema=%d stateDir=%s hmacFingerprint=%s\n", v, dir, key.Fingerprint())
	return 0
}

// validateQueueDeadline 拒绝负的 --queue-deadline：负值此前被 worker 当成「不限排队上限」，
// 静默放宽了策略。0 = 不限（与 config 面同口径）。
func validateQueueDeadline(fs *flag.FlagSet, flagVal time.Duration) error {
	set := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "queue-deadline" {
			set = true
		}
	})
	if set && flagVal < 0 {
		return fmt.Errorf("--queue-deadline %s is invalid (0 = unlimited, negative not allowed)", flagVal)
	}
	return nil
}

// resolveQueueDeadline：--queue-deadline 显式给出（哪怕 0 = 不限）时用旗标值；
// 否则回落 config.queueDeadline（config.Load 已给默认 30m）。
func resolveQueueDeadline(fs *flag.FlagSet, flagVal, cfgVal time.Duration) time.Duration {
	set := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "queue-deadline" {
			set = true
		}
	})
	if set {
		return flagVal
	}
	return cfgVal
}
