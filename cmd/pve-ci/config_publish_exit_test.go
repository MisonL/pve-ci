package main

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/MisonL/pve-ci/internal/cliexit"
)

// config publish 的退出码必须区分「配置非法」与「基础设施/网络问题」：
// 服务端判 400（config_rejected）时按 30 走（errors.md：修配置，不重试），
// 其余错误才是 20。此前一律 20，脚本会把改配置的事当可重试故障反复重投。
func TestConfigPublishExitCodeDistinguishesRejectedConfig(t *testing.T) {
	cases := []struct {
		name   string
		status int
		want   int
	}{
		{"rejected_config", http.StatusBadRequest, cliexit.SchemaInvalid},
		{"server_error", http.StatusInternalServerError, cliexit.Infra},
		// 401/403 是「先处理再重试」的问题（重新登录 / 找管理员授权），不是可重试的
		// infra 故障：按 errors.md 走 30，agent 不会把它当可重试故障反复重投。
		{"unauthorized", http.StatusUnauthorized, cliexit.SchemaInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newIPv4TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"error":"config_rejected","message":"ci.json project mismatch"}`))
			}))
			defer srv.Close()

			dir := t.TempDir()
			ciFile := filepath.Join(dir, "ci.json")
			if err := os.WriteFile(ciFile, []byte(`{"schemaVersion":2,"project":"p1"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			var code int
			captureStderr(t, func() {
				code = runConfigPublish([]string{"--project", "p1", "--file", ciFile, "--server", srv.URL})
			})
			if code != tc.want {
				t.Fatalf("config publish (HTTP %d) exit=%d, want %d", tc.status, code, tc.want)
			}
		})
	}
}
