package source

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/store"
	"github.com/MisonL/pve-ci/internal/testutil"
)

// 快照文件的回收要看「还有没有 run 在用它」，不是看 source_snapshots 里有没有登记行：
// 登记行只说明「某项目曾上传过」，项目存活期间一直存在。拿它当引用计数，
// 快照文件永远回收不掉——每次上传（上限 256MiB）都在 sources/ 留下永久文件，
// 状态目录单调膨胀，磁盘写满后所有 run 失败。
func TestPruneSnapshotsCountsActiveRunsNotRegistryRows(t *testing.T) {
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
	sourcesDir := filepath.Join(root, "sources")
	if err := os.MkdirAll(sourcesDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// 文件时间必须锚在测试传入的 now 上，不能用真实时钟：否则 now 一旦落后于
	// time.Now() 超过零头，now.Sub(old) 就 <= window，用例会随日期漂移变红。
	old := now.Add(-8 * 24 * time.Hour)
	write := func(sha string, registeredAt time.Time) {
		t.Helper()
		p := filepath.Join(sourcesDir, sha+".tar")
		if err := os.WriteFile(p, []byte("snapshot"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
		if err := st.PutSnapshot(ctx, store.SnapshotRow{Project: "p1", TarSHA: sha, ContentSHA: "c", Actor: "u", CreatedAt: registeredAt}); err != nil {
			t.Fatal(err)
		}
	}

	// 登记已过期、没有 run 引用 → 该回收（含登记行一起清掉）。
	unused := testutil.Hex64("unused-snapshot")
	write(unused, now.Add(-8*24*time.Hour))

	// 有活跃 run 引用 → 必须留下。
	active := testutil.Hex64("active-snapshot")
	write(active, now)
	if _, _, err := st.CreateRun(ctx, store.CreateRunParams{
		ID: "r-active", Project: "p1", Actor: "u1", TarSHA: active, FlagsJSON: "{}",
		IdempotencyKey: "k-active", RequestHash: "rh-active",
	}); err != nil {
		t.Fatal(err)
	}

	// run 已终态（done）→ 不再需要源码，可以回收。
	finished := testutil.Hex64("finished-snapshot")
	write(finished, now.Add(-8*24*time.Hour))
	if _, _, err := st.CreateRun(ctx, store.CreateRunParams{
		ID: "r-done", Project: "p1", Actor: "u1", TarSHA: finished, FlagsJSON: "{}",
		IdempotencyKey: "k-done", RequestHash: "rh-done",
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.FinalizeRun(ctx, "r-done", "queued", 0, []byte(`{"status":"passed"}`)); err != nil {
		t.Fatal(err)
	}

	removed, err := PruneSnapshots(ctx, root, st, SnapshotRetentionWindow, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 2 {
		t.Fatalf("removed = %v, want the unused and the finished snapshot", removed)
	}
	for _, sha := range []string{unused, finished} {
		if _, err := os.Stat(filepath.Join(sourcesDir, sha+".tar")); !os.IsNotExist(err) {
			t.Fatalf("%s must be collected, stat err = %v", sha, err)
		}
		if refs, err := st.SnapshotRefs(ctx, sha); err != nil {
			t.Fatal(err)
		} else if refs != 0 {
			t.Fatalf("%s registry rows = %d, want 0 (rows must be collected with the file)", sha, refs)
		}
	}
	if _, err := os.Stat(filepath.Join(sourcesDir, active+".tar")); err != nil {
		t.Fatalf("snapshot referenced by an active run must be kept: %v", err)
	}

	// 刚登记、还没提交 run：文件必须留着（用户可能过几天才提交）。
	fresh := testutil.Hex64("fresh-registered-snapshot")
	write(fresh, now)
	if _, err := os.Stat(filepath.Join(sourcesDir, fresh+".tar")); err != nil {
		t.Fatalf("freshly registered snapshot must be kept: %v", err)
	}
	removed, err = PruneSnapshots(ctx, root, st, SnapshotRetentionWindow, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, sha := range removed {
		if sha == fresh {
			t.Fatal("freshly registered snapshot must not be collected")
		}
	}
}
