package main

import (
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/cliexit"
)

func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	defer func() { os.Stderr = old }()
	fn()
	_ = w.Close()
	b, _ := io.ReadAll(r)
	_ = r.Close()
	return string(b)
}

// 端到端评审 P1-1：`pve-ci run events` 必须路由到远程客户端（runRemoteRun），
// 不能落进本地 run 的 runMain —— 否则会静默忽略子命令、真开跑一轮。
func TestRemoteRunVerbCoversAllRunSubcommands(t *testing.T) {
	for _, v := range []string{"submit", "wait", "logs", "events", "artifacts", "cancel", "list", "get"} {
		if !remoteRunVerb(v) {
			t.Errorf("run %s must route to the remote client (remoteRunVerb=false)", v)
		}
	}
	for _, v := range []string{"", "unknown", "preflight", "run"} {
		if remoteRunVerb(v) {
			t.Errorf("remoteRunVerb(%q) must be false", v)
		}
	}
}

func TestDefaultWaitTimeoutIs15Minutes(t *testing.T) {
	if defaultWaitTimeout != 15*time.Minute {
		t.Fatalf("default wait timeout = %s, want 15m", defaultWaitTimeout)
	}
}

// 端到端评审 P1-1（纵深）：本地 run 不接受位置参数；未知子命令必须报用法错误，
// 不能忽略多余参数后继续开跑。
func TestRunMainRejectsPositionalArgs(t *testing.T) {
	for _, args := range [][]string{{"events"}, {"--force", "stray"}} {
		var code int
		errOut := captureStderr(t, func() { code = runMain(args) })
		if code != cliexit.SchemaInvalid {
			t.Errorf("runMain(%v) = %d, want %d", args, code, cliexit.SchemaInvalid)
		}
		if !strings.Contains(errOut, "unexpected argument") {
			t.Errorf("runMain(%v) stderr = %q, want unexpected-argument usage error", args, errOut)
		}
	}
}

// 端到端评审 P1-2：run wait 必须按终态 verdict 映射进程退出码，
// 与本地 run 和 skill references/errors.md 同表（failed 的 run 不得退出 0）。
func TestRunWaitExitCodeFollowsVerdict(t *testing.T) {
	cases := []struct {
		name string
		body string
		want int
	}{
		{"passed", `{"state":"done","verdict":{"status":"passed"}}`, cliexit.OK},
		{"no_change", `{"state":"done","verdict":{"status":"no_change"}}`, cliexit.NoChange},
		{"test_failed", `{"state":"done","verdict":{"status":"failed","failureClass":"test_failed"}}`, cliexit.TestFailed},
		{"build_failed", `{"state":"done","verdict":{"status":"failed","failureClass":"build_failed"}}`, cliexit.TestFailed},
		{"infra_failed", `{"state":"done","verdict":{"status":"failed","failureClass":"infra_failed"}}`, cliexit.Infra},
		{"cancelled", `{"state":"done","verdict":{"status":"failed","failureClass":"cancelled"}}`, cliexit.Infra},
		{"config_invalid", `{"state":"done","verdict":{"status":"failed","failureClass":"config_invalid"}}`, cliexit.SchemaInvalid},
		{"internal", `{"state":"done","verdict":{"status":"failed","failureClass":"internal"}}`, 50},
		{"missing_verdict", `{"state":"done"}`, cliexit.Infra},
		{"not_done", `{"state":"running","verdict":{"status":"passed"}}`, cliexit.Infra},
		{"malformed", `not-json`, cliexit.Infra},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newIPv4TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			t.Setenv("HOME", t.TempDir())
			t.Setenv("PVE_CI_SERVER", srv.URL)
			t.Setenv("PVE_CI_TOKEN", "")
			code := runRemoteRun([]string{"wait", "--run-id", "20261216T010101-p1-abcd1234", "--timeout", "3s"})
			if code != tc.want {
				t.Fatalf("exit=%d want %d", code, tc.want)
			}
		})
	}
}
