package pipeline

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPruneProducts(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	mk := func(name string, age time.Duration) {
		d := filepath.Join(root, name)
		os.MkdirAll(d, 0o700)
		past := now.Add(-age)
		os.Chtimes(d, past, past)
	}
	mk("keepme", 48*time.Hour)
	mk("old-unref", 48*time.Hour)
	mk("new-unref", time.Hour)
	removed, err := PruneProducts(root, map[string]bool{"keepme": true}, 24*time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || removed[0] != "old-unref" {
		t.Fatalf("removed = %v", removed)
	}
	if _, err := os.Stat(filepath.Join(root, "keepme")); err != nil {
		t.Fatal("referenced dir must survive")
	}
	if _, err := os.Stat(filepath.Join(root, "new-unref")); err != nil {
		t.Fatal("recent unreferenced dir must survive window")
	}
}
