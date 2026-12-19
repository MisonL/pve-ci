package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/config"
	"github.com/MisonL/pve-ci/internal/pipeline"
	"github.com/MisonL/pve-ci/internal/store"
)

// server 的 GC 循环必须回收被杀死的上传留下的 `.upload-*` 临时文件：
// 否则每次异常上传最多在状态目录留一份完整快照大小的垃圾，且无人清理。
func TestGCLoopReclaimsStaleUploadTemps(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "ci.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	cache, err := pipeline.OpenCache(filepath.Join(dir, "cache.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(dir, ".upload-killed")
	if err := os.WriteFile(stale, []byte("partial snapshot"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-72 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var log bytes.Buffer
	done := make(chan struct{})
	go func() {
		gcLoop(ctx, dir, &config.Config{}, st, cache, &log)
		close(done)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(stale); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatalf("stale upload temp was not reclaimed; log=%q", log.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
}
