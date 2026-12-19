package source

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/store"
	"github.com/MisonL/pve-ci/internal/testutil"
)

// 被杀死的上传会在状态目录留下 `.upload-*` 临时文件（save 的 defer 不会跑）。
// 没人回收的话，每次被杀的上传最多留 maxSourceBytes（默认 256MiB）在磁盘上。
func TestPruneUploadsRemovesStaleTempFiles(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	root := t.TempDir()
	st, err := store.Open(filepath.Join(root, "ci.db"), store.Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(root, ".upload-stale")
	fresh := filepath.Join(root, ".upload-fresh")
	other := filepath.Join(root, "keep-me")
	for _, p := range []string{stale, fresh, other} {
		if err := os.WriteFile(p, []byte("partial"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := now.Add(-48 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	removed, err := PruneUploads(ctx, root, UploadTempRetentionWindow, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || filepath.Base(removed[0]) != filepath.Base(stale) {
		t.Fatalf("removed = %v, want only %s", removed, stale)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale upload temp must be gone: %v", err)
	}
	for _, p := range []string{fresh, other} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s must survive: %v", p, err)
		}
	}
}

// 正在上传中的临时文件不能被回收：mtime 是新鲜的，且名字带 .upload- 前缀。
func TestPruneUploadsKeepsFreshAndNonUploadFiles(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	root := t.TempDir()
	st, err := store.Open(filepath.Join(root, "ci.db"), store.Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	live := filepath.Join(root, ".upload-live")
	if err := os.WriteFile(live, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := now.Add(-48 * time.Hour)
	oldFile := filepath.Join(root, "old-but-not-upload")
	if err := os.WriteFile(oldFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(oldFile, old, old); err != nil {
		t.Fatal(err)
	}
	removed, err := PruneUploads(ctx, root, UploadTempRetentionWindow, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 0 {
		t.Fatalf("removed = %v, want none", removed)
	}
	if _, err := os.Stat(live); err != nil {
		t.Fatalf("live upload temp must survive: %v", err)
	}
}

// 目录项在读目录之后被并发删掉（另一个收口流程或失败上传已经清了它）：
// ENOENT 是「已经没了」，不是 GC 失败，不能每轮记一条假错误。
func TestPruneSnapshotsTreatsVanishedEntryAsGone(t *testing.T) {
	info, skip, err := statEntry(vanishedEntry{})
	if err != nil {
		t.Fatalf("ENOENT must not be an error: %v", err)
	}
	if !skip || info != nil {
		t.Fatalf("vanished entry must be skipped, got info=%v skip=%v", info, skip)
	}
	// 其它 stat 错误仍要上抛（权限、IO 错误不能被吞掉）。
	if _, _, err := statEntry(brokenEntry{}); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("other stat errors must surface, got %v", err)
	}
}

type vanishedEntry struct{ fs.DirEntry }

func (vanishedEntry) Info() (fs.FileInfo, error) { return nil, os.ErrNotExist }

type brokenEntry struct{ fs.DirEntry }

func (brokenEntry) Info() (fs.FileInfo, error) { return nil, os.ErrPermission }

var _ = testutil.Hex64
