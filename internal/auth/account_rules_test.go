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
	id, err := a.CreateUser(context.Background(), "svc-ci", "password-123", "runner")
	if err != nil {
		t.Fatalf("valid account rejected: %v", err)
	}
	if id == "" {
		t.Fatal("CreateUser returned empty id")
	}
	if tok, csrf, lerr := a.Login(context.Background(), "svc-ci", "password-123", "rule-test", "127.0.0.1"); lerr != nil || tok == "" || csrf == "" {
		t.Fatalf("created account cannot log in: tok=%q csrf=%q err=%v", tok, csrf, lerr)
	}
}

// 用户名来自请求体（最大 4MiB）。此前长度守卫排在限流分支之后：第 11 次尝试
// 走 !rateOK → auditLogin，超长名字被原样写进永久表 audit_log.actor。
// 超长名字在 Login 里根本不可能命中账号，必须在进限流/审计/内存表之前拒绝。
func TestLoginOversizedNameRejectedBeforeAudit(t *testing.T) {
	ctx := context.Background()
	st := openRuleStore(t)
	a := auth.NewLocal(st, nil)
	name := strings.Repeat("A", auth.MaxUserNameLen+1)
	for i := 0; i < 12; i++ {
		if _, _, err := a.Login(ctx, name, "password-123", "rule-test", "192.0.2.60"); !errors.Is(err, auth.ErrBadCredentials) {
			t.Fatalf("attempt %d: err = %v, want ErrBadCredentials", i, err)
		}
	}
	rows, err := st.ListAudit(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("audit rows = %d, want 0 (oversized names must not be recorded)", len(rows))
	}
	// 守卫不能顺带把正常的失败审计关掉。
	if _, _, err := a.Login(ctx, "nosuchuser", "password-123", "rule-test", "192.0.2.60"); !errors.Is(err, auth.ErrBadCredentials) {
		t.Fatalf("normal attempt err = %v, want ErrBadCredentials", err)
	}
	rows, err = st.ListAudit(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Action != "login_failed" {
		t.Fatalf("audit rows = %+v, want one login_failed", rows)
	}
}
