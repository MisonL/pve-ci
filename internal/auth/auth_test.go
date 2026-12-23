package auth_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/auth"
	"github.com/MisonL/pve-ci/internal/store"
)

type testClock struct{ t time.Time }

func (c *testClock) now() time.Time          { return c.t }
func (c *testClock) Advance(d time.Duration) { c.t = c.t.Add(d) }

func newAuth(t *testing.T) (*auth.Authenticator, *testClock) {
	a, _, clk := newAuthStore(t)
	return a, clk
}

func newAuthStore(t *testing.T) (*auth.Authenticator, *store.Store, *testClock) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(t.TempDir()+"/state.db", store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	clk := &testClock{t: time.Unix(1781000000, 0)}
	a := auth.NewLocal(st, clk.now)
	if _, err := a.CreateUser(ctx, "admin", "pw-admin-12", "admin"); err != nil {
		t.Fatal(err)
	}
	return a, st, clk
}

// maintainer 是项目级角色，不能当组织角色建账号：CreateUser 以前只看 RoleRank != 0，
// 建出来的账号 org 权限全为 false，登进去什么都干不了。
func TestCreateUserRejectsProjectOnlyRole(t *testing.T) {
	a, _ := newAuth(t)
	ctx := context.Background()
	for _, role := range []string{"maintainer", "superuser", ""} {
		if _, err := a.CreateUser(ctx, "u_"+role, "pw", role); !errors.Is(err, auth.ErrForbidden) {
			t.Fatalf("role=%q err=%v, want ErrForbidden", role, err)
		}
	}
}

func TestSessionRevocationPaths(t *testing.T) {
	a, clk := newAuth(t)
	ctx := context.Background()
	adminTok, csrf, err := a.Login(ctx, "admin", "pw-admin-12", "ua", "192.0.2.5")
	if err != nil || csrf == "" {
		t.Fatalf("%v %v", csrf, err)
	}
	if _, err := a.Authenticate(ctx, adminTok, ""); err != nil {
		t.Fatal(err)
	}
	clk.Advance(3 * time.Hour)
	if _, err := a.Authenticate(ctx, adminTok, ""); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("idle expiry: %v", err)
	}
	adminTok, _, _ = a.Login(ctx, "admin", "pw-admin-12", "ua", "192.0.2.5")
	clk.Advance(13 * time.Hour)
	if _, err := a.Authenticate(ctx, adminTok, ""); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("absolute expiry: %v", err)
	}
	adminTok, _, _ = a.Login(ctx, "admin", "pw-admin-12", "ua", "192.0.2.5")
	bobID, err := a.CreateUser(ctx, "bob", "pw-bob-1234", "runner")
	if err != nil {
		t.Fatal(err)
	}
	bobTok, _, err := a.Login(ctx, "bob", "pw-bob-1234", "ua", "192.0.2.6")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.DisableUser(ctx, bobID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Authenticate(ctx, bobTok, ""); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatal("disabled user's session must fail")
	}
	if _, err := a.Authenticate(ctx, adminTok, ""); err != nil {
		t.Fatal("admin must stay logged in")
	}
	if err := a.ChangePassword(ctx, bobID, "pw-bob-5678"); !errors.Is(err, auth.ErrForbidden) {
		t.Fatalf("disabled user cannot change password: %v", err)
	}
	if err := a.Logout(ctx, adminTok); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Authenticate(ctx, adminTok, ""); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatal("logout must revoke session")
	}
}

