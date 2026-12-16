package logging

import (
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

func TestRotateFailureKeepsWriterUsable(t *testing.T) {
	dir := t.TempDir()
	clk := &testClock{t: time.Unix(1781000000, 0)}
	w, err := Open(filepath.Join(dir, "server.log"), 64, 5, 14, clk.now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(strings.Repeat("a", 64))); err != nil {
		t.Fatal(err)
	}
	// 目录只读：压缩归档写不出去，轮转必然失败。
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	// 轮转失败但日志照写成功：Write 不返回错误（调用方不会误判写入失败），失败经 RotateError 暴露。
	if _, err := w.Write([]byte("boom\n")); err != nil {
		t.Fatalf("write after failed rotate must still succeed: %v", err)
	}
	if w.RotateError() == nil {
		t.Fatal("rotate failure must be observable via RotateError")
	}
	// 失败后写器仍可用：不能 panic，也不能丢后续日志。
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	clk.t = clk.t.Add(time.Hour)
	if _, err := w.Write([]byte("after\n")); err != nil {
		t.Fatalf("writer unusable after failed rotate: %v", err)
	}
	if w.RotateError() != nil {
		t.Fatalf("rotate error must clear after a successful rotate: %v", w.RotateError())
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close after failed rotate: %v", err)
	}
	// 失败的轮转那一行不能丢：在活动日志或后续归档里都要能找回。
	var all strings.Builder
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		p := filepath.Join(dir, e.Name())
		if strings.HasSuffix(e.Name(), ".log.gz") {
			f, oerr := os.Open(p)
			if oerr != nil {
				t.Fatal(oerr)
			}
			zr, zerr := gzip.NewReader(f)
			if zerr != nil {
				t.Fatal(zerr)
			}
			bb, _ := io.ReadAll(zr)
			_ = zr.Close()
			_ = f.Close()
			all.Write(bb)
		} else if strings.HasSuffix(e.Name(), ".log") {
			bb, _ := os.ReadFile(p)
			all.Write(bb)
		}
	}
	if !strings.Contains(all.String(), "boom") || !strings.Contains(all.String(), "after") {
		t.Fatalf("log lines lost across failed rotate: %q", all.String())
	}
}

type syncBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// 轮转失败要有生产侧可见性：ReportRotateErrors 周期上报，同一错误不重复刷屏。
func TestReportRotateErrorsPrintsOnce(t *testing.T) {
	dir := t.TempDir()
	clk := &testClock{t: time.Unix(1781000000, 0)}
	w, err := Open(filepath.Join(dir, "server.log"), 64, 5, 14, clk.now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(strings.Repeat("a", 64))); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if _, err := w.Write([]byte("boom\n")); err != nil {
		t.Fatal(err)
	}
	var buf syncBuf
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		ReportRotateErrors(ctx, w, &buf, 5*time.Millisecond)
		close(done)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(buf.String(), "rotate failed") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(30 * time.Millisecond)
	cancel()
	<-done
	if got := strings.Count(buf.String(), "rotate failed"); got != 1 {
		t.Fatalf("rotate failure reported %d times, want 1: %q", got, buf.String())
	}
}

// 轮转错误去重要看稳定身份（op + 底层错误），不能带时间戳路径。
func TestRotateErrorKeyIgnoresPath(t *testing.T) {
	e1 := &os.PathError{Op: "open", Path: "/var/log/pve-ci/server-20260101T000001.log.gz", Err: os.ErrPermission}
	e2 := &os.PathError{Op: "open", Path: "/var/log/pve-ci/server-20260101T000002.log.gz", Err: os.ErrPermission}
	if rotateErrKey(e1) != rotateErrKey(e2) {
		t.Fatalf("keys differ: %q vs %q", rotateErrKey(e1), rotateErrKey(e2))
	}
	if rotateErrKey(nil) != "" || rotateErrKey(errors.New("boom")) != "boom" {
		t.Fatalf("plain error keys wrong: %q %q", rotateErrKey(nil), rotateErrKey(errors.New("boom")))
	}
}
