package main

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func newIPv4TestServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Skipf("httptest server unavailable in this environment: %v", err)
	}
	srv := &httptest.Server{Listener: listener, Config: &http.Server{Handler: handler}}
	srv.Start()
	return srv
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	defer func() { os.Stdout = old }()
	fn()
	_ = w.Close()
	b, _ := io.ReadAll(r)
	_ = r.Close()
	return string(b)
}

func TestRunRemoteLogsRequiresStep(t *testing.T) {
	var requests atomic.Int32
	srv := newIPv4TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	stderr := captureStderr(t, func() {
		code := runRemoteRun([]string{"logs", "--server", srv.URL, "--run-id", "r1"})
		if code != 30 {
			t.Errorf("run logs without step exit=%d, want 30", code)
		}
	})
	if requests.Load() != 0 {
		t.Fatalf("run logs without step sent %d request(s)", requests.Load())
	}
	if !strings.Contains(stderr, "--step <id>") {
		t.Fatalf("stderr = %q, want --step <id> guidance", stderr)
	}
}

func TestRunRemoteLogsRequiresStepBeforeClientSetup(t *testing.T) {
	stderr := captureStderr(t, func() {
		code := runRemoteRun([]string{"logs", "--run-id", "r1"})
		if code != 30 {
			t.Errorf("run logs without step exit=%d, want 30", code)
		}
	})
	if !strings.Contains(stderr, "--step <id>") {
		t.Fatalf("stderr = %q, want --step <id> guidance", stderr)
	}
}

func TestRunRemoteListRequiresProjectAndGetRequiresRunID(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"list"}, "--project <project>"},
		{[]string{"get"}, "--run-id <id>"},
	} {
		stderr := captureStderr(t, func() {
			if code := runRemoteRun(tc.args); code != 30 {
				t.Errorf("run %v exit=%d, want 30", tc.args, code)
			}
		})
		if !strings.Contains(stderr, tc.want) {
			t.Errorf("run %v stderr = %q, want %q", tc.args, stderr, tc.want)
		}
	}
}

// wait/cancel/events/artifacts/logs 都按 run id 定位：缺 --run-id 时本地就报用法错误（exit 30），
// 不要发出 /v1/runs//wait 这类必然 404/301 的请求。
func TestRunRemoteRunIDVerbsRequireRunID(t *testing.T) {
	for _, args := range [][]string{
		{"wait"}, {"cancel"}, {"events"}, {"artifacts"}, {"logs", "--step", "run-exe"},
	} {
		stderr := captureStderr(t, func() {
			if code := runRemoteRun(args); code != 30 {
				t.Errorf("run %v exit=%d, want 30", args, code)
			}
		})
		if !strings.Contains(stderr, "--run-id <id>") {
			t.Errorf("run %v stderr = %q, want --run-id <id> guidance", args, stderr)
		}
	}
}

func TestRemoteSubmitFlags(t *testing.T) {
	flags := remoteSubmitFlags(true, true, true, false)
	for key, want := range map[string]any{
		"force":         true,
		"keepOnFailure": true,
		"noDestroy":     true,
		"coalesce":      false,
	} {
		if flags[key] != want {
			t.Errorf("flags[%q] = %#v, want %#v", key, flags[key], want)
		}
	}
	if _, ok := remoteSubmitFlags(false, false, false, true)["coalesce"]; ok {
		t.Fatal("default coalesce must be omitted")
	}
}

func TestRunRemoteSubmitPassesFlags(t *testing.T) {
	t.Run("explicit flags", func(t *testing.T) {
		var body map[string]any
		srv := newIPv4TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/v1/runs" {
				t.Fatalf("request = %s %s, want POST /v1/runs", r.Method, r.URL.Path)
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode request body: %v", err)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"runId":"r1","state":"queued"}`))
		}))
		defer srv.Close()

		code := runRemoteRun([]string{
			"submit", "--server", srv.URL, "--project", "p1", "--tar-sha", "tar", "--config-sha", "cfg",
			"--keep-on-failure", "--no-destroy", "--coalesce=false", "--force",
		})
		if code != 0 {
			t.Fatalf("run submit exit=%d, want 0", code)
		}
		flags, ok := body["flags"].(map[string]any)
		if !ok {
			t.Fatalf("flags = %#v, want object", body["flags"])
		}
		for key, want := range map[string]any{
			"force":         true,
			"keepOnFailure": true,
			"noDestroy":     true,
			"coalesce":      false,
		} {
			if flags[key] != want {
				t.Errorf("flags[%q] = %#v, want %#v", key, flags[key], want)
			}
		}
	})

	t.Run("default omits coalesce", func(t *testing.T) {
		var body map[string]any
		srv := newIPv4TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode request body: %v", err)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"runId":"r1","state":"queued"}`))
		}))
		defer srv.Close()

		code := runRemoteRun([]string{"submit", "--server", srv.URL, "--project", "p1", "--tar-sha", "tar", "--config-sha", "cfg"})
		if code != 0 {
			t.Fatalf("run submit exit=%d, want 0", code)
		}
		flags, ok := body["flags"].(map[string]any)
		if !ok {
			t.Fatalf("flags = %#v, want object", body["flags"])
		}
		if _, ok := flags["coalesce"]; ok {
			t.Fatalf("default flags contain coalesce: %#v", flags)
		}
		if flags["force"] != false {
			t.Fatalf("flags[force] = %#v, want false", flags["force"])
		}
	})
}

