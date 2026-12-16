// pve-ci server：单写者常驻进程（SQLite + 本地账号 + worker + HTTP API）。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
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
	"github.com/MisonL/pve-ci/internal/pvetransport"
	"github.com/MisonL/pve-ci/internal/runner"
	"github.com/MisonL/pve-ci/internal/secrets"
	"github.com/MisonL/pve-ci/internal/server"
	"github.com/MisonL/pve-ci/internal/source"
	"github.com/MisonL/pve-ci/internal/store"
	"github.com/MisonL/pve-ci/internal/worker"
)

func runServer(args []string) int {
	fs := flag.NewFlagSet("server", flag.ExitOnError)
	cfgPath := fs.String("config", filepath.Join(paths.ConfigDir(), "default.json"), "config path")
	stateDir := fs.String("state-dir", "", "state directory (default: pve-ci state dir)")
	addr := fs.String("addr", "", "listen address override")
	tlsCert := fs.String("tls-cert", "", "TLS certificate (PEM)")
	tlsKey := fs.String("tls-key", "", "TLS key (PEM)")
	cluster := fs.String("cluster", "default", "cluster id served by this instance")
	instanceID := fs.String("instance-id", "", "instance id (default: hostname)")
	runDeadline := fs.Duration("run-deadline", 2*time.Hour, "per-run budget")
	queueDeadline := fs.Duration("queue-deadline", 30*time.Minute, "max queue wait")
	stopGrace := fs.Duration("stop-grace", 5*time.Minute, "SIGTERM grace before forced shutdown")
	interval := fs.Duration("interval", 5*time.Second, "worker tick")
	reconcileEvery := fs.Duration("reconcile-interval", time.Minute, "crash-recovery sweep interval")
	fs.Parse(args)

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "server:", err)
		return 30
	}
	dir := *stateDir
	if dir == "" {
		dir = paths.StateDir()
	}
	inst := *instanceID
	if inst == "" {
		inst, _ = os.Hostname()
	}
	tok, err := lock.Acquire(dir, lock.LeaseSpec{PID: os.Getpid(), TTL: 2 * time.Minute})
	if err != nil {
		var held *lock.ErrHeld
		if errors.As(err, &held) {
			fmt.Fprintln(os.Stderr, "server: another instance holds the writer lock:", err)
			return 22
		}
		fmt.Fprintln(os.Stderr, "server:", err)
		return 20
	}
	defer func() { _ = tok.Release() }()

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	st, err := store.Open(filepath.Join(dir, "ci.db"), store.Options{})
	if err != nil {
		fmt.Fprintln(os.Stderr, "server:", err)
		return 20
	}
	defer func() { _ = st.Close() }()
	if err := st.Migrate(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "server: migrate:", err)
		return 20
	}
	authr := auth.NewLocal(st, nil)
	src := source.NewStore(dir, st)
	tr := pvetransport.New(cfg)
	key, err := secrets.LoadOrCreate(filepath.Join(paths.ConfigDir(), "reap-hmac.key"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "server: hmac key:", err)
		return 30
	}
	cache, err := pipeline.OpenCache(filepath.Join(dir, "cache.jsonl"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "server: cache:", err)
		return 20
	}
	var backend buildbackend.Backend
	if cfg.Build.WindowsCI.Host != "" {
		backend = buildbackend.NewWindowsCI(cfg.Build.WindowsCI)
	}
	logW, err := logging.Open(filepath.Join(dir, "logs", "server.log"), 50<<20, 5, 14, time.Now)
	if err != nil {
		fmt.Fprintln(os.Stderr, "server: log:", err)
		return 20
	}
	defer func() { _ = logW.Close() }()
	r := runner.New(runner.Deps{
		T: tr, Store: st, Cache: cache, StateDir: dir, Cfg: cfg, Backend: backend,
		HMACKey: key, ProductsRoot: dir, Now: time.Now, Loc: time.Local, Emit: logW,
	})
	wk := worker.New(worker.Deps{
		Store: st, Source: src, Runner: r, Transport: tr, Key: key, Cfg: cfg,
		StateDir: dir, Now: time.Now,
	}, worker.Config{
		Cluster: *cluster, InstanceID: inst, Interval: *interval,
		ReconcileInterval: *reconcileEvery, RunDeadline: *runDeadline,
		QueueDeadline: *queueDeadline, StopGrace: *stopGrace,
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
		Store: st, Auth: authr, Worker: wk, Source: src,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "server:", err)
		return 30
	}
	httpSrv := &http.Server{Addr: listen, Handler: srv.Handler()}

	go gcLoop(ctx, dir, logW)
	go func() {
		if werr := wk.Run(ctx); werr != nil {
			fmt.Fprintln(os.Stderr, "server: worker:", werr)
			cancel()
		}
	}()
	errCh := make(chan error, 1)
	go func() {
		if cert != "" && kpath != "" {
			errCh <- httpSrv.ListenAndServeTLS(cert, kpath)
			return
		}
		errCh <- httpSrv.ListenAndServe()
	}()
	select {
	case <-ctx.Done():
		// SIGTERM：先 cancel（worker 停新活、运行中的 run 走取消），再等 StopGrace。
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintln(os.Stderr, "server: listen:", err)
			return 20
		}
	}
	shutCtx, shcancel := context.WithTimeout(context.Background(), *stopGrace)
	defer shcancel()
	_ = httpSrv.Shutdown(shutCtx)
	return 0
}

// gcLoop 每 6 小时跑一次归档 GC（保留 14 天；失败归档按天保留，2GiB 水位才回收非 steps）。
func gcLoop(ctx context.Context, stateDir string, logW *logging.Writer) {
	t := time.NewTicker(6 * time.Hour)
	defer t.Stop()
	for {
		gone, err := archive.Collect(stateDir, 14*24*time.Hour, time.Now(), map[string]bool{},
			func() (int64, error) { return diskFree(stateDir) }, 2<<30)
		if err != nil {
			fmt.Fprintf(logW, "archive gc: %v\n", err)
		} else if len(gone) > 0 {
			fmt.Fprintf(logW, "archive gc: reclaimed %d archives\n", len(gone))
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func diskFree(dir string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}
