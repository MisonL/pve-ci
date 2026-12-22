package auth_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MisonL/pve-ci/internal/auth"
	"github.com/MisonL/pve-ci/internal/store"
)

func openRuleStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// 口令强度只在 server 的 HTTP 入口校验过，`pve-ci user add --offline`（install.md 的首个
// 管理员引导）与 ChangePassword 走的是另一条路：弱口令账号能建出来，之后没人拦得住。
// 规则必须落在 CreateUser/ChangePassword 本身，任何调用方都继承。
func TestCreateUserRejectsWeakPassword(t *testing.T) {
	a := auth.NewLocal(openRuleStore(t), nil)
	_, err := a.CreateUser(context.Background(), "admin", "short", "admin")
	if !errors.Is(err, auth.ErrWeakPassword) {
		t.Fatalf("err = %v, want ErrWeakPassword", err)
	}
}

// 账号名超过登录侧的上限（auth 用 len(name) > maxUserNameLen 一律按坏凭据拒绝）
// 时，建号成功但那个账号永远登不进去。建号侧必须同口径拒绝。
func TestCreateUserRejectsOverlongName(t *testing.T) {
	a := auth.NewLocal(openRuleStore(t), nil)
	name := strings.Repeat("a", auth.MaxUserNameLen+1)
	_, err := a.CreateUser(context.Background(), name, "password-123", "admin")
	if !errors.Is(err, auth.ErrBadUserName) {
		t.Fatalf("err = %v, want ErrBadUserName", err)
	}
	if _, err := a.CreateUser(context.Background(), "", "password-123", "admin"); !errors.Is(err, auth.ErrBadUserName) {
		t.Fatalf("empty name err = %v, want ErrBadUserName", err)
	}
}

func TestChangePasswordRejectsWeakPassword(t *testing.T) {
	ctx := context.Background()
	st := openRuleStore(t)
	a := auth.NewLocal(st, nil)
	id, err := a.CreateUser(ctx, "admin", "password-123", "admin")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.ChangePassword(ctx, id, "short"); !errors.Is(err, auth.ErrWeakPassword) {
		t.Fatalf("err = %v, want ErrWeakPassword", err)
	}
	// 拒绝必须发生在写库之前：口令弱的账号不能被顺手改掉哈希。
	if _, _, err := a.Login(ctx, "admin", "password-123", "rule-test", "127.0.0.1"); err != nil {
		t.Fatalf("old password must still work: %v", err)
	}
}

// 合规的账号名/口令照常能建（规则不能过严到把首装挡住）。
func TestCreateUserAcceptsValidAccount(t *testing.T) {
	a := auth.NewLocal(openRuleStore(t), nil)
	if _, err := a.CreateUser(context.Background(), "svc-ci", "password-123", "runner"); err != nil {
		t.Fatalf("valid account rejected: %v", err)
	}
}
