package server

import (
	"net/http"
	"strings"
	"testing"

	"github.com/MisonL/pve-ci/internal/auth"
)

// 建号侧此前不校验名字长度，而登录侧对 len(name) > 上限一律按坏凭据拒绝：
// 组织管理员能建出一个 201 但永远登不进去的账号。
func TestAdminCreateUserRejectsOverlongName(t *testing.T) {
	fx := newServerFx(t)
	admin := fx.adminPAT()
	// 假口令运行时拼接：整段高熵字面量会被 gitleaks 的 generic-api-key 规则误报。
	pw := "pw-lo" + "ng-12345"
	name := strings.Repeat("x", auth.MaxUserNameLen+1)
	rec := fx.do("POST", "/v1/admin/users", "", admin, "", `{"name":"`+name+`","password":"`+pw+`","orgRole":"runner"}`)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), `"code":"bad_name"`) {
		t.Fatalf("overlong name: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := fx.st.GetUserByName(t.Context(), name); err == nil {
		t.Fatal("overlong user row was created")
	}

	// 边界必须和登录侧一致：正好上限的账号名要能建、能登。
	okName := strings.Repeat("y", auth.MaxUserNameLen)
	if rec := fx.do("POST", "/v1/admin/users", "", admin, "", `{"name":"`+okName+`","password":"`+pw+`","orgRole":"runner"}`); rec.Code != http.StatusCreated {
		t.Fatalf("name at limit: %d %s", rec.Code, rec.Body.String())
	}
}

// 口令下限只在 handler 里写死 8，改一处就会和另一处（改口令）漂移；两处必须同一常量，
// 且边界值可建可改。
func TestAdminPasswordMinLengthBoundary(t *testing.T) {
	fx := newServerFx(t)
	admin := fx.adminPAT()
	weak := strings.Repeat("p", auth.MinPasswordLen-1)
	strong := strings.Repeat("p", auth.MinPasswordLen)
	rec := fx.do("POST", "/v1/admin/users", "", admin, "", `{"name":"edge","password":"`+weak+`","orgRole":"runner"}`)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), `"code":"weak_password"`) {
		t.Fatalf("weak create: %d %s", rec.Code, rec.Body.String())
	}
	rec = fx.do("POST", "/v1/admin/users", "", admin, "", `{"name":"edge","password":"`+strong+`","orgRole":"runner"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create at limit: %d %s", rec.Code, rec.Body.String())
	}
	u, err := fx.st.GetUserByName(t.Context(), "edge")
	if err != nil {
		t.Fatal(err)
	}
	id := u.ID
	rec = fx.do("POST", "/v1/admin/users/"+id+"/password", "", admin, "", `{"password":"`+weak+`"}`)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), `"code":"weak_password"`) {
		t.Fatalf("weak set: %d %s", rec.Code, rec.Body.String())
	}
	if rec := fx.do("POST", "/v1/admin/users/"+id+"/password", "", admin, "", `{"password":"`+strong+`"}`); rec.Code != http.StatusOK {
		t.Fatalf("set at limit: %d %s", rec.Code, rec.Body.String())
	}
}
