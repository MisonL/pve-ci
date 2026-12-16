package archive

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func mkArchive(t *testing.T, root, name string, old time.Time, failed bool) string {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Join(dir, "steps"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "steps", "s1.log"), []byte("log\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	status := "passed"
	if failed {
		status = "failed"
	}
	if err := os.WriteFile(filepath.Join(dir, "verdict.json"), []byte(`{"status":"`+status+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if failed {
		if err := os.WriteFile(filepath.Join(dir, "attestation.json"), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestGCKeepsFailureAndReclaimsByWatermark(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-40 * 24 * time.Hour)
	mkArchive(t, dir, "ok-1", old, false)
	failedDir := mkArchive(t, dir, "failed-1", old, true)

	gone, err := Collect(dir, 30*24*time.Hour, time.Now(), map[string]bool{},
		func() (int64, error) { return 1 << 30, nil }, 0)
	if err != nil || !slices.Contains(gone, "ok-1") || slices.Contains(gone, "failed-1") {
		t.Fatalf("gone=%v err=%v", gone, err)
	}
	if _, err := os.Stat(failedDir); err != nil {
		t.Fatal("failure archive must survive low pressure")
	}

	gone2, err := Collect(dir, 30*24*time.Hour, time.Now(), map[string]bool{},
		func() (int64, error) { return 0, nil }, 1<<28)
	if err != nil || len(gone2) == 0 {
		t.Fatalf("watermark must reclaim: %v %v", gone2, err)
	}
	if _, err := os.Stat(filepath.Join(failedDir, "steps", "s1.log")); err != nil {
		t.Fatal("steps logs must be kept under pressure")
	}
	if _, err := os.Stat(filepath.Join(failedDir, "attestation.json")); !os.IsNotExist(err) {
		t.Fatal("non-steps files must be reclaimed under pressure")
	}
}

func TestGCReclaimedFailureStaysFailure(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-40 * 24 * time.Hour)
	failedDir := mkArchive(t, dir, "failed-1", old, true)

	// 第一轮低水位：只回收非 steps 文件。
	if _, err := Collect(dir, 30*24*time.Hour, time.Now(), map[string]bool{},
		func() (int64, error) { return 0, nil }, 1<<28); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(failedDir, "verdict.json")); err != nil {
		t.Fatal("verdict.json must survive pressure reclaim")
	}

	// 第二轮：回收过的失败归档不能被当成成功归档整份删除。
	gone, err := Collect(dir, 30*24*time.Hour, time.Now().Add(40*24*time.Hour), map[string]bool{},
		func() (int64, error) { return 1 << 30, nil }, 0)
	if err != nil || slices.Contains(gone, "failed-1") {
		t.Fatalf("reclaimed failure archive deleted as success: %v %v", gone, err)
	}
	if _, err := os.Stat(filepath.Join(failedDir, "steps", "s1.log")); err != nil {
		t.Fatal("failure logs must survive")
	}
}

func TestGCRespectsReferenced(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-40 * 24 * time.Hour)
	mkArchive(t, dir, "ok-1", old, false)
	gone, err := Collect(dir, 30*24*time.Hour, time.Now(), map[string]bool{"ok-1": true},
		func() (int64, error) { return 1 << 30, nil }, 0)
	if err != nil || len(gone) != 0 {
		t.Fatalf("referenced archive must stay: %v %v", gone, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "ok-1")); err != nil {
		t.Fatal("referenced archive deleted")
	}
}
