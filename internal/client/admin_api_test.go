package client_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MisonL/pve-ci/internal/client"
)

// 账号管理端点（列表/停用/重置口令）在 server 侧已有路由，客户端方法必须按同一路径
// 形状走，并把 id 当单个路径段转义（含 "/" 的 id 不能改写路由）。
func TestAdminUserEndpoints(t *testing.T) {
	var got []string
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// EscapedPath：要断言的是客户端实际发出的转义，不是服务端解码后的路径。
		got = append(got, r.Method+" "+r.URL.EscapedPath())
		buf := make([]byte, r.ContentLength)
		if r.ContentLength > 0 {
			_, _ = r.Body.Read(buf)
		}
		bodies = append(bodies, string(buf))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"id":"u1","name":"admin"}]`))
	}))
	defer srv.Close()
	c, err := client.New(client.Config{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := c.ListUsers(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DisableUser(ctx, "u 1/2"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SetUserPassword(ctx, "u1", "new-password-123"); err != nil {
		t.Fatal(err)
	}
	want := []string{"GET /v1/admin/users", "POST /v1/admin/users/u%201%2F2/disable", "POST /v1/admin/users/u1/password"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("requests = %v, want %v", got, want)
	}
	if !strings.Contains(bodies[2], "new-password-123") {
		t.Fatalf("password body = %q", bodies[2])
	}
}

// run 列表要能把 limit 带给 server（--limit），未指定时不带参数、由服务端按默认值走。
func TestListRunsLimitParam(t *testing.T) {
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()
	c, err := client.New(client.Config{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := c.ListRuns(ctx, "p1", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ListRuns(ctx, "p1", 7); err != nil {
		t.Fatal(err)
	}
	if queries[0] != "project=p1" {
		t.Fatalf("default query = %q, want no limit", queries[0])
	}
	if queries[1] != "project=p1&limit=7" {
		t.Fatalf("limit query = %q", queries[1])
	}
}

// 这些方法此前把 json.Unmarshal 的错误丢掉：服务端返回空对象/错误页时，
// 客户端拿到空字符串 + nil error，CLI 于是退 0 并打印 "id=" / "(local ...)"。
func TestClientReportsEmptyOrUnparsableResponses(t *testing.T) {
	cases := []struct {
		name string
		body string
		call func(*client.Client) error
	}{
		{"publish-config-html", `<html>502 Bad Gateway</html>`, func(c *client.Client) error {
			_, err := c.PublishConfig(context.Background(), "p1", []byte(`{}`))
			return err
		}},
		{"publish-config-empty", `{"ok":true}`, func(c *client.Client) error {
			_, err := c.PublishConfig(context.Background(), "p1", []byte(`{}`))
			return err
		}},
		{"create-token-empty", `{}`, func(c *client.Client) error {
			_, _, err := c.CreateToken(context.Background(), "p1", "runner")
			return err
		}},
		{"create-user-empty", `{}`, func(c *client.Client) error {
			_, err := c.AdminCreateUser(context.Background(), "bob", "password-123", "runner")
			return err
		}},
		{"login-empty-token", `{"token":"","csrf":"c"}`, func(c *client.Client) error {
			_, _, err := c.Login(context.Background(), "admin", "password-123")
			return err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == "/v1/login" {
					w.Header().Set("Set-Cookie", "pve_ci_session=x; Path=/")
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			c, err := client.New(client.Config{BaseURL: srv.URL})
			if err != nil {
				t.Fatal(err)
			}
			if err := tc.call(c); err == nil {
				t.Fatalf("body %q: err = nil, want failure (silent empty value would exit 0)", tc.body)
			}
		})
	}
}

// 登录成功但没拿到会话 token 时不能把空 cookie 存下来：后续每个请求都会以 401 收场，
// 而 CLI 已经告诉用户「logged in」。
func TestLoginKeepsCredentialsOnlyWhenIssued(t *testing.T) {
	var seen bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = true
		if !json.Valid([]byte(`{"token":"t","csrf":"c"}`)) {
			t.Fatal("fixture JSON invalid")
		}
		_, _ = w.Write([]byte(`{"token":"t","csrf":"c"}`))
	}))
	defer srv.Close()
	c, err := client.New(client.Config{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	tok, csrf, err := c.Login(context.Background(), "admin", "password-123")
	if err != nil {
		t.Fatal(err)
	}
	if !seen || tok != "t" || csrf != "c" {
		t.Fatalf("tok=%q csrf=%q seen=%v", tok, csrf, seen)
	}
}

// 客户端读取服务端的上传上限（CLI 用它做上传前预校验）。
func TestLimitsReturnsSourceBytes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/limits" {
			t.Errorf("path = %q", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"sourceBytes":4096}`))
	}))
	defer srv.Close()
	c, err := client.New(client.Config{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	n, err := c.MaxSourceBytes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if n != 4096 {
		t.Fatalf("MaxSourceBytes = %d, want 4096", n)
	}
}

// 响应形状不对时必须报错，不能退回 0（0 会被调用方理解成「不限」）。
func TestLimitsRejectsGarbage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<html>proxy</html>`))
	}))
	defer srv.Close()
	c, err := client.New(client.Config{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.MaxSourceBytes(context.Background()); err == nil {
		t.Fatal("err = nil, want failure on unparsable limits")
	}
}
