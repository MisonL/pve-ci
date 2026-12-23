package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/MisonL/pve-ci/internal/pipeline"
)

// R2-CLI-16：-z 记录里路径原样给出（空格、中文、重命名都按磁盘写法），
// 重命名只取目标路径，并跳过其后的原路径记录。
func TestDirtyPathsParsesPorcelainZ(t *testing.T) {
	in := " M a b.txt\x00?? 中文 文件.txt\x00R  new name.txt\x00old name.txt\x00D  gone.txt\x00"
	got := dirtyPaths(in)
	if len(got) != 4 {
		t.Fatalf("paths = %v, want 4 entries", got)
	}
	for _, w := range []string{"a b.txt", "new name.txt", "gone.txt", "中文 文件.txt"} {
		found := false
		for _, g := range got {
			if g == w {
				found = true
			}
		}
		if !found {
			t.Fatalf("paths = %v, want %q", got, w)
		}
	}
	if parseDirty(&pipeline.IdentityInputs{TrackedDiff: in}) == nil {
		t.Fatal("parseDirty must derive the same list from the stored status")
	}
}

// 删除的脏路径在快照里记成 :<deleted>：不同内容的树不能得到同一个快照键。
func TestWorktreeSnapshotMarksDeletedAndDifferentiates(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "kept.txt"), []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	a, err := worktreeSnapshot(dir, []string{"kept.txt", "gone.txt"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := worktreeSnapshot(dir, []string{"kept.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Fatalf("snapshot with a deleted dirty path must differ from one without it (%s)", a)
	}
	if err := os.WriteFile(filepath.Join(dir, "kept.txt"), []byte("v2"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := worktreeSnapshot(dir, []string{"kept.txt", "gone.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if a == c {
		t.Fatal("snapshot must follow dirty file content")
	}
}

// 读不出来的脏路径（目录、权限）必须报错，不能静默跳过让身份键失真。
func TestWorktreeSnapshotFailsOnUnreadablePath(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "subdir"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := worktreeSnapshot(dir, []string{"subdir"}); err == nil {
		t.Fatal("directory dirty path must produce an explicit error")
	}
}
