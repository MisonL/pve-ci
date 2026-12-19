package main

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/config"
	"github.com/MisonL/pve-ci/internal/pvetransport"
	"github.com/MisonL/pve-ci/internal/store"
)

// blockingMirrorTransport 让 mirror put 一直阻塞到 ctx 结束，模拟 PVE 不可达/卡住。
type blockingMirrorTransport struct {
	pvetransport.Transport
	started chan struct{}
}

func (b *blockingMirrorTransport) LogMirrorPut(ctx context.Context, _ string, _ []byte) error {
	select {
	case <-b.started:
	default:
		close(b.started)
	}
	<-ctx.Done()
	return ctx.Err()
}

// P1-3 的延续：PVE 不可达时 server 仍必须尽快开始服务 HTTP，
// 所以启动期的 mirror 探针只能在后台跑，不能挡住 HTTP 就绪。
func TestServerStartupMirrorProbeDoesNotBlockStartup(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "ci.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	tr := &blockingMirrorTransport{started: make(chan struct{})}
	cfg := &config.Config{MirrorRoot: "/srv/pve-data"}
	var log bytes.Buffer

	start := time.Now()
	startMirrorProbe(ctx, tr, cfg, st, &log)
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("startMirrorProbe blocked startup for %s", elapsed)
	}
	select {
	case <-tr.started:
	case <-time.After(2 * time.Second):
		t.Fatal("mirror probe never ran")
	}
	// 探针随 ctx 结束而收口，失败必须留下审计（不能静默）。
	cancel()
	deadline := time.Now().Add(3 * time.Second)
	for {
		rows, lerr := st.ListAudit(context.Background(), 10)
		if lerr != nil {
			t.Fatal(lerr)
		}
		found := false
		for _, r := range rows {
			if r.Action == "mirror_probe" {
				found = true
				if r.Result != "failed" {
					t.Fatalf("mirror_probe audit result = %q, want failed (audit_log 统一词表：ok/denied/failed/error)", r.Result)
				}
			}
		}
		if found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no mirror_probe audit after the probe failed; log=%q", log.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}