func TestPATCeilingDisableAndDualCreds(t *testing.T) {
	a, _ := newAuth(t)
	ctx := context.Background()
	runner := &auth.Subject{ID: "u_r", Name: "r", OrgRole: "runner"}
	if _, _, err := a.CreateToken(ctx, runner, "p1", "admin", time.Hour); !errors.Is(err, auth.ErrForbidden) {
		t.Fatalf("ceiling: %v", err)
	}
	admin := &auth.Subject{ID: "u_admin", Name: "admin", OrgRole: "admin"}
	_, plain, err := a.CreateToken(ctx, admin, "p1", "runner", 90*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Authenticate(ctx, "", plain); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Authenticate(ctx, "sess", plain); !errors.Is(err, auth.ErrAmbiguousCredentials) {
		t.Fatalf("dual creds: %v", err)
	}
	uid, err := a.CreateUser(ctx, "carol", "pw-carol-12", "runner")
	if err != nil {
		t.Fatal(err)
	}
	ctok, _, err := a.Login(ctx, "carol", "pw-carol-12", "ua", "192.0.2.7")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.ChangePassword(ctx, uid, "pw-carol-34"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Authenticate(ctx, ctok, ""); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatal("password change must revoke sessions")
	}
	_, cplain, err := a.CreateToken(ctx, admin, "p1", "viewer", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.DisableUser(ctx, "u_admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Authenticate(ctx, "", cplain); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatal("disabled owner's PAT must fail")
	}
}

// spec：PAT 必须支持过期。过期后 Authenticate 必须当未认证处理（吊销另有测试）。
func TestExpiredPATTreatedUnauthenticated(t *testing.T) {
	a, clk := newAuth(t)
	ctx := context.Background()
	admin := &auth.Subject{ID: "u_admin", Name: "admin", OrgRole: "admin"}
	_, plain, err := a.CreateToken(ctx, admin, "p1", "runner", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Authenticate(ctx, "", plain); err != nil {
		t.Fatalf("fresh PAT must authenticate: %v", err)
	}
	clk.Advance(2 * time.Hour)
	if _, err := a.Authenticate(ctx, "", plain); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("expired PAT must be unauthenticated, got %v", err)
	}
}

func TestCheckCSRFMatchesSession(t *testing.T) {
	a, _ := newAuth(t)
	ctx := context.Background()
	tok, csrf, err := a.Login(ctx, "admin", "pw-admin-12", "ua", "192.0.2.5")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.CheckCSRF(ctx, tok, csrf); err != nil {
		t.Fatalf("valid csrf: %v", err)
	}
	if err := a.CheckCSRF(ctx, tok, "wrong"); err == nil {
		t.Fatal("wrong csrf must fail")
	}
	if err := a.CheckCSRF(ctx, "", csrf); err == nil {
		t.Fatal("missing session must fail")
	}
}

// 登录失败审计按 IP 每分钟至多一行：不能靠反复登录失败刷爆审计表。
func TestLoginFailureAuditRateLimited(t *testing.T) {
	a, st, clk := newAuthStore(t)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if _, _, err := a.Login(ctx, "admin", "wrong", "ua", "192.0.2.9"); !errors.Is(err, auth.ErrBadCredentials) {
			t.Fatalf("want bad credentials, got %v", err)
		}
	}
	if n, _ := st.CountAudit(ctx, "login_failed"); n != 1 {
		t.Fatalf("login_failed rows = %d, want 1 per IP per minute", n)
	}
	clk.Advance(2 * time.Minute)
	if _, _, err := a.Login(ctx, "admin", "wrong", "ua", "192.0.2.9"); !errors.Is(err, auth.ErrBadCredentials) {
		t.Fatalf("want bad credentials, got %v", err)
	}
	if n, _ := st.CountAudit(ctx, "login_failed"); n != 2 {
		t.Fatalf("after window rows = %d, want 2", n)
	}
	if _, _, err := a.Login(ctx, "admin", "wrong", "ua", "192.0.2.9"); !errors.Is(err, auth.ErrBadCredentials) {
		t.Fatalf("want bad credentials, got %v", err)
	}
	if n, _ := st.CountAudit(ctx, "login_failed"); n != 2 {
		t.Fatalf("same-minute failure must not add a row: %d", n)
	}
}

// spec §25.3 签发上限：PAT 自身角色是硬上限，项目 PAT 只能在本项目内签发，
// 组织级 PAT 只有仍为 org admin 才能签发。
func TestProjectPATIssuanceCappedByTokenRole(t *testing.T) {
	a, _ := newAuth(t)
	ctx := context.Background()
	admin := &auth.Subject{ID: "u_admin", Name: "admin", OrgRole: "admin"}
	_, plain, err := a.CreateToken(ctx, admin, "p1", "maintainer", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	sub, err := a.Authenticate(ctx, "", plain)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.CreateToken(ctx, sub, "p1", "viewer", time.Hour); !errors.Is(err, auth.ErrForbidden) {
		t.Fatalf("maintainer PAT must not issue tokens (project admin only): %v", err)
	}
	// project admin 的 PAT 可以在本项目内低于自身角色签发。
	_, adminPlain, err := a.CreateToken(ctx, admin, "p1", "admin", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	adminSub, err := a.Authenticate(ctx, "", adminPlain)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.CreateToken(ctx, adminSub, "p1", "viewer", time.Hour); err != nil {
		t.Fatalf("project admin PAT may issue below its role in-project: %v", err)
	}
	if _, _, err := a.CreateToken(ctx, adminSub, "p2", "viewer", time.Hour); !errors.Is(err, auth.ErrForbidden) {
		t.Fatalf("project PAT must not issue for another project: %v", err)
	}
	if _, _, err := a.CreateToken(ctx, adminSub, "p1", "admin", time.Hour); err != nil {
		t.Fatalf("project admin PAT may issue project admin in-project: %v", err)
	}
	_, orgPlain, err := a.CreateToken(ctx, admin, "", "viewer", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	orgSub, err := a.Authenticate(ctx, "", orgPlain)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.CreateToken(ctx, orgSub, "", "admin", time.Hour); !errors.Is(err, auth.ErrForbidden) {
		t.Fatalf("org PAT below admin must not issue tokens: %v", err)
	}
}

// 组织级低权限 PAT 不得跨到项目维度签出 project admin：持者本身是 org admin
// 且是该项目的 project admin，唯一能拦住它的只有「PAT 自身角色是硬上限」。
func TestOrgViewerPATCannotMintProjectAdminToken(t *testing.T) {
	a, st, _ := newAuthStore(t)
	ctx := context.Background()
	if err := st.CreateProject(ctx, "p1", "P1"); err != nil {
		t.Fatal(err)
	}
	admin, err := st.GetUserByName(ctx, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AddMember(ctx, "p1", admin.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	issuer := &auth.Subject{ID: admin.ID, Name: admin.Name, OrgRole: admin.OrgRole}
	if _, _, err := a.CreateToken(ctx, issuer, "p1", "admin", time.Hour); err != nil {
		t.Fatalf("org admin who is project admin may mint project admin PAT: %v", err)
	}
	_, viewerPlain, err := a.CreateToken(ctx, issuer, "", "viewer", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	viewerSub, err := a.Authenticate(ctx, "", viewerPlain)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.CreateToken(ctx, viewerSub, "p1", "admin", time.Hour); !errors.Is(err, auth.ErrForbidden) {
		t.Fatalf("org viewer PAT must not mint a project admin token: %v", err)
	}
}

// 锁定必须按（用户名, IP）计：只按用户名时，任何人失败 5 次就能把真实用户锁在门外。
func TestLockoutIsPerNameAndIP(t *testing.T) {
	a, _ := newAuth(t)
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		if _, _, err := a.Login(ctx, "admin", "wrong", "ua", "192.0.2.9"); !errors.Is(err, auth.ErrBadCredentials) {
			t.Fatalf("failure %d: %v", i, err)
		}
	}
	if _, _, err := a.Login(ctx, "admin", "pw-admin-12", "ua", "192.0.2.9"); !errors.Is(err, auth.ErrLocked) {
		t.Fatalf("same IP must stay locked, got %v", err)
	}
	// 另一个 IP 的正确登录不受影响。
	if _, _, err := a.Login(ctx, "admin", "pw-admin-12", "ua", "192.0.2.10"); err != nil {
		t.Fatalf("other IP must not inherit the lockout: %v", err)
	}
}

// R3：项目 PAT 不得签发组织级凭据——凭据一旦能跳出自己绑定的项目去铸 org 令牌，
// 「令牌绑定项目」就形同虚设（spec §12.3：agent 不能提升自己的权限）。
// HTTP 侧没有 org 签发路由，但 auth.CreateToken 是 CLI/内部路径的唯一授权收口。
func TestProjectPATCannotMintOrgToken(t *testing.T) {
	a, st, _ := newAuthStore(t)
	ctx := context.Background()
	if err := st.CreateProject(ctx, "p1", "P1"); err != nil {
		t.Fatal(err)
	}
	admin, err := st.GetUserByName(ctx, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AddMember(ctx, "p1", admin.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	session := &auth.Subject{ID: admin.ID, Name: admin.Name, OrgRole: admin.OrgRole}
	_, patPlain, err := a.CreateToken(ctx, session, "p1", "admin", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	patSub, err := a.Authenticate(ctx, "", patPlain)
	if err != nil {
		t.Fatal(err)
	}
	if patSub.TokenProject != "p1" {
		t.Fatalf("fixture: TokenProject = %q, want p1", patSub.TokenProject)
	}
	if _, _, err := a.CreateToken(ctx, patSub, "", "viewer", time.Hour); !errors.Is(err, auth.ErrForbidden) {
		t.Fatalf("project PAT must not mint an org-level token: %v", err)
	}
	// 同项目内继续签发不受影响（链式授权是 spec 允许的，只要不越角色上限）。
	if _, _, err := a.CreateToken(ctx, patSub, "p1", "viewer", time.Hour); err != nil {
		t.Fatalf("project PAT may still mint same-project tokens: %v", err)
	}
}
