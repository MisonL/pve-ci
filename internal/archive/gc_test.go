package archive

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// archLeaf 把测试名映射为合法的 runID（schema.ValidRunID），归档目录布局与 archive.RelPath 一致：
// <root>/<project>/<YYYY>/<MM>/<DD>/<runID>。
func archLeaf(name string) string {
	return "20261105T000000-" + strings.ReplaceAll(name, "-", "") + "-a1b2"
}
func archPath(root, name string) string {
	return filepath.Join(root, "p1", "2026", "11", "05", archLeaf(name))
}

func mkArchive(t *testing.T, root, name string, old time.Time, failed bool) string {
	t.Helper()
	dir := archPath(root, name)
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
	if err != nil || !slices.Contains(gone, archLeaf("ok-1")) || slices.Contains(gone, archLeaf("failed-1")) {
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
	if err != nil || slices.Contains(gone, archLeaf("failed-1")) {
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
	gone, err := Collect(dir, 30*24*time.Hour, time.Now(), map[string]bool{archLeaf("ok-1"): true},
		func() (int64, error) { return 1 << 30, nil }, 0)
	if err != nil || len(gone) != 0 {
		t.Fatalf("referenced archive must stay: %v %v", gone, err)
	}
	if _, err := os.Stat(archPath(dir, "ok-1")); err != nil {
		t.Fatal("referenced archive deleted")
	}
}

// 水位压力下要「按需回收」：删到够用就停。此前 pressure 只在循环前算一次，
// 可用空间只差 0.1GiB 也会把保留期内的成功归档一次性全删——证据不可恢复。
func TestGCPressureStopsOnceFreeSpaceIsRestored(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	// 三份新鲜的成功归档（都在保留期内），mtime 依次更新。
	names := []string{"ok-1", "ok-2", "ok-3"}
	for i, name := range names {
		mkArchive(t, dir, name, now.Add(-time.Duration(len(names)-i)*time.Hour), false)
	}
	calls := 0
	free := func() (int64, error) {
		calls++
		if calls == 1 {
			return 1 << 20, nil // 低于水位 → 触发压力
		}
		return 1 << 30, nil // 回收一份就够了
	}
	gone, err := Collect(dir, 30*24*time.Hour, now, map[string]bool{}, free, 1<<28)
	if err != nil {
		t.Fatal(err)
	}
	if len(gone) != 1 {
		t.Fatalf("pressure reclaim must stop once free space is restored: gone=%v", gone)
	}
	for _, name := range names[1:] {
		if _, err := os.Stat(archPath(dir, name)); err != nil {
			t.Fatalf("archive %s must survive: %v", name, err)
		}
	}
}

// verdict 缺失/损坏 = 未知状态：绝不能按成功归档整份删除；水位压力下只回收非 steps 文件。
func TestGCKeepsUnknownVerdictArchives(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-40 * 24 * time.Hour)
	mkStepsOnly := func(name string, verdict []byte) string {
		d := archPath(dir, name)
		if err := os.MkdirAll(filepath.Join(d, "steps"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "steps", "s1.log"), []byte("log\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "attestation.json"), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		if verdict != nil {
			if err := os.WriteFile(filepath.Join(d, "verdict.json"), verdict, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		// 最后再改 mtime：前面写文件会刷新目录 mtime，提前 Chtimes 会被覆盖。
		if err := os.Chtimes(d, old, old); err != nil {
			t.Fatal(err)
		}
		return d
	}
	missing := mkStepsOnly("missing-verdict", nil)
	corrupt := mkStepsOnly("corrupt-verdict", []byte("{not json"))

	gone, err := Collect(dir, 30*24*time.Hour, time.Now(), map[string]bool{},
		func() (int64, error) { return 1 << 30, nil }, 0)
	if err != nil || len(gone) != 0 {
		t.Fatalf("unknown verdict must not be deleted as success: %v %v", gone, err)
	}
	for _, d := range []string{missing, corrupt} {
		if _, err := os.Stat(filepath.Join(d, "steps", "s1.log")); err != nil {
			t.Fatalf("unknown archive %s lost under low pressure", d)
		}
	}

	if _, err := Collect(dir, 30*24*time.Hour, time.Now(), map[string]bool{},
		func() (int64, error) { return 0, nil }, 1<<28); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{missing, corrupt} {
		if _, err := os.Stat(filepath.Join(d, "steps", "s1.log")); err != nil {
			t.Fatalf("steps logs must survive pressure for %s", d)
		}
		if _, err := os.Stat(filepath.Join(d, "attestation.json")); !os.IsNotExist(err) {
			t.Fatalf("non-steps evidence must be reclaimed under pressure for %s", d)
		}
	}
}

// 水位压力下必须能回收「未到保留期但已明确通过」的归档（从旧到新），否则磁盘写满前永远腾不出空间。
// 失败归档即使未到期也不整份删除。
func TestGCPressureReclaimsFreshPassedArchives(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	passed := mkArchive(t, dir, "fresh-ok", now.Add(-time.Hour), false)
	mkArchive(t, dir, "fresh-failed", now.Add(-time.Hour), true)

	gone, err := Collect(dir, 30*24*time.Hour, now, map[string]bool{},
		func() (int64, error) { return 0, nil }, 1<<28)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(gone, archLeaf("fresh-ok")) {
		t.Fatalf("pressure must reclaim fresh passed archive: gone=%v", gone)
	}
	if _, err := os.Stat(passed); !os.IsNotExist(err) {
		t.Fatal("fresh passed archive must be removed under pressure")
	}
	if _, err := os.Stat(filepath.Join(archPath(dir, "fresh-failed"), "steps", "s1.log")); err != nil {
		t.Fatal("fresh failed archive must keep steps")
	}
}

// 压力回收非 steps 文件时必须保留 .sealed 与 checksums.sha256：否则留下的 steps 日志无法再验证完整性。
func TestGCPressurePreservesSealAndChecksums(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-40 * 24 * time.Hour)
	failedDir := mkArchive(t, dir, "failed-seal", old, true)
	for name, body := range map[string]string{".sealed": "sealed\n", "checksums.sha256": "abc  steps/s1.log\n"} {
		if err := os.WriteFile(filepath.Join(failedDir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(failedDir, old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := Collect(dir, 30*24*time.Hour, time.Now(), map[string]bool{},
		func() (int64, error) { return 0, nil }, 1<<28); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".sealed", "checksums.sha256", "verdict.json", "steps/s1.log"} {
		if _, err := os.Stat(filepath.Join(failedDir, name)); err != nil {
			t.Fatalf("pressure reclaim removed %s: %v", name, err)
		}
	}
}

// 压力回收删掉非 steps 文件后必须重算 checksums.sha256：
// 清单还列着已删文件时，logs 按清单逐项 ReadSealed 会报 evidenceIntegrity=broken。
func TestGCPressureRecomputesChecksumsAfterReclaim(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-40 * 24 * time.Hour)
	failedDir := mkArchive(t, dir, "failed-reseal", old, true)
	write(t, filepath.Join(failedDir, "stdout.log"), "stdout body\n")
	if err := Seal(failedDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(failedDir, old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := Collect(dir, 30*24*time.Hour, time.Now(), map[string]bool{},
		func() (int64, error) { return 0, nil }, 1<<28); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(failedDir, "stdout.log")); !os.IsNotExist(err) {
		t.Fatalf("stdout.log must be reclaimed under pressure: %v", err)
	}
	manifest, err := os.ReadFile(filepath.Join(failedDir, checksumsName))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(manifest), "stdout.log") {
		t.Fatal("reclaimed file still listed in checksums")
	}
	if !strings.Contains(string(manifest), "steps/s1.log") {
		t.Fatal("remaining steps log missing from recomputed checksums")
	}
	// 与 logs 同口径：清单里每项都必须能通过 ReadSealed。
	for _, line := range strings.Split(strings.TrimSpace(string(manifest)), "\n") {
		parts := strings.SplitN(line, "  ", 2)
		if len(parts) != 2 {
			continue
		}
		if _, err := ReadSealed(failedDir, parts[1]); err != nil {
			t.Errorf("manifest entry %q unreadable after pressure reclaim: %v", parts[1], err)
		}
	}
}

// logs --pin 写下的 .pinned 必须让归档同时免于保留期清理和水位压力。
func TestGCRespectsPinnedArchives(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-400 * 24 * time.Hour)
	pinnedDir := mkArchive(t, dir, "pinned-old", old, false)
	if err := os.WriteFile(filepath.Join(pinnedDir, ".pinned"), []byte("pinned\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(pinnedDir, old, old); err != nil {
		t.Fatal(err)
	}
	gone, err := Collect(dir, 30*24*time.Hour, time.Now(), map[string]bool{},
		func() (int64, error) { return 0, nil }, 1<<28)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(pinnedDir); err != nil {
		t.Fatalf("pinned archive removed under pressure: gone=%v err=%v", gone, err)
	}
}

// 封存后未被最终 verdict 刷新的 pending 归档按未知保守保留：不得当成功归档整份删。
func TestGCPendingArchiveIsNotTreatedAsPassed(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-40 * 24 * time.Hour)
	d := mkArchive(t, dir, "pending-old", old, false)
	if err := os.WriteFile(filepath.Join(d, "verdict.json"), []byte(`{"status":"pending"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(d, old, old); err != nil {
		t.Fatal(err)
	}
	gone, err := Collect(dir, 30*24*time.Hour, time.Now(), map[string]bool{},
		func() (int64, error) { return 0, nil }, 1<<28)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(d); err != nil {
		t.Fatalf("pending archive must survive: gone=%v err=%v", gone, err)
	}
	if _, err := os.Stat(filepath.Join(d, "verdict.json")); err != nil {
		t.Fatal("pending verdict file must survive pressure reclaim")
	}
}

// 归档 GC 只认归档命名空间 <project>/<YYYY>/<MM>/<DD>/<runID>：
// 产物束（products/<sha>/...）、工作区（work/<runID>）等即使含 steps/ 也不得被当成归档回收。
func TestGCOnlyTouchesArchiveNamespace(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-400 * 24 * time.Hour)
	sha := strings.Repeat("ab", 32)
	prodDir := filepath.Join(dir, "products", sha)
	if err := os.MkdirAll(filepath.Join(prodDir, "steps"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(prodDir, "steps", "build.txt"), []byte("artifact\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(prodDir, "manifest.sha256"), []byte("x  steps/build.txt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(prodDir, old, old); err != nil {
		t.Fatal(err)
	}
	workDir := filepath.Join(dir, "work", archLeaf("working"))
	if err := os.MkdirAll(filepath.Join(workDir, "steps"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "steps", "s1.log"), []byte("log\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(workDir, old, old); err != nil {
		t.Fatal(err)
	}
	// 非 runID 叶子的目录也不是归档。
	oddDir := filepath.Join(dir, "p1", "2026", "11", "05", "not-a-runid")
	if err := os.MkdirAll(filepath.Join(oddDir, "steps"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(oddDir, old, old); err != nil {
		t.Fatal(err)
	}

	gone, err := Collect(dir, 30*24*time.Hour, time.Now().Add(400*24*time.Hour), map[string]bool{},
		func() (int64, error) { return 0, nil }, 1<<28)
	if err != nil {
		t.Fatal(err)
	}
	if len(gone) != 0 {
		t.Fatalf("non-archive dirs must not be collected: gone=%v", gone)
	}
	for _, p := range []string{
		filepath.Join(prodDir, "manifest.sha256"),
		filepath.Join(prodDir, "steps", "build.txt"),
		filepath.Join(workDir, "steps", "s1.log"),
		filepath.Join(oddDir, "steps"),
	} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("non-archive path removed: %s", p)
		}
	}
}

// 删除改为 rename-aside 后：成功路径不残留 .deleting-*，上次崩溃留下的也会被清掉。
func TestGCDeletionLeavesNoAsideDirs(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-40 * 24 * time.Hour)
	dirPassed := mkArchive(t, dir, "passed-aside", old, false)
	if err := os.Chtimes(filepath.Dir(dirPassed), old, old); err != nil {
		t.Fatal(err)
	}
	// 模拟上次删除中途崩溃：rename 成功、RemoveAll 没跑完。
	stale := dirPassed + ".deleting-stale"
	if err := os.MkdirAll(stale, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, "leftover"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Collect(dir, 30*24*time.Hour, time.Now(), map[string]bool{},
		func() (int64, error) { return 1 << 40, nil }, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dirPassed); !os.IsNotExist(err) {
		t.Fatalf("passed archive must be reclaimed: %v", err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale .deleting-* dir must be cleaned: %v", err)
	}
	ents, err := os.ReadDir(filepath.Dir(dirPassed))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if strings.Contains(e.Name(), ".deleting-") {
			t.Fatalf("aside dir left behind: %s", e.Name())
		}
	}
}

// rename-aside 的核心行为：删除前归档已从原路径消失、内容在 .deleting-* 里，
// 且 RemoveAll 在锁外（由 seam 观察点证明）。
func TestGCDeletesViaRenameAside(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-40 * 24 * time.Hour)
	dirPassed := mkArchive(t, dir, "passed-rename", old, false)
	if err := os.Chtimes(filepath.Dir(dirPassed), old, old); err != nil {
		t.Fatal(err)
	}
	var seenOriginalGone, seenAsideExists bool
	seamGCAfterRename = func(aside string) {
		if _, err := os.Stat(dirPassed); os.IsNotExist(err) {
			seenOriginalGone = true
		}
		if _, err := os.Stat(aside); err == nil {
			seenAsideExists = true
		}
	}
	t.Cleanup(func() { seamGCAfterRename = nil })
	if _, err := Collect(dir, 30*24*time.Hour, time.Now(), map[string]bool{},
		func() (int64, error) { return 1 << 40, nil }, 0); err != nil {
		t.Fatal(err)
	}
	if !seenOriginalGone || !seenAsideExists {
		t.Fatalf("deletion must rename before removing (originalGone=%v asideExists=%v)", seenOriginalGone, seenAsideExists)
	}
	if _, err := os.Stat(dirPassed); !os.IsNotExist(err) {
		t.Fatalf("archive must be gone: %v", err)
	}
}
