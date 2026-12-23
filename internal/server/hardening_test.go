package server

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MisonL/pve-ci/internal/auth"
	"github.com/MisonL/pve-ci/internal/store"
)

// net/http 自己的错误日志（握手失败、超限请求头）默认写 stderr：生产必须进同一个
// 已脱敏的 server.log，否则错误文本里的凭据/内网地址绕过脱敏出口。
func TestNewHTTPServerLogsErrorsToRedactedWriter(t *testing.T) {
	var buf bytes.Buffer
	srv := NewHTTPServer("127.0.0.1:0", http.NotFoundHandler(), &buf)
	if srv.ErrorLog == nil {
		t.Fatal("ErrorLog must be wired so net/http server errors land in the server log")
	}
	srv.ErrorLog.Printf("TLS handshake error from 192.0.2.9:443: PVEAPIToken=root@pam!ci=abc")
	if !strings.Contains(buf.String(), "TLS handshake error") {
		t.Fatalf("log line missing: %q", buf.String())
	}
	if strings.Contains(buf.String(), "root@pam!ci=abc") {
		t.Fatalf("ErrorLog output must be redacted: %q", buf.String())
	}
	if s2 := NewHTTPServer("127.0.0.1:0", http.NotFoundHandler(), nil); s2.ErrorLog != nil {
		t.Fatal("nil writer must leave ErrorLog unset")
	}
}

