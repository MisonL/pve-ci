package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// v3 server 周期 GC 必须清理 products：缓存窗内被引用的保留，超窗未引用且过期才删。
func TestPruneProductsRespectsCacheRefsAndAge(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	line := `{"fullKey":"fk1","runId":"r1","seq":1,"terminalAt":"` +
		now.Add(-time.Hour).Format(time.RFC3339) + `","status":"passed","evidence":"this-run","productsSha":"keepsha"}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "cache.jsonl"), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"keepsha", "oldsha", "newsha"} {
		d := filepath.Join(dir, "products", name)
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "f.bin"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		mt := now.Add(-20 * 24 * time.Hour)
		if name == "newsha" {
			mt = now.Add(-time.Hour)
		}
		// 写完文件再改目录 mtime（写文件会刷新目录 mtime）。
		if err := os.Chtimes(d, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	removed, err := pruneProducts(dir, 7*24*time.Hour, now, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || removed[0] != "oldsha" {
		t.Fatalf("removed = %v, want [oldsha]", removed)
	}
}
