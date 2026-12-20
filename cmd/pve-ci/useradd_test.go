package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/MisonL/pve-ci/internal/store"
)

// 全局 --state-dir 收口后，子命令不能再依赖自己注册的 --state-dir：
// `user add --offline` 必须走 PVE_CI_STATE_DIR（install.md 的首个管理员引导命令）。
func TestUserAddOfflineUsesEnvStateDir(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PVE_CI_STATE_DIR", dir)
	ctx := context.Background()
	st, err := store.Open(filepath.Join(dir, "ci.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	pw, err := os.CreateTemp(t.TempDir(), "pw")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pw.WriteString("pw-admin-123\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := pw.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	old := os.Stdin
	os.Stdin = pw
	defer func() { os.Stdin = old; _ = pw.Close() }()

	var code int
	out := captureStderr(t, func() {
		code = runUser([]string{"add", "--offline", "--name", "admin", "--org", "admin"})
	})
	if code != 0 {
		t.Fatalf("user add --offline exit=%d, stderr=%q", code, out)
	}
	st2, err := store.Open(filepath.Join(dir, "ci.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	u, err := st2.GetUserByName(ctx, "admin")
	if err != nil || u.OrgRole != "admin" {
		t.Fatalf("admin not created: %v %+v", err, u)
	}
}