// Origin 必须是纯粹的 scheme://host[:port]：带 userinfo/路径/查询/片段、或协议与本次
// 请求不一致（http 侧页面登录 https 服务）都拒绝。IPv6 字面量按方括号规范化比较。
func TestLoginOriginStrictForms(t *testing.T) {
	fx := newServerFx(t)
	body := `{"name":"admin","password":"pw-admin-1"}`
	post := func(host, origin string, useTLS bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/v1/login", strings.NewReader(body))
		req.Host = host
		if useTLS {
			req.TLS = &tls.ConnectionState{}
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		rec := httptest.NewRecorder()
		fx.s.Handler().ServeHTTP(rec, req)
		return rec
	}
	cases := []struct {
		name, host, origin string
		useTLS             bool
		want               int
	}{
		{"userinfo", "ci.example.test", "https://evil@ci.example.test", true, http.StatusForbidden},
		{"path", "ci.example.test", "https://ci.example.test/evil", true, http.StatusForbidden},
		{"query", "ci.example.test", "https://ci.example.test?x=1", true, http.StatusForbidden},
		{"fragment", "ci.example.test", "https://ci.example.test#f", true, http.StatusForbidden},
		{"scheme-mismatch", "ci.example.test", "http://ci.example.test", true, http.StatusForbidden},
		{"plain-request-https-origin", "ci.example.test", "https://ci.example.test", false, http.StatusForbidden},
		{"plain-http-ok", "ci.example.test", "http://ci.example.test", false, http.StatusOK},
		{"ipv6-with-port", "[::1]:8443", "https://[::1]:8443", true, http.StatusOK},
		{"ipv6-no-port", "[::1]", "https://[::1]", true, http.StatusOK},
		{"ipv6-default-port-equal", "[::1]", "https://[::1]:443", true, http.StatusOK},
		{"ipv6-other-port", "[::1]:8443", "https://[::1]:9443", true, http.StatusForbidden},
	}
	for _, tc := range cases {
		rec := post(tc.host, tc.origin, tc.useTLS)
		if rec.Code != tc.want {
			t.Fatalf("%s: got %d %s, want %d", tc.name, rec.Code, rec.Body.String(), tc.want)
		}
	}
	// 只有 Referer 时允许带路径/查询（浏览器导航头本就有完整 URL），但 userinfo/协议仍需一致
	refPost := func(referer string, useTLS bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/v1/login", strings.NewReader(body))
		req.Host = "ci.example.test"
		if useTLS {
			req.TLS = &tls.ConnectionState{}
		}
		req.Header.Set("Referer", referer)
		rec := httptest.NewRecorder()
		fx.s.Handler().ServeHTTP(rec, req)
		return rec
	}
	if rec := refPost("https://ci.example.test/login?next=1", true); rec.Code != http.StatusOK {
		t.Fatalf("same-host referer with query must pass: %d %s", rec.Code, rec.Body.String())
	}
	if rec := refPost("https://user:pw@ci.example.test/login", true); rec.Code != http.StatusForbidden {
		t.Fatalf("referer userinfo must be rejected: %d", rec.Code)
	}
}

// 读 JSON 的报错不得回显解码器细节（偏移、原始片段）：固定文案。
func TestReadJSONErrorIsFixedMessage(t *testing.T) {
	fx := newServerFx(t)
	rec := fx.do("POST", "/v1/admin/users", "", fx.adminPAT(), "", `{"name": "x", "password": "pw-12345678", "orgRole": "runner", oops}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d %s", rec.Code, rec.Body.String())
	}
	var out map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out["message"] != "invalid JSON body" {
		t.Fatalf("message = %q, want fixed text", out["message"])
	}
	if strings.Contains(strings.ToLower(out["message"]), "offset") ||
		strings.Contains(strings.ToLower(out["message"]), "invalid character") {
		t.Fatalf("decoder detail leaked: %v", out)
	}
}

// 项目不存在：提交与快照上传都按 404 处理（与其它项目级端点同口径）。
func TestUnknownProjectRejectedOnSubmitAndUpload(t *testing.T) {
	fx := newServerFx(t)
	admin := fx.adminPAT()
	if rec := fx.do("POST", "/v1/runs", "", admin, "k-ghost", fmt.Sprintf(`{"project":"ghost","tarSha":%q,"configSha":%q}`, testSHA("tar1"), testSHA("cfg1"))); rec.Code != http.StatusNotFound {
		t.Fatalf("submit unknown project: %d %s", rec.Code, rec.Body.String())
	}
	req := httptest.NewRequest("POST", "/v1/source-snapshots", bytes.NewReader([]byte("not-a-tar")))
	req.Header.Set("Content-Type", "application/x-tar")
	req.Header.Set("X-Project", "ghost")
	req.Header.Set("Authorization", "Bearer "+admin)
	rec := httptest.NewRecorder()
	fx.s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("upload unknown project: %d %s", rec.Code, rec.Body.String())
	}
}

// 成员被移除后，其项目 PAT 不得再上传快照（store 事务内复核）。
func TestSnapshotUploadRefusedAfterMembershipRemoved(t *testing.T) {
	fx := newServerFx(t)
	u, err := fx.auth.CreateUser(t.Context(), "devup", "pw-devup-1234", "runner")
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.st.AddMember(t.Context(), "p1", u, "runner"); err != nil {
		t.Fatal(err)
	}
	// 先以项目 admin 身份签发 runner PAT（签发规则要求签发者是项目 admin），再移除成员关系
	if err := fx.st.AddMember(t.Context(), "p1", u, "admin"); err != nil {
		t.Fatal(err)
	}
	sub := &auth.Subject{ID: u, Name: "devup", OrgRole: "runner"}
	_, pat, err := fx.auth.CreateToken(t.Context(), sub, "p1", "runner", 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.st.RemoveMember(t.Context(), "p1", u); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/v1/source-snapshots", bytes.NewReader([]byte("x")))
	req.Header.Set("Content-Type", "application/x-tar")
	req.Header.Set("X-Project", "p1")
	req.Header.Set("Authorization", "Bearer "+pat)
	rec := httptest.NewRecorder()
	fx.s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("removed member upload: %d %s", rec.Code, rec.Body.String())
	}
}

// 加成员指向不存在的账号：422 unknown_user（不得凭空造出成员行）。
func TestAddMemberUnknownUser(t *testing.T) {
	fx := newServerFx(t)
	admin := fx.adminPAT()
	rec := fx.do("POST", "/v1/projects/p1/members", "", admin, "", `{"userId":"ghost","role":"viewer"}`)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "unknown_user") {
		t.Fatalf("unknown user: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := fx.st.ProjectRole(t.Context(), "ghost", "p1"); err == nil {
		t.Fatal("ghost user got project membership")
	}
	rec = fx.do("POST", "/v1/projects/p1/members", "", admin, "", `{"userId":"","role":"viewer"}`)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("empty userId: %d %s", rec.Code, rec.Body.String())
	}
	// 停用账号也不能被加成成员
	u, err := fx.auth.CreateUser(t.Context(), "offup", "pw-offup-1234", "runner")
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.st.SetUserStatus(t.Context(), u, "disabled"); err != nil {
		t.Fatal(err)
	}
	rec = fx.do("POST", "/v1/projects/p1/members", "", admin, "", `{"userId":"`+u+`","role":"viewer"}`)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("disabled user: %d %s", rec.Code, rec.Body.String())
	}
}

// org 角色（降级后为 maintainer）的 runner PAT 在项目里被显式降为 viewer 时：
// 读放行，管成员/发布配置/提交一律按项目 viewer 拒绝（成员关系是上限，spec §12.1）。
func TestOrgPATRoleCeilingWithinProject(t *testing.T) {
	fx := newServerFx(t)
	ctx := t.Context()
	// 组织级 PAT 只能由 org admin 签发：先以 admin 身份签发，再把账号降为 maintainer
	u, err := fx.auth.CreateUser(ctx, "mt", "pw-mt-1234567", "admin")
	if err != nil {
		t.Fatal(err)
	}
	sub := &auth.Subject{ID: u, Name: "mt", OrgRole: "admin"}
	_, pat, err := fx.auth.CreateToken(ctx, sub, "", "runner", 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.st.SetUserOrgRole(ctx, u, "maintainer"); err != nil {
		t.Fatal(err)
	}
	if err := fx.st.AddMember(ctx, "p1", u, "viewer"); err != nil {
		t.Fatal(err)
	}
	if rec := fx.do("GET", "/v1/runs?project=p1", "", pat, "", ""); rec.Code != http.StatusOK {
		t.Fatalf("org maintainer as project viewer must still read: %d %s", rec.Code, rec.Body.String())
	}
	if rec := fx.do("POST", "/v1/projects/p1/members", "", pat, "", `{"userId":"`+fx.adminID+`","role":"viewer"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("project viewer must not manage members: %d %s", rec.Code, rec.Body.String())
	}
	if rec := fx.do("POST", "/v1/projects/p1/ci-configs", "", pat, "", `{"schemaVersion":2}`); rec.Code != http.StatusForbidden {
		t.Fatalf("project viewer must not publish config: %d %s", rec.Code, rec.Body.String())
	}
	// 提交同理：runner 及以上
	if rec := fx.do("POST", "/v1/runs", "", pat, "k-mt", fmt.Sprintf(`{"project":"p1","tarSha":%q,"configSha":%q}`, testSHA("tar1"), testSHA("cfg1"))); rec.Code != http.StatusForbidden {
		t.Fatalf("project viewer must not submit: %d %s", rec.Code, rec.Body.String())
	}
}

// store 侧事务复核在 HTTP 判权之后仍然生效：把 actor 的 org 角色当场降级后，
// 同一请求（同一 subject 快照）不得再改成员。
func TestStoreGuardOverridesStaleSubject(t *testing.T) {
	fx := newServerFx(t)
	ctx := t.Context()
	u, err := fx.auth.CreateUser(ctx, "stale", "pw-stale-1234", "admin")
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.st.AddMember(ctx, "p2", u, "maintainer"); err != nil {
		t.Fatal(err)
	}
	// 直接用 store 走一次带 actor 的写入（org admin 身份）
	err = fx.st.AddMemberChecked(ctx, store.ProjectActor{ProjectID: "p1", ActorID: u, OrgAdmin: true}, fx.adminID, "viewer")
	if err != nil {
		t.Fatalf("org admin add member: %v", err)
	}
	// 降级为 runner 后仍自称 OrgAdmin：store 必须以当前 org_role 为准
	if err := fx.st.SetUserOrgRole(ctx, u, "runner"); err != nil {
		t.Fatal(err)
	}
	err = fx.st.AddMemberChecked(ctx, store.ProjectActor{ProjectID: "p2", ActorID: u, OrgAdmin: true}, "ghost", "viewer")
	if !errors.Is(err, store.ErrForbiddenActor) {
		t.Fatalf("demoted actor must be refused in-tx: %v", err)
	}
}
