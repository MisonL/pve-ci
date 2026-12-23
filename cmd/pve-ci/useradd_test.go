package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MisonL/pve-ci/internal/auth"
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

func feedStdin(t *testing.T, s string) {
	t.Helper()
	pw, err := os.CreateTemp(t.TempDir(), "pw")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pw.WriteString(s); err != nil {
		t.Fatal(err)
	}
	if _, err := pw.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	old := os.Stdin
	os.Stdin = pw
	t.Cleanup(func() { os.Stdin = old; _ = pw.Close() })
}

// `user add --offline` 是首装管理员引导路径，此前不做口令长度校验（server HTTP 入口
// 有 8 位下限，离线路径没有）：弱口令账号能直接写进库。规则与 server 同源（auth.MinPasswordLen）。
func TestUserAddOfflineRejectsWeakPassword(t *testing.T) {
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

	feedStdin(t, "short\n")
	var code int
	out := captureStderr(t, func() {
		code = runUser([]string{"add", "--offline", "--name", "admin", "--org", "admin"})
	})
	if code != 30 {
		t.Fatalf("weak password exit=%d, want 30 (stderr=%s)", code, out)
	}
	if !strings.Contains(out, "8") {
		t.Fatalf("stderr must state the minimum length: %s", out)
	}
	st2, err := store.Open(filepath.Join(dir, "ci.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	if _, err := st2.GetUserByName(ctx, "admin"); err == nil {
		t.Fatal("weak-password account was created")
	}
}

// 与登录侧同口径：超过 auth.MaxUserNameLen 的账号名建出来永远登不上，必须本地拒。
func TestUserAddOfflineRejectsOverlongName(t *testing.T) {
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

	feedStdin(t, "pw-admin-123\n")
	var code int
	out := captureStderr(t, func() {
		code = runUser([]string{"add", "--offline", "--name", strings.Repeat("n", auth.MaxUserNameLen+1), "--org", "admin"})
	})
	if code == 0 {
		t.Fatalf("overlong name accepted; stderr=%s", out)
	}
}

// R3-CLI：`user add --offline` 的永久失败（账号重名、角色/口令不合体）必须退 30，
// 与 HTTP 路径同口径；此前一律退 20（infra、可重试），调度器会反复重投一个
// 永远不会变好的命令。重名走的是 users 唯一索引，是真实的存储层输入冲突。
func TestUserAddOfflinePermanentFailureIsSchemaExit(t *testing.T) {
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

	feedStdin(t, "pw-first-123\n")
	if code := runUser([]string{"add", "--offline", "--name", "dup1", "--org", "runner"}); code != 0 {
		t.Fatalf("first offline add: exit = %d", code)
	}
	feedStdin(t, "pw-second-123\n")
	var code int
	out := captureStderr(t, func() {
		code = runUser([]string{"add", "--offline", "--name", "dup1", "--org", "runner"})
	})
	if code != 30 {
		t.Fatalf("duplicate name: exit = %d, want 30; stderr=%s", code, out)
	}
}

// 弱口令同样是永久失败：离线路径不能在 auth 校验之前就退 20。
func TestUserAddOfflineWeakPasswordIsSchemaExit(t *testing.T) {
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
	feedStdin(t, "short\n")
	var code int
	out := captureStderr(t, func() {
		code = runUser([]string{"add", "--offline", "--name", "weak1", "--org", "runner"})
	})
	if code != 30 {
		t.Fatalf("weak password: exit = %d, want 30; stderr=%s", code, out)
	}
}
