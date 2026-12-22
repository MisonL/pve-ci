package main

import (
	"net/http"
	"strings"
	"testing"
)

// P3-I：`run list --limit` 此前直接退 2（flag provided but not defined），
// 而服务端 /v1/runs 支持 limit 后 CLI 仍拿不到「只看最近几条」。
func TestRunListSendsLimit(t *testing.T) {
	var query string
	srv := newIPv4TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()
	if code := runRemoteRun([]string{"list", "--server", srv.URL, "--project", "p1", "--limit", "3"}); code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
	if !strings.Contains(query, "limit=3") {
		t.Fatalf("query = %q, want limit=3", query)
	}
}
