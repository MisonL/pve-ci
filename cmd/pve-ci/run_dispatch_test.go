package main

import (
	"io"
	"net/http"
	"os"
	"regexp"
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

// remoteRunDispatchVerbs 从 runRemoteRun 的分发 switch 里扫出它真正处理的子命令。
// 用源码扫描而不是手抄：手抄的清单和分发 switch 会各自漂移，
// 漂移的后果是「新子命令没进白名单 → 落到本地 run → 真开跑一轮」。
func remoteRunDispatchVerbs(t *testing.T) map[string]bool {
	t.Helper()
	b, err := os.ReadFile("client_cmd.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	start := strings.Index(src, "func runRemoteRun(")
	if start < 0 {
		t.Fatal("runRemoteRun not found in client_cmd.go")
	}
	end := strings.Index(src[start:], "\n}\n")
	if end < 0 {
		t.Fatal("runRemoteRun end not found in client_cmd.go")
	}
	body := src[start : start+end]
	idx := strings.LastIndex(body, "switch verb {")
	if idx < 0 {
		t.Fatal("runRemoteRun dispatch switch not found")
	}
	verbs := map[string]bool{}
	for _, m := range regexp.MustCompile(`case "([a-z-]+)":`).FindAllStringSubmatch(body[idx:], -1) {
		verbs[m[1]] = true
	}
	if len(verbs) == 0 {
		t.Fatal("runRemoteRun dispatch switch has no case labels")
	}
	return verbs
}

// 端到端评审 P1-1：`pve-ci run events` 必须路由到远程客户端（runRemoteRun），
// 不能落进本地 run 的 runMain —— 否则会静默忽略子命令、真开跑一轮。
func TestRemoteRunVerbCoversAllRunSubcommands(t *testing.T) {
	dispatch := remoteRunDispatchVerbs(t)
	listed := map[string]bool{}
	for _, v := range remoteRunVerbs {
		listed[v] = true
		if !remoteRunVerb(v) {
			t.Errorf("run %s must route to the remote client (remoteRunVerb=false)", v)
		}
		if !dispatch[v] {
			t.Errorf("remoteRunVerbs lists %q but runRemoteRun does not dispatch it", v)
		}
	}
	for v := range dispatch {
		if !listed[v] {
			t.Errorf("runRemoteRun dispatches %q but remoteRunVerbs does not list it: main.go would route it to local run", v)
		}
	}
	for _, v := range []string{"", "unknown", "preflight", "run"} {
		if remoteRunVerb(v) {
			t.Errorf("remoteRunVerb(%q) must be false", v)
		}
	}
}

// 用法提示必须跟着白名单走：手抄的子命令列表会漏（曾经漏了 list|get）。
func TestRemoteRunUsageListsEveryRemoteVerb(t *testing.T) {
	errOut := captureStderr(t, func() { _ = runRemoteRun(nil) })
	if !strings.Contains(errOut, strings.Join(remoteRunVerbs, "|")) {
		t.Fatalf("usage must list every remote verb %v, got %q", remoteRunVerbs, errOut)
	}
}

func TestDefaultWaitTimeoutIs15Minutes(t *testing.T) {
	if defaultWaitTimeout != 15*time.Minute {
		t.Fatalf("default wait timeout = %s, want 15m", defaultWaitTimeout)
	}
}

// 端到端评审 P1-1（纵深）：本地 run 不接受位置参数；未知子命令必须报用法错误，
// 不能忽略多余参数后继续开跑。
// 用临时 HOME 隔离：校验若被改到状态目录之后，也不会碰开发机真实的 ~/.local/state/pve-ci。
func TestRunMainRejectsPositionalArgs(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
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