// writeServerStateDir 造一个真在跑 server 的状态目录：ci.db + logs/server.log。
// 只放 ci.db 不算（可能是 v1 目录里的残留），提示逻辑要求两个都在。
func writeServerStateDir(t *testing.T, dir string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "ci.db"), []byte("sqlite"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "logs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "logs", "server.log"), []byte("started\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestServerModeLedgerHintInServerStateDir(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PVE_CI_STATE_DIR", dir)
	writeServerStateDir(t, dir)

	for _, command := range []string{"preflight", "audit", "spare status"} {
		t.Run(command, func(t *testing.T) {
			stderr := captureStderr(t, func() { printServerModeLedgerHint(command) })
			if !strings.Contains(stderr, "v3 server 模式") || !strings.Contains(stderr, "pve-ci run list") || !strings.Contains(stderr, "Web UI（`/`）") {
				t.Fatalf("stderr = %q, want server mode guidance", stderr)
			}
		})
	}

	// 本地留着旧 ledger 时更要提示：那份过期账本比空账本更容易被当成现状，
	// 所以提示条件只看 server 部署标记，不看 ledger 存不存在。
	if err := os.WriteFile(filepath.Join(dir, "ledger.jsonl"), []byte{}, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := captureStderr(t, func() { printServerModeLedgerHint("preflight") }); !strings.Contains(got, "v3 server 模式") {
		t.Fatalf("hint with stale ledger = %q, want the notice to stay", got)
	}
}

// server 部署的状态目录里 `pve-ci status` 必须失败关闭而不是打印空列表：
// 空列表看起来像「没有 run」，而真实队列在 server 的数据库里。
// 拒绝时也不能吐出 JSON 帧，否则 --json 的消费者会把空结果当成有效现状。
func TestRunStatusRefusedInServerMode(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PVE_CI_STATE_DIR", dir)
	writeServerStateDir(t, dir)

	var code int
	var stdout string
	stderr := captureStderr(t, func() {
		stdout = captureStdout(t, func() { code = runStatus([]string{"--json"}) })
	})
	if code != 30 {
		t.Fatalf("runStatus exit=%d, want 30", code)
	}
	if strings.TrimSpace(stdout) != "" {
		t.Fatalf("stdout = %q, want nothing on refusal", stdout)
	}
	if !strings.Contains(stderr, "v3 server 模式") || !strings.Contains(stderr, "pve-ci run list") {
		t.Fatalf("stderr = %q, want the refusal and the replacement verb", stderr)
	}
}

func TestRunAuditServerModeHint(t *testing.T) {
	dir := t.TempDir()
	home := t.TempDir()
	t.Setenv("PVE_CI_STATE_DIR", dir)
	t.Setenv("HOME", home)
	writeServerStateDir(t, dir)

	var code int
	stderr := captureStderr(t, func() { code = runAudit([]string{"--json"}) })
	if code != 30 {
		t.Fatalf("runAudit exit=%d, want missing-config exit 30 (schema, like the server CLI)", code)
	}
	if !strings.Contains(stderr, "v3 server 模式") {
		t.Fatalf("stderr = %q, want server mode hint", stderr)
	}
}

// 一枚残留的 ci.db 不足以判定 server 模式：v1 状态目录里也可能留着以前跑过 server 的
// ci.db，此时提示会把人往错方向带。必须同时看到 server 日志才提示。
func TestServerModeLedgerHintIgnoresStrayCiDB(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PVE_CI_STATE_DIR", dir)
	if err := os.WriteFile(filepath.Join(dir, "ci.db"), []byte("sqlite"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := captureStderr(t, func() { printServerModeLedgerHint("status") }); got != "" {
		t.Fatalf("hint with stray ci.db = %q, want empty", got)
	}

	if err := os.MkdirAll(filepath.Join(dir, "logs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "logs", "server.log"), []byte("started\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := captureStderr(t, func() { printServerModeLedgerHint("status") }); !strings.Contains(got, "pve-ci run list") {
		t.Fatalf("hint with real server state dir = %q, want server mode guidance", got)
	}
}

// 下载校验失败/中断不得破坏已存在的 --out 文件：先写同目录临时文件、校验通过再 rename。
func TestRunArtifactsKeepsExistingFileOnShaMismatch(t *testing.T) {
	srv := newIPv4TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Archive-SHA256", strings.Repeat("0", 64))
		_, _ = w.Write([]byte("tar-bytes"))
	}))
	defer srv.Close()
	dir := t.TempDir()
	out := filepath.Join(dir, "archive.tar")
	if err := os.WriteFile(out, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	var code int
	stderr := captureStderr(t, func() {
		code = runRemoteRun([]string{"artifacts", "--run-id", "20261216T010101-p1-abcd",
			"--server", srv.URL, "--token", "pat", "--out", out})
	})
	if code != 20 {
		t.Fatalf("sha mismatch exit = %d, want 20 (stderr %s)", code, stderr)
	}
	b, err := os.ReadFile(out)
	if err != nil || string(b) != "precious" {
		t.Fatalf("existing output must stay untouched, got %q err=%v", b, err)
	}
	ents, err := os.ReadDir(dir)
	if err != nil || len(ents) != 1 {
		t.Fatalf("temp part file left behind: %v %v", ents, err)
	}
}
