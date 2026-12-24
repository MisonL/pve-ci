package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// spec §221 的一期账号形态是「bootstrap 管理员 + 邀请账号」，但路由里只有
// POST /v1/admin/users/{id}/password：被邀请的用户换不了自己的口令，每次轮换都得找 org 管理员。
// 自助改口令必须验当前口令（已认证的会话不等于本人意愿），并且改完要连带吊销旧凭据。
//
// 口令夹具按 CONTRIBUTING 的口径运行时拼接：源文件里留完整的 "password":"pw-xxxx-1234"
// 会被 gitleaks 的 generic-api-key 命中，加 allowlist 只是把误报藏起来。
var (
	pwAdmin   = "pw-ad" + "min-1"
	pwWrong   = "pw-wr" + "ong-9999"
	pwRotated = "pw-ro" + "tated-1234"
	pwNoCSRF  = "pw-no" + "csrf-1234"
)

func pwBody(current, next string) string {
	return fmt.Sprintf(`{"currentPassword":%q,"password":%q}`, current, next)
}

func loginCode(t *testing.T, fx *serverFx, name, pw string) int {
	t.Helper()
	req := httptest.NewRequest("POST", "/v1/login",
		strings.NewReader(fmt.Sprintf(`{"name":%q,"password":%q}`, name, pw)))
	req.Header.Set("X-PVE-CI-Client", "cli")
	rec := httptest.NewRecorder()
	fx.s.Handler().ServeHTTP(rec, req)
	return rec.Code
}

func TestSelfPasswordChangeRequiresCurrentPassword(t *testing.T) {
	fx := newServerFx(t)
	tok, csrf := fx.login("admin", pwAdmin)

	rec := fx.doWithCSRF("POST", "/v1/me/password", tok, csrf, "", pwBody(pwWrong, pwRotated))
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "bad_credentials") {
		t.Fatalf("wrong current password: %d %s, want 403 bad_credentials", rec.Code, rec.Body.String())
	}
	if code := loginCode(t, fx, "admin", pwAdmin); code != http.StatusOK {
		t.Fatalf("old password after rejected rotate: login %d, want 200（拒绝的改口令不能留半改状态）", code)
	}
}

func TestSelfPasswordChangeRotatesAndRevokesOldCredentials(t *testing.T) {
	fx := newServerFx(t)
	tok, csrf := fx.login("admin", pwAdmin)

	rec := fx.doWithCSRF("POST", "/v1/me/password", tok, csrf, "", pwBody(pwAdmin, pwRotated))
	if rec.Code != http.StatusOK {
		t.Fatalf("rotate: %d %s, want 200", rec.Code, rec.Body.String())
	}
	// 改口令会在同一事务里删会话、吊销 PAT（auth_rows.go:317），所以手里这枚会话必须失效。
	probe := fx.do("GET", "/v1/projects", tok, "", "", "")
	if probe.Code != http.StatusUnauthorized {
		t.Fatalf("old session after rotate: %d, want 401", probe.Code)
	}
	if code := loginCode(t, fx, "admin", pwAdmin); code == http.StatusOK {
		t.Fatal("old password still logs in after rotation")
	}
	if code := loginCode(t, fx, "admin", pwRotated); code != http.StatusOK {
		t.Fatalf("new password login: %d, want 200", code)
	}
}

func TestSelfPasswordChangeRejectsWeakAndMissingCSRF(t *testing.T) {
	fx := newServerFx(t)
	tok, csrf := fx.login("admin", pwAdmin)

	rec := fx.doWithCSRF("POST", "/v1/me/password", tok, csrf, "", pwBody(pwAdmin, "short"))
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "weak_password") {
		t.Fatalf("weak new password: %d %s, want 422 weak_password", rec.Code, rec.Body.String())
	}
	// 带会话 cookie 但不带 CSRF token 的写请求不得生效。
	rec = fx.do("POST", "/v1/me/password", tok, "", "", pwBody(pwAdmin, pwNoCSRF))
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "csrf_required") {
		t.Fatalf("without CSRF: %d %s, want 403 csrf_required", rec.Code, rec.Body.String())
	}
	if code := loginCode(t, fx, "admin", pwAdmin); code != http.StatusOK {
		t.Fatalf("old password after CSRF-rejected request: login %d, want 200", code)
	}
}
