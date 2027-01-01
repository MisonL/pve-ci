package client_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MisonL/pve-ci/internal/client"
)

// SubmitRun 的优先级参数：给了才带字段，没给就不带。
// 这条不是洁癖——服务端对未知字段一律 400，默认路径多带一个字段会让新 CLI
// 打在还没升级的服务端上直接失败。

func submitBodyFor(t *testing.T, priority int) string {
	t.Helper()
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/login":
			_ = json.NewEncoder(w).Encode(map[string]string{"token": "tok", "csrf": "csrf"})
		case "/v1/runs":
			b, _ := io.ReadAll(r.Body)
			got = string(b)
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{"runId": "r1", "state": "queued"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c, err := client.New(client.Config{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Login(context.Background(), "u", "p"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SubmitRun(context.Background(), "p1", "tar1", "cfg1", nil, "k1", priority); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestSubmitRunOmitsZeroPriority(t *testing.T) {
	if body := submitBodyFor(t, 0); strings.Contains(body, "priority") {
		t.Fatalf("body = %s, want no priority field", body)
	}
}

func TestSubmitRunSendsPositivePriority(t *testing.T) {
	if body := submitBodyFor(t, 9); !strings.Contains(body, `"priority":9`) {
		t.Fatalf("body = %s, want priority 9", body)
	}
}

// 负数优先级在客户端就报错，不静默降级成 0（服务端对显式负值回 422，两边口径要一致）。
func TestSubmitRunRejectsNegativePriority(t *testing.T) {
	var hit bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/login":
			_ = json.NewEncoder(w).Encode(map[string]string{"token": "tok", "csrf": "csrf"})
		default:
			hit = true
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c, err := client.New(client.Config{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Login(context.Background(), "u", "p"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SubmitRun(context.Background(), "p1", "t", "c", nil, "k", -1); err == nil {
		t.Fatal("negative priority must error")
	}
	if hit {
		t.Fatal("must not reach the server at all")
	}
}
