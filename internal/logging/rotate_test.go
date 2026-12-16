package logging

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type testClock struct{ t time.Time }

func (c *testClock) now() time.Time { return c.t }

func hasGz(ents []os.DirEntry) bool {
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".log.gz") {
			return true
		}
	}
	return false
}

func TestRotateCompressAndAge(t *testing.T) {
	dir := t.TempDir()
	clk := &testClock{t: time.Unix(1781000000, 0)}
	w, err := Open(filepath.Join(dir, "server.log"), 1024, 3, 2, clk.now)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100; i++ {
		if _, err := w.Write([]byte(strings.Repeat("x", 64) + "\n")); err != nil {
			t.Fatal(err)
		}
	}
	clk.t = clk.t.Add(72 * time.Hour)
	if _, err := w.Write([]byte("next\n")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) > 3 {
		t.Fatalf("files=%d, want <=3: %v", len(ents), ents)
	}
	if !hasGz(ents) {
		t.Fatal("rotation must leave gzip archives")
	}
}

func TestReopenAppends(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "server.log")
	w, err := Open(p, 0, 5, 14, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("a\n"))
	_ = w.Close()
	w2, err := Open(p, 0, 5, 14, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w2.Write([]byte("b\n"))
	_ = w2.Close()
	b, _ := os.ReadFile(p)
	if string(b) != "a\nb\n" {
		t.Fatalf("log = %q", b)
	}
}

func TestRotateOnOpenWhenOversized(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "server.log")
	if err := os.WriteFile(p, []byte(strings.Repeat("y", 2048)), 0o600); err != nil {
		t.Fatal(err)
	}
	w, err := Open(p, 1024, 5, 14, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	ents, _ := os.ReadDir(dir)
	if !hasGz(ents) {
		t.Fatalf("oversized log must rotate on open: %v", ents)
	}
	fi, err := os.Stat(p)
	if err != nil || fi.Size() != 0 {
		t.Fatalf("active log must restart empty: %v size=%d", err, fi.Size())
	}
}
