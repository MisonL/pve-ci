package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type recServer struct {
	mu      sync.Mutex
	reqs    []string
	bodies  []string
	handler func(w http.ResponseWriter, r *http.Request)
	srv     *httptest.Server
}

func (rs *recServer) url() string { return rs.srv.URL }

func (rs *recServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body string
	if r.ContentLength > 0 {
		buf := make([]byte, r.ContentLength)
		n, _ := r.Body.Read(buf)
		body = string(buf[:n])
	}
	path := r.Method + " " + r.URL.EscapedPath()
	if r.URL.RawQuery != "" {
		path += "?" + r.URL.RawQuery
	}
	rs.mu.Lock()
	rs.reqs = append(rs.reqs, path)
	rs.bodies = append(rs.bodies, body)
	rs.mu.Unlock()
	if rs.handler != nil {
		rs.handler(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"ok":true}`))
}

func (rs *recServer) seen(prefix string) bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	for _, r := range rs.reqs {
		if strings.HasPrefix(r, prefix) {
			return true
		}
	}
	return false
}

func (rs *recServer) requests() []string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return append([]string(nil), rs.reqs...)
}

func startRec(t *testing.T, h func(http.ResponseWriter, *http.Request)) *recServer {
	t.Helper()
	rs := &recServer{handler: h}
	rs.srv = newIPv4TestServer(t, rs)
	t.Cleanup(rs.srv.Close)
	return rs
}

func jsonHandler(body string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}
}

func isolateClientEnv(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PVE_CI_SERVER", "")
	t.Setenv("PVE_CI_TOKEN", "")
}

// P3-I：`run list --limit` 此前直接退 2（flag provided but not defined）。
func TestRunListSendsLimit(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, jsonHandler(`[]`))
	captureStdout(t, func() {
		if code := runRemoteRun([]string{"list", "--server", rs.url(), "--project", "p1", "--limit", "3"}); code != 0 {
			t.Errorf("exit = %d, want 0", code)
		}
	})
	if !rs.seen("GET /v1/runs?project=p1&limit=3") {
		t.Fatalf("requests = %v, want limit=3", rs.requests())
	}
}

// P2-J：user list/disable/enable/password 此前只有服务端路由、没有 CLI 入口，
// 运维只能按 install.md 直连数据库。
func TestUserListCallsAdminEndpoint(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, jsonHandler(`[{"id":"u1","name":"admin"}]`))
	stdout := captureStdout(t, func() {
		if code := runUser([]string{"list", "--server", rs.url()}); code != 0 {
			t.Errorf("user list exit = %d, want 0", code)
		}
	})
	if !rs.seen("GET /v1/admin/users") {
		t.Fatalf("requests = %v, want GET /v1/admin/users", rs.requests())
	}
	if !strings.Contains(stdout, `"name": "admin"`) {
		t.Fatalf("stdout = %q, want pretty JSON", stdout)
	}
}

func TestUserDisableEnablePaths(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, jsonHandler(`{"id":"u1","status":"disabled"}`))
	if code := runUser([]string{"disable", "--server", rs.url(), "--id", "u 1"}); code != 0 {
		t.Fatalf("user disable exit = %d", code)
	}
	if code := runUser([]string{"enable", "--server", rs.url(), "--id", "u1"}); code != 0 {
		t.Fatalf("user enable exit = %d", code)
	}
	if !rs.seen("POST /v1/admin/users/u%201/disable") {
		t.Fatalf("requests = %v, want escaped disable path", rs.requests())
	}
	if !rs.seen("POST /v1/admin/users/u1/enable") {
		t.Fatalf("requests = %v, want enable path", rs.requests())
	}
}

func TestUserDisableRequiresID(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, nil)
	captureStderr(t, func() {
		if code := runUser([]string{"disable", "--server", rs.url()}); code != 30 {
			t.Errorf("exit = %d, want 30", code)
		}
	})
	if len(rs.requests()) != 0 {
		t.Fatalf("requests = %v, want none before --id is validated", rs.requests())
	}
}

func TestUserPasswordReadsStdin(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, jsonHandler(`{"id":"u1"}`))
	feedStdin(t, "new-password-123\n")
	if code := runUser([]string{"password", "--server", rs.url(), "--id", "u1"}); code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
	if !rs.seen("POST /v1/admin/users/u1/password") {
		t.Fatalf("requests = %v", rs.requests())
	}
	rs.mu.Lock()
	body := rs.bodies[0]
	rs.mu.Unlock()
	if !strings.Contains(body, "new-password-123") {
		t.Fatalf("body = %q, want password", body)
	}
}

// 弱口令在客户端就拦下：省一次往返，也让操作者在敲错时立刻看到原因。
func TestUserPasswordRejectsWeakLocally(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, nil)
	feedStdin(t, "short\n")
	stderr := captureStderr(t, func() {
		if code := runUser([]string{"password", "--server", rs.url(), "--id", "u1"}); code != 30 {
			t.Errorf("exit = %d, want 30", code)
		}
	})
	if !strings.Contains(stderr, "8") {
		t.Fatalf("stderr = %q, want the minimum length stated", stderr)
	}
	if len(rs.requests()) != 0 {
		t.Fatalf("requests = %v, want none", rs.requests())
	}
}

// CLI-P3-8：logout 此前只有客户端方法。会话文件必须一起清掉，否则后续每个命令
// 都带着一个已吊销的 cookie 去撞 401。
func TestLogoutClearsSessionFile(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, jsonHandler(`{}`))
	if err := saveSession(sessionFile{Server: rs.url(), Token: "sess-1", CSRF: "csrf-1"}); err != nil {
		t.Fatal(err)
	}
	if code := runLogout([]string{"--server", rs.url()}); code != 0 {
		t.Fatalf("logout exit = %d, want 0", code)
	}
	if !rs.seen("POST /v1/logout") {
		t.Fatalf("requests = %v, want POST /v1/logout", rs.requests())
	}
	if _, err := os.Stat(sessionPath()); !os.IsNotExist(err) {
		t.Fatalf("session file still present after logout (err = %v)", err)
	}
}

func TestLogoutKeepsSessionFileWhenServerFails(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"code":"internal","message":"store busy"}`))
	})
	if err := saveSession(sessionFile{Server: rs.url(), Token: "sess-1", CSRF: "csrf-1"}); err != nil {
		t.Fatal(err)
	}
	captureStderr(t, func() {
		if code := runLogout([]string{"--server", rs.url()}); code == 0 {
			t.Errorf("logout exit = 0, want non-zero when the server rejects")
		}
	})
	if _, err := os.Stat(sessionPath()); err != nil {
		t.Fatalf("session file removed although logout failed: %v", err)
	}
}

// 退休动词的提示让人「先 pve-ci logout 清掉保存的会话」，但 server 不可达时 logout 会
// 失败并保留会话文件（实测 2026-12-27：控制器宿主 sshd 挂掉，logout 退 20、client.json 仍在）——
// 于是那条逃生门在最需要它的场景里是关的。--offline 跳过服务端调用，只清本地凭据。
func TestLogoutOfflineClearsSessionWithoutContactingServer(t *testing.T) {
	isolateClientEnv(t)
	// 会话指向一台活着的 server：若实现偷偷发了请求，rs.requests() 会抓到。
	rs := startRec(t, jsonHandler(`{}`))
	if err := saveSession(sessionFile{Server: rs.url(), Token: "sess-1", CSRF: "csrf-1"}); err != nil {
		t.Fatal(err)
	}
	var code int
	var stdout string
	stderr := captureStderr(t, func() {
		stdout = captureStdout(t, func() { code = runLogout([]string{"--offline"}) })
	})
	if code != 0 {
		t.Fatalf("logout --offline exit = %d, want 0 (stderr=%q)", code, stderr)
	}
	if len(rs.requests()) != 0 {
		t.Fatalf("requests = %v, want none (--offline must not touch the network)", rs.requests())
	}
	if _, err := os.Stat(sessionPath()); !os.IsNotExist(err) {
		t.Fatalf("session file still present after logout --offline (err = %v)", err)
	}
	// 必须说清服务端那份会话还活着，否则会被当成已经注销。
	if !strings.Contains(stderr, "未吊销") {
		t.Fatalf("stderr = %q, want it to state the server session is still valid", stderr)
	}
	// 并点名真正能作废它的两条路：本人 passwd（需先能认证）与管理员的两条动词。
	// passwd 在鉴权门之后，会话文件刚删、手里没 PAT 时直接跑会撞 401，消息要带上这个前提；
	// user disable 不能停用自己，也该点出来。
	if !strings.Contains(stderr, "pve-ci passwd") || !strings.Contains(stderr, "user password") || !strings.Contains(stderr, "user disable") {
		t.Fatalf("stderr = %q, want the containment verbs named", stderr)
	}
	if !strings.Contains(stderr, "pve-ci login") || !strings.Contains(stderr, "不能停用自己") {
		t.Fatalf("stderr = %q, want the passwd prerequisite and the self-disable caveat", stderr)
	}
	// 「存在会话」不是既定事实（文件可能只有 server 字段），断言要留余地。
	if !strings.Contains(stderr, "若它还存在") {
		t.Fatalf("stderr = %q, want the not-revoked claim conditioned on existence", stderr)
	}
	// 删除消息要点名被留在服务端的是哪台 server 的会话（地址经过脱敏，端口仍可见）。
	if !strings.Contains(stderr, "属于") || !strings.Contains(stderr, rs.url()[strings.LastIndex(rs.url(), ":"):]) {
		t.Fatalf("stderr = %q, want the deleted session's server named", stderr)
	}
	if strings.Contains(stdout, "logged out") {
		t.Fatalf("stdout = %q, want the offline case NOT to claim a normal logout", stdout)
	}
}

// --offline 只清「本次目标那台 server」的会话：目标与会话不同源时保留，
// 与在线路径同一个判据——删掉别人那次登录的凭据，等于凭据还在 server 上活着却找不到了。
func TestLogoutOfflineKeepsSessionOfOtherServer(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, jsonHandler(`{}`))
	if err := saveSession(sessionFile{Server: rs.url(), Token: "sess-1", CSRF: "csrf-1"}); err != nil {
		t.Fatal(err)
	}
	var code int
	stderr := captureStderr(t, func() {
		code = runLogout([]string{"--offline", "--server", "http://127.0.0.1:1"})
	})
	if code != 0 {
		t.Fatalf("logout --offline exit = %d, want 0 (stderr=%q)", code, stderr)
	}
	if _, err := os.Stat(sessionPath()); err != nil {
		t.Fatalf("session file removed although it belongs to another server: %v", err)
	}
	// 地址在真实部署里会被脱敏成两个一样的 [REDACTED-IP]:port，所以消息不许依赖回显地址：
	// 说「不是同一台」，不把两个 URL 摆在一起。
	if !strings.Contains(stderr, "不是同一台") || !strings.Contains(stderr, "server") {
		t.Fatalf("stderr = %q, want it to say the target is a different server", stderr)
	}
	if strings.Contains(stderr, "127.0.0.1:1") || strings.Contains(stderr, rs.url()) {
		t.Fatalf("stderr = %q, want the comparison phrased without echoed URLs", stderr)
	}
	if len(rs.requests()) != 0 {
		t.Fatalf("requests = %v, want none (--offline must not touch the network)", rs.requests())
	}
}

// 目标取 PVE_CI_SERVER（不传 --server）时同判据：删掉这段回落，会话属于 A、环境指向 B
// 的机器会把 A 的凭据误删。
func TestLogoutOfflineHonorsServerEnvAsTarget(t *testing.T) {
	isolateClientEnv(t)
	rsA := startRec(t, jsonHandler(`{}`))
	rsB := startRec(t, jsonHandler(`{}`))
	if err := saveSession(sessionFile{Server: rsA.url(), Token: "sess-1", CSRF: "csrf-1"}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PVE_CI_SERVER", rsB.url())
	var code int
	stderr := captureStderr(t, func() { code = runLogout([]string{"--offline"}) })
	if code != 0 {
		t.Fatalf("logout --offline exit = %d, want 0 (stderr=%q)", code, stderr)
	}
	if _, err := os.Stat(sessionPath()); err != nil {
		t.Fatalf("session file (server A) removed although PVE_CI_SERVER points at server B: %v", err)
	}
	if len(rsA.requests()) != 0 || len(rsB.requests()) != 0 {
		t.Fatalf("requests = %v / %v, want none", rsA.requests(), rsB.requests())
	}
}

func TestLogoutOfflineWithoutSessionIsNotAnError(t *testing.T) {
	isolateClientEnv(t)
	var code int
	stderr := captureStderr(t, func() { code = runLogout([]string{"--offline"}) })
	if code != 0 {
		t.Fatalf("logout --offline exit = %d, want 0 (stderr=%q)", code, stderr)
	}
	if _, err := os.Stat(sessionPath()); !os.IsNotExist(err) {
		t.Fatalf("logout --offline created a session file: %v", err)
	}
	// 不能对不存在的东西说「已删除」（无会话分支被删掉时 os.Remove 的 ErrNotExist 被吞，
	// 退出码与文件状态照样是 0/不存在——只有文案能抓到）。
	if !strings.Contains(stderr, "没有") || strings.Contains(stderr, "已删除") {
		t.Fatalf("stderr = %q, want a no-session message that does not claim a deletion", stderr)
	}
}

// 只有环境变量、没有会话文件时，这台机器仍被 PVE_CI_SERVER 钉在 server 部署判定上
// （clientSessionPresent 看环境变量），消息要提醒，否则操作者清完还撞 30。
func TestLogoutOfflineWarnsServerEnvStillPinsMode(t *testing.T) {
	isolateClientEnv(t)
	t.Setenv("PVE_CI_SERVER", "https://198.51.100.10:8165")
	var code int
	stderr := captureStderr(t, func() { code = runLogout([]string{"--offline"}) })
	if code != 0 {
		t.Fatalf("logout --offline exit = %d, want 0 (stderr=%q)", code, stderr)
	}
	if !strings.Contains(stderr, "unset PVE_CI_SERVER") {
		t.Fatalf("stderr = %q, want a reminder that PVE_CI_SERVER still pins server mode", stderr)
	}
}

// 会话文件损坏时在线 logout 会在解析那一步就失败，把机器永久卡在「server 部署」判定里
// （clientSessionPresent 按损坏=已接入处理，这是故意的）。--offline 必须还能清掉它；
// 但损坏文件读不出归属，消息要说「无法确认属于哪台 server」，而不是假装知道。
func TestLogoutOfflineClearsCorruptSession(t *testing.T) {
	isolateClientEnv(t)
	if err := os.MkdirAll(filepath.Dir(sessionPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sessionPath(), []byte("{ truncated"), 0o600); err != nil {
		t.Fatal(err)
	}
	var code int
	stderr := captureStderr(t, func() { code = runLogout([]string{"--offline", "--server", "http://127.0.0.1:1"}) })
	if code != 0 {
		t.Fatalf("logout --offline exit = %d, want 0 (stderr=%q)", code, stderr)
	}
	if _, err := os.Stat(sessionPath()); !os.IsNotExist(err) {
		t.Fatalf("corrupt session file still present (err = %v)", err)
	}
	if !strings.Contains(stderr, "无法确认") {
		t.Fatalf("stderr = %q, want it to say ownership is unknown for a corrupt file", stderr)
	}
	if !strings.Contains(stderr, "未吊销") {
		t.Fatalf("stderr = %q, want the not-revoked caveat", stderr)
	}
}

// agent 机常见配置是 PVE_CI_TOKEN + 遗留 cookie 会话：--offline 只清本地 cookie 会话，
// PAT 不归它管，消息要点破，免得把一次 logout 当成吊销了 PAT。
func TestLogoutOfflineNotesPATIsUntouched(t *testing.T) {
	isolateClientEnv(t)
	if err := saveSession(sessionFile{Server: "http://127.0.0.1:1", Token: "sess-1", CSRF: "csrf-1"}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PVE_CI_TOKEN", "pat-1")
	var code int
	stderr := captureStderr(t, func() { code = runLogout([]string{"--offline"}) })
	if code != 0 {
		t.Fatalf("logout --offline exit = %d, want 0 (stderr=%q)", code, stderr)
	}
	// 措辞必须中性：保留/无会话分支里并没有「清掉 cookie 会话」这回事，
	// 写成「本次清的是本地 cookie 会话」会和上一句自相矛盾。
	if !strings.Contains(stderr, "不触碰 PAT") || !strings.Contains(stderr, "token revoke") {
		t.Fatalf("stderr = %q, want a neutral note that --offline leaves the PAT alone", stderr)
	}
	if strings.Contains(stderr, "pat-1") {
		t.Fatalf("stderr = %q, must not echo the PAT value", stderr)
	}
}

// 会话文件位置的删除失败（这里用一个非空目录冒充 client.json 让它删不掉）要退 30，
// 与在线路径同码——沉默的 0 会让人以为清干净了。
func TestLogoutOfflineRemoveFailureReturns30(t *testing.T) {
	isolateClientEnv(t)
	if err := os.MkdirAll(filepath.Join(sessionPath(), "not-empty"), 0o700); err != nil {
		t.Fatal(err)
	}
	var code int
	stderr := captureStderr(t, func() { code = runLogout([]string{"--offline"}) })
	if code != 30 {
		t.Fatalf("logout --offline exit = %d, want 30 (stderr=%q)", code, stderr)
	}
	if _, err := os.Stat(sessionPath()); err != nil {
		t.Fatalf("session path vanished although removal failed: %v", err)
	}
	if !strings.Contains(stderr, "remove session file") {
		t.Fatalf("stderr = %q, want the removal error surfaced", stderr)
	}
}

// 读不到与读得懂但坏了要分开：会话路径被一个空目录占位时 ReadFile 报 EISDIR——
// 那是读取失败，不是「内容不可解析」（把 I/O 错说成解析错会把人带去查 JSON）。
func TestLogoutOfflineCategorizesReadFailure(t *testing.T) {
	isolateClientEnv(t)
	if err := os.MkdirAll(sessionPath(), 0o700); err != nil {
		t.Fatal(err)
	}
	var code int
	stderr := captureStderr(t, func() { code = runLogout([]string{"--offline"}) })
	if code != 0 {
		t.Fatalf("logout --offline exit = %d, want 0 (stderr=%q)", code, stderr)
	}
	if _, err := os.Stat(sessionPath()); !os.IsNotExist(err) {
		t.Fatalf("placeholder directory still present (err = %v)", err)
	}
	if !strings.Contains(stderr, "读取失败") || strings.Contains(stderr, "内容不可解析") {
		t.Fatalf("stderr = %q, want the read-failure category, not a parse error", stderr)
	}
}

func TestLogoutOfflineRejectsPositional(t *testing.T) {
	isolateClientEnv(t)
	captureStderr(t, func() {
		if code := runLogout([]string{"--offline", "extra"}); code != 30 {
			t.Errorf("exit = %d, want 30", code)
		}
	})
}

// env 与会话指向同一台（agent 机最常见的配法）：删除完成后仍被 PVE_CI_SERVER 钉在
// server 部署判定上，删除分支同样要提醒 unset——只在「没有会话文件」分支提醒会漏掉这里。
func TestLogoutOfflineDeleteStillWarnsServerEnv(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, jsonHandler(`{}`))
	if err := saveSession(sessionFile{Server: rs.url(), Token: "sess-1", CSRF: "csrf-1"}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PVE_CI_SERVER", rs.url())
	var code int
	stderr := captureStderr(t, func() { code = runLogout([]string{"--offline"}) })
	if code != 0 {
		t.Fatalf("logout --offline exit = %d, want 0 (stderr=%q)", code, stderr)
	}
	if _, err := os.Stat(sessionPath()); !os.IsNotExist(err) {
		t.Fatalf("session file still present (err = %v)", err)
	}
	if !strings.Contains(stderr, "unset PVE_CI_SERVER") {
		t.Fatalf("stderr = %q, want the env reminder on the delete path too", stderr)
	}
	if len(rs.requests()) != 0 {
		t.Fatalf("requests = %v, want none", rs.requests())
	}
}

// 会话文件只有 token、没有 server：不能宣称「不是同一台」（归属本就未知），
// 也不能删——本次目标无从对上这份凭据。
func TestLogoutOfflineKeepsWhenSessionHasNoServerField(t *testing.T) {
	isolateClientEnv(t)
	if err := os.MkdirAll(filepath.Dir(sessionPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sessionPath(), []byte(`{"server":"","token":"sess-1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var code int
	stderr := captureStderr(t, func() { code = runLogout([]string{"--offline", "--server", "http://127.0.0.1:1"}) })
	if code != 0 {
		t.Fatalf("logout --offline exit = %d, want 0 (stderr=%q)", code, stderr)
	}
	if _, err := os.Stat(sessionPath()); err != nil {
		t.Fatalf("session file with unknown owner was removed: %v", err)
	}
	if !strings.Contains(stderr, "无法确认归属") {
		t.Fatalf("stderr = %q, want ownership-unknown wording", stderr)
	}
	if strings.Contains(stderr, "不是同一台") {
		t.Fatalf("stderr = %q, must not claim a different server when ownership is unknown", stderr)
	}
}

func TestClustersAndCapacityVerbs(t *testing.T) {
	isolateClientEnv(t)
	cases := []struct {
		call func(string) int
		want string
	}{
		{func(u string) int { return runClusters([]string{"--server", u}) }, "GET /v1/clusters"},
		{func(u string) int { return runCapacity([]string{"--server", u}) }, "GET /v1/capacity"},
	}
	for _, tc := range cases {
		rs := startRec(t, jsonHandler(`[]`))
		captureStdout(t, func() {
			if code := tc.call(rs.url()); code != 0 {
				t.Errorf("exit = %d, want 0", code)
			}
		})
		if !rs.seen(tc.want) {
			t.Fatalf("requests = %v, want %s", rs.requests(), tc.want)
		}
	}
}

// Agent 必须能自己发现项目 id：`run list --project <拼错的名字>` 返回 []、exit 0
// （服务端 ListRuns 不校验项目存在），agent 会把「项目名打错」读成「没有 run 在跑」。
// 服务端已有 GET /v1/projects（非 org 管理员只回自己参与的条目），CLI 之前只有 create|delete。
func TestProjectListVerb(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, jsonHandler(`[{"id":"hello-win","name":"hello-win"}]`))
	out := captureStdout(t, func() {
		if code := runProject([]string{"list", "--server", rs.url()}); code != 0 {
			t.Errorf("exit = %d, want 0", code)
		}
	})
	if !rs.seen("GET /v1/projects") {
		t.Fatalf("requests = %v, want GET /v1/projects", rs.requests())
	}
	if !strings.Contains(out, "hello-win") {
		t.Errorf("stdout = %q, want the project list body", out)
	}
}

// 未认证/无权限时不能退化成空列表——那正是上面要避免的误读。
func TestProjectListPropagatesServerError(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"code":"unauthenticated","message":"login required"}`))
	})
	captureStderr(t, func() {
		if code := runProject([]string{"list", "--server", rs.url()}); code != 30 {
			t.Errorf("exit = %d, want 30 (server 4xx)", code)
		}
	})
	if !rs.seen("GET /v1/projects") {
		t.Fatalf("requests = %v, want the verb to call GET /v1/projects", rs.requests())
	}
}

// Agent 侧要能零旗标调用：PAT + server + CA 全部走环境变量，否则每条命令都得记得补
// --cacert，漏了就只是 x509 unknown authority（看起来像服务端坏了）。
func TestClientConfigCacertEnv(t *testing.T) {
	isolateClientEnv(t)
	sess := sessionFile{Server: "https://saved:8165", Token: "t", CSRF: "c", CACert: "/tmp/saved-ca.pem"}

	t.Setenv("PVE_CI_CACERT", "/tmp/env-ca.pem")
	cfg, err := clientConfig(sess, "", "", "pat-1")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CACert != "/tmp/env-ca.pem" {
		t.Errorf("CACert = %q, want the PVE_CI_CACERT value", cfg.CACert)
	}

	// 显式 --cacert 优先于环境变量。
	cfg, err = clientConfig(sess, "", "/tmp/flag-ca.pem", "pat-1")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CACert != "/tmp/flag-ca.pem" {
		t.Errorf("CACert = %q, want the --cacert value to win", cfg.CACert)
	}

	// 没设环境变量时仍回落到登录时记下的 CA（不改变现有行为）。
	os.Unsetenv("PVE_CI_CACERT")
	cfg, err = clientConfig(sess, "", "", "pat-1")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CACert != "/tmp/saved-ca.pem" {
		t.Errorf("CACert = %q, want the session CA", cfg.CACert)
	}
}

// 自助改口令的 CLI 入口：当前口令与新口令都从 stdin 读（不进 argv，`ps` 看不到），
// 弱口令在本地就拦下，省一次往返也让操作者立刻看到原因。
func TestPasswdVerbSendsCurrentAndNew(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, jsonHandler(`{"id":"u_admin","sessionsRevoked":true}`))
	feedStdin(t, "old-password-123\nnew-password-456\n")
	var stderr string
	stdout := captureStdout(t, func() {
		stderr = captureStderr(t, func() {
			if code := runPasswd([]string{"--server", rs.url()}); code != 0 {
				t.Fatalf("exit = %d, want 0", code)
			}
		})
	})
	if !rs.seen("POST /v1/me/password") {
		t.Fatalf("requests = %v, want POST /v1/me/password", rs.requests())
	}
	rs.mu.Lock()
	body := rs.bodies[0]
	rs.mu.Unlock()
	if !strings.Contains(body, "old-password-123") || !strings.Contains(body, "new-password-456") {
		t.Fatalf("body = %q, want currentPassword and password", body)
	}
	// stdout 只留机器可读的 JSON；提示走 stderr。改完旧凭据全失效，不提示的话用户会以为会话还在。
	if !strings.Contains(stdout, "sessionsRevoked") {
		t.Fatalf("stdout = %q, want the server JSON body only", stdout)
	}
	if !strings.Contains(stderr, "login") {
		t.Fatalf("stderr = %q, want a re-login hint", stderr)
	}
}

func TestPasswdRejectsWeakLocally(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, nil)
	feedStdin(t, "old-password-123\nshort\n")
	stderr := captureStderr(t, func() {
		if code := runPasswd([]string{"--server", rs.url()}); code != 30 {
			t.Errorf("exit = %d, want 30", code)
		}
	})
	if !strings.Contains(stderr, "8") {
		t.Fatalf("stderr = %q, want the minimum length stated", stderr)
	}
	if len(rs.requests()) != 0 {
		t.Fatalf("requests = %v, want none", rs.requests())
	}
}

// 服务端拒绝（当前口令不对，403）必须透成非零退出并说明原因，不能报成功。
func TestPasswdPropagatesBadCredentials(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"code":"bad_credentials","message":"current password is wrong"}`))
	})
	feedStdin(t, "wrong-old-1234\nnew-password-456\n")
	captureStderr(t, func() {
		if code := runPasswd([]string{"--server", rs.url()}); code != 30 {
			t.Errorf("exit = %d, want 30", code)
		}
	})
}

// 审计只记 actor，不记 token id：拿 PAT 的 agent 必须先能问出「我是谁、这枚令牌 scoped 到哪」，
// 否则多个 agent 共用凭据时归因只能靠猜。
func TestWhoAmIVerb(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, jsonHandler(`{"id":"u_svc","name":"svc-ci","credential":"token","tokenProject":"hello-win","tokenRole":"runner"}`))
	out := captureStdout(t, func() {
		if code := runWhoami([]string{"--server", rs.url()}); code != 0 {
			t.Fatalf("exit = %d, want 0", code)
		}
	})
	if !rs.seen("GET /v1/me") {
		t.Fatalf("requests = %v, want GET /v1/me", rs.requests())
	}
	if !strings.Contains(out, "svc-ci") || !strings.Contains(out, "hello-win") {
		t.Fatalf("stdout = %q, want the identity body", out)
	}
}

// token create 的明文只出现一次，但直接打 stdout 会顺带进终端记录/工单/agent transcript
// （本轮就真的发生过一次）。--out 把明文写进 0600 文件，stdout 只留 id。
func TestTokenCreateOutFileKeepsSecretOffStdout(t *testing.T) {
	isolateClientEnv(t)
	// 按 CONTRIBUTING 的口径运行时拼接，不在源文件里留可被密钥扫描命中的完整字面量。
	plain := "sek" + "ret-plain-" + "value"
	rs := startRec(t, jsonHandler(fmt.Sprintf(`{"id":"t_1","token":%q,"role":"runner"}`, plain)))
	out := filepath.Join(t.TempDir(), "pat.txt")
	stdout := captureStdout(t, func() {
		if code := runToken([]string{"create", "--project", "p1", "--role", "runner", "--out", out, "--server", rs.url()}); code != 0 {
			t.Fatalf("exit = %d, want 0", code)
		}
	})
	if strings.Contains(stdout, plain) {
		t.Fatalf("stdout leaked the plaintext token: %q", stdout)
	}
	if !strings.Contains(stdout, "t_1") {
		t.Fatalf("stdout = %q, want the token id", stdout)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), plain) {
		t.Fatalf("file = %q, want the plaintext token", strings.ReplaceAll(string(b), plain, "<token>"))
	}
	if fi, serr := os.Stat(out); serr != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("file mode = %v, want 0600", fi.Mode().Perm())
	}
}

// 不带 --out 时仍可打印明文（脚本要用），但必须给一条防误贴的 stderr 提示。
func TestTokenCreateWarnsWhenPrintingSecret(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, jsonHandler(fmt.Sprintf(`{"id":"t_2","token":%q,"role":"runner"}`, "sek"+"ret-plain-"+"value")))
	stderr := captureStderr(t, func() {
		captureStdout(t, func() {
			if code := runToken([]string{"create", "--project", "p1", "--server", rs.url()}); code != 0 {
				t.Fatalf("exit = %d, want 0", code)
			}
		})
	})
	if !strings.Contains(stderr, "--out") {
		t.Fatalf("stderr = %q, want a hint about --out", stderr)
	}
}

// 发布给团队用的第一个硬缺口：成员管理只有 HTTP 路由（server.go:227-229），CLI 与只读 UI 都没有

// 入口，加同事进项目只能手工调 API——违反「不得绕过 CLI」。
func TestProjectMemberVerbs(t *testing.T) {
	isolateClientEnv(t)
	cases := []struct {
		name string
		call func(url string) int
		want string
	}{
		{"list", func(u string) int { return runProject([]string{"member", "list", "--project", "p1", "--server", u}) }, "GET /v1/projects/p1/members"},
		{"add", func(u string) int {
			return runProject([]string{"member", "add", "--project", "p1", "--user", "u_runner", "--role", "runner", "--server", u})
		}, "POST /v1/projects/p1/members"},
		{"remove", func(u string) int {
			return runProject([]string{"member", "remove", "--project", "p1", "--user", "u_runner", "--server", u})
		}, "DELETE /v1/projects/p1/members/u_runner"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rs := startRec(t, jsonHandler(`{"ok":true}`))
			captureStdout(t, func() {
				if code := tc.call(rs.url()); code != 0 {
					t.Fatalf("exit = %d, want 0", code)
				}
			})
			if !rs.seen(tc.want) {
				t.Fatalf("requests = %v, want %s", rs.requests(), tc.want)
			}
		})
	}
}

// add 的 body 必须是服务端读的字段名（userId/role），拼错就是 422 bad_member。
func TestProjectMemberAddSendsUserIDAndRole(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, jsonHandler(`{"ok":true}`))
	captureStdout(t, func() {
		if code := runProject([]string{"member", "add", "--project", "p1", "--user", "u_runner", "--role", "maintainer", "--server", rs.url()}); code != 0 {
			t.Fatalf("exit = %d, want 0", code)
		}
	})
	rs.mu.Lock()
	body := rs.bodies[0]
	rs.mu.Unlock()
	if !strings.Contains(body, `"userId":"u_runner"`) || !strings.Contains(body, `"role":"maintainer"`) {
		t.Fatalf("body = %q, want userId and role", body)
	}
}

// 缺 --project / --user 时不发请求：否则会把「忘了写项目」变成一次 404。
func TestProjectMemberRejectsMissingArgs(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, nil)
	for _, args := range [][]string{
		{"member", "list", "--server", rs.url()},
		{"member", "add", "--project", "p1", "--server", rs.url()},
		{"member", "remove", "--server", rs.url()},
	} {
		captureStderr(t, func() {
			if code := runProject(args); code != 30 {
				t.Errorf("%v: exit = %d, want 30", args, code)
			}
		})
	}
	if len(rs.requests()) != 0 {
		t.Fatalf("requests = %v, want none", rs.requests())
	}
}

// 分页、附件序号、org 级令牌清点、服务端版本——都是「路由有、入口没有」的尾巴，
// 发布给团队后要么只能手工调 API，要么根本取不到（早期 run 列表、第二份附件、全部 PAT）。
func TestRunListSendsOffset(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, jsonHandler(`[]`))
	captureStdout(t, func() {
		if code := runRemoteRun([]string{"list", "--server", rs.url(), "--project", "p1", "--limit", "5", "--offset", "3"}); code != 0 {
			t.Errorf("exit = %d, want 0", code)
		}
	})
	if !rs.seen("GET /v1/runs?project=p1&limit=5&offset=3") {
		t.Fatalf("requests = %v, want offset=3", rs.requests())
	}
}

func TestTokenListAllCallsAdminEndpoint(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, jsonHandler(`[]`))
	captureStdout(t, func() {
		if code := runToken([]string{"list", "--all", "--server", rs.url()}); code != 0 {
			t.Fatalf("exit = %d, want 0", code)
		}
	})
	if !rs.seen("GET /v1/admin/tokens") {
		t.Fatalf("requests = %v, want GET /v1/admin/tokens", rs.requests())
	}
}

func TestServerInfoReportsContractMismatch(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, jsonHandler(`{"status":"ready","degraded":false,"version":"0.2.0","contract":"9"}`))
	out := captureStdout(t, func() {
		if code := runServerInfo([]string{"--server", rs.url()}); code != 0 {
			t.Fatalf("exit = %d, want 0", code)
		}
	})
	if !rs.seen("GET /readyz") {
		t.Fatalf("requests = %v, want GET /readyz", rs.requests())
	}
	if !strings.Contains(out, `"contract": "9"`) {
		t.Fatalf("stdout = %q, want the server body", out)
	}
}

// CLI-P3-6：run 的动词共用一个 FlagSet，此前 `run cancel --no-destroy` 会被静默接受，
// 用户以为失败现场被保留了。
func TestRunVerbRejectsForeignFlags(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, nil)
	stderr := captureStderr(t, func() {
		if code := runRemoteRun([]string{"cancel", "--server", rs.url(), "--run-id", "r1", "--no-destroy"}); code != 30 {
			t.Errorf("exit = %d, want 30", code)
		}
	})
	if !strings.Contains(stderr, "--no-destroy") {
		t.Fatalf("stderr = %q, want the rejected flag named", stderr)
	}
	if len(rs.requests()) != 0 {
		t.Fatalf("requests = %v, want none", rs.requests())
	}
}

// CLI-P3-5：events 此前 fmt.Print 原样吐响应体（无换行、无缩进），
// 终端上会与下一条提示符粘在一起。
func TestRunEventsPrintsPrettyJSON(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, jsonHandler(`[{"type":"run_created"},{"type":"verdict_final"}]`))
	stdout := captureStdout(t, func() {
		if code := runRemoteRun([]string{"events", "--server", rs.url(), "--run-id", "r1"}); code != 0 {
			t.Errorf("exit = %d, want 0", code)
		}
	})
	if !strings.HasSuffix(stdout, "\n") {
		t.Fatalf("stdout = %q, want trailing newline", stdout)
	}
	if !strings.Contains(stdout, "\n  {\n") {
		t.Fatalf("stdout = %q, want indented JSON", stdout)
	}
}

// logs/artifacts 的输出是流式字节，没有 JSON 形态：--json 要明说，不能默默忽略。
func TestRunStreamVerbsRejectJSONFlag(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("log line\n"))
	})
	stderr := captureStderr(t, func() {
		if code := runRemoteRun([]string{"logs", "--server", rs.url(), "--run-id", "r1", "--step", "build", "--json"}); code != 30 {
			t.Errorf("exit = %d, want 30", code)
		}
	})
	if !strings.Contains(stderr, "JSON") {
		t.Fatalf("stderr = %q, want the reason stated", stderr)
	}
}

// CLI-P3-11：服务端没给摘要时此前打印 "(sha )"，看起来像校验过空摘要。
func TestRunArtifactsStatesMissingChecksum(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-tar")
		_, _ = w.Write([]byte("tarbytes"))
	})
	out := filepath.Join(t.TempDir(), "artifacts.tar")
	stderr := captureStderr(t, func() {
		if code := runRemoteRun([]string{"artifacts", "--server", rs.url(), "--run-id", "r1", "--out", out}); code != 0 {
			t.Errorf("exit = %d, want 0", code)
		}
	})
	if strings.Contains(stderr, "(sha )") {
		t.Fatalf("stderr = %q, want no empty sha", stderr)
	}
	if !strings.Contains(stderr, "未做完整性校验") {
		t.Fatalf("stderr = %q, want the missing-checksum case named", stderr)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "tarbytes" {
		t.Fatalf("payload = %q", b)
	}
}

// P2-H：server 部署的状态目录里，v1 动词读的是已退休的本地 ledger。
// 只提示不够——`status` 会安静地打印空列表，看起来像「没有 run」。
func TestV1VerbsRefuseInServerMode(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PVE_CI_STATE_DIR", dir)
	t.Setenv("HOME", t.TempDir())
	writeServerStateDir(t, dir)

	cases := []struct {
		name string
		call func() int
	}{
		{"status", func() int { return runStatus([]string{"--json"}) }},
		{"logs", func() int { return runLogs([]string{"--run-id", "20261216T010101-p1-aaaa"}) }},
		{"reap", func() int { return runReap([]string{"--dry-run", "--config", "/nonexistent-for-test.json"}) }},
		{"vm destroy", func() int { return runVMDestroy([]string{"--vmid", "950"}) }},
		{"spare provision", func() int { return runSpareProvision([]string{}) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stderr := captureStderr(t, func() {
				if code := tc.call(); code != 30 {
					t.Errorf("exit = %d, want 30", code)
				}
			})
			if !strings.Contains(stderr, "v3 server 模式") {
				t.Fatalf("stderr = %q, want the server-mode refusal", stderr)
			}
		})
	}
}

// 机器上留着一个 server 的会话，不该让 `reap`/`audit` 突然改打远程：
// 目标必须显式给出。
func TestReapAndAuditNeedExplicitServerTarget(t *testing.T) {
	isolateClientEnv(t)
	t.Setenv("PVE_CI_STATE_DIR", t.TempDir())
	if err := saveSession(sessionFile{Server: "https://leftover.example.com", Token: "t", CSRF: "c"}); err != nil {
		t.Fatal(err)
	}
	rs := startRec(t, nil)
	captureStderr(t, func() {
		runReap([]string{"--dry-run", "--config", "/nonexistent-for-test.json"})
	})
	captureStderr(t, func() {
		runAudit([]string{"--config", "/nonexistent-for-test.json"})
	})
	if len(rs.requests()) != 0 {
		t.Fatalf("requests = %v, want none: 残留会话不能让 v1 动词改打远程", rs.requests())
	}
}

// CLI-P3-8：server 的回收与审计流水要能从 CLI 读到（此前客户端方法没有入口）。
func TestReapRemoteCallsAdminReap(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, jsonHandler(`{"dryRun":true,"actions":[]}`))
	stdout := captureStdout(t, func() {
		if code := runReap([]string{"--server", rs.url(), "--dry-run"}); code != 0 {
			t.Errorf("exit = %d, want 0", code)
		}
	})
	if !rs.seen("POST /v1/admin/reap") {
		t.Fatalf("requests = %v, want POST /v1/admin/reap", rs.requests())
	}
	var frame map[string]any
	if err := json.Unmarshal([]byte(stdout), &frame); err != nil {
		t.Fatalf("stdout = %q: %v", stdout, err)
	}
	if frame["dryRun"] != true {
		t.Fatalf("frame = %v, want dryRun echoed", frame)
	}
}

func TestReapLocalAndServerAreExclusive(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, nil)
	stderr := captureStderr(t, func() {
		if code := runReap([]string{"--server", rs.url(), "--local"}); code != 30 {
			t.Errorf("exit = %d, want 30", code)
		}
	})
	if !strings.Contains(stderr, "互斥") {
		t.Fatalf("stderr = %q, want the conflict named", stderr)
	}
	if len(rs.requests()) != 0 {
		t.Fatalf("requests = %v, want none", rs.requests())
	}
}

func TestAuditRemoteCallsAuditLog(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, jsonHandler(`[{"actor":"u_admin","action":"submit_run","target":"r1","result":"ok"}]`))
	captureStdout(t, func() {
		if code := runAudit([]string{"--server", rs.url(), "--project", "p1"}); code != 0 {
			t.Errorf("exit = %d, want 0", code)
		}
	})
	if !rs.seen("GET /v1/audit?project=p1") {
		t.Fatalf("requests = %v, want GET /v1/audit?project=p1", rs.requests())
	}
}

// CLI-P3-7：超限的 tar 直接开传时，服务端在半路断开，客户端只会看到一个网络错误，
// 看不出是「文件太大」。上传前先问上限。
func TestSnapshotUploadPrechecksFileSize(t *testing.T) {
	isolateClientEnv(t)
	var uploaded bool
	rs := startRec(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/limits" {
			_, _ = w.Write([]byte(`{"sourceBytes":8}`))
			return
		}
		uploaded = true
		_, _ = w.Write([]byte(`{"tarSha":"a","contentSha":"b"}`))
	})
	path := filepath.Join(t.TempDir(), "big.tar")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", 40)), 0o600); err != nil {
		t.Fatal(err)
	}
	stderr := captureStderr(t, func() {
		if code := runSnapshotUpload([]string{"--server", rs.url(), "--project", "p1", "--file", path}); code != 30 {
			t.Errorf("exit = %d, want 30", code)
		}
	})
	if uploaded {
		t.Fatal("超限文件仍然被上传了")
	}
	if !strings.Contains(stderr, "8") {
		t.Fatalf("stderr = %q, want the server limit stated", stderr)
	}
}

// 取不到上限（旧服务端、路径未实现）不能变成「不上传」：说清楚依据缺失，继续按服务端为准。
func TestSnapshotUploadContinuesWhenLimitsUnknown(t *testing.T) {
	isolateClientEnv(t)
	var uploaded bool
	rs := startRec(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/limits" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":"not_found","message":"no limits"}`))
			return
		}
		uploaded = true
		_, _ = w.Write([]byte(`{"tarSha":"a","contentSha":"b"}`))
	})
	path := filepath.Join(t.TempDir(), "small.tar")
	if err := os.WriteFile(path, []byte("tar"), 0o600); err != nil {
		t.Fatal(err)
	}
	stderr := captureStderr(t, func() {
		if code := runSnapshotUpload([]string{"--server", rs.url(), "--project", "p1", "--file", path}); code != 0 {
			t.Errorf("exit = %d, want 0", code)
		}
	})
	if !uploaded {
		t.Fatalf("requests = %v, want the upload to proceed with a warning", rs.requests())
	}
	if !strings.Contains(stderr, "上限") {
		t.Fatalf("stderr = %q, want the missing-limit fallback stated", stderr)
	}
}

// R2-CLI-8：本地会话属于 server A，logout 目标指向 B 时不能删 A 的会话文件——
// A 的会话并没有被吊销，删掉等于把 A 的凭据弄丢。
func TestLogoutKeepsSessionFileForOtherServer(t *testing.T) {
	isolateClientEnv(t)
	rsA := startRec(t, jsonHandler(`{}`))
	rsB := startRec(t, jsonHandler(`{}`))
	if err := saveSession(sessionFile{Server: rsA.url(), Token: "sess-a", CSRF: "csrf-a"}); err != nil {
		t.Fatal(err)
	}
	var code int
	out := captureStderr(t, func() { code = runLogout([]string{"--server", rsB.url()}) })
	if code != 0 {
		t.Fatalf("logout exit = %d, want 0 (target reached)", code)
	}
	if !rsB.seen("POST /v1/logout") {
		t.Fatalf("requests on B = %v, want POST /v1/logout", rsB.requests())
	}
	if _, err := os.Stat(sessionPath()); err != nil {
		t.Fatalf("session for %s removed by logout against %s: %v", rsA.url(), rsB.url(), err)
	}
	if !strings.Contains(out, "保留") {
		t.Fatalf("stderr = %q, want an explanation that the local session was kept", out)
	}
}

// PAT 注销没有发送会话凭据，本地会话文件必须原样保留。
func TestLogoutWithPATKeepsSessionFile(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, jsonHandler(`{}`))
	if err := saveSession(sessionFile{Server: rs.url(), Token: "sess-1", CSRF: "csrf-1"}); err != nil {
		t.Fatal(err)
	}
	var code int
	out := captureStderr(t, func() { code = runLogout([]string{"--server", rs.url(), "--token", "pat-1"}) })
	if code != 0 {
		t.Fatalf("logout exit = %d", code)
	}
	if _, err := os.Stat(sessionPath()); err != nil {
		t.Fatalf("session file removed by PAT logout: %v", err)
	}
	if !strings.Contains(out, "API token") {
		t.Fatalf("stderr = %q, want PAT note", out)
	}
	// R3-6：服务端 logout 只吊销 cookie 会话，用 PAT 打它会回 400 no_session。
	// 客户端知道自己这次是 token 认证，就不该发出这个必然失败的请求。
	if rs.seen("POST /v1/logout") {
		t.Fatalf("requests = %v, want no logout call when authenticating with a PAT", rs.requests())
	}
}

// R2-CLI-10：stdin 上传超过服务端上限要按参数问题（30）结束，而不是 infra（20）——
// 否则用户会以为网络抖动去重试，重试仍然超限。
func TestSnapshotUploadStdinOverLimitIsSchemaExit(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/limits" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"sourceBytes":10}`))
			return
		}
		// 必须真正读完 body：上限在本地读端触发，服务端提前回包会掩盖断流。
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"tarSha":"t","contentSha":"c"}`))
	})
	old := stdinReader
	stdinReader = strings.NewReader(strings.Repeat("x", 50))
	defer func() { stdinReader = old }()

	var code int
	out := captureStderr(t, func() {
		code = runSnapshotUpload([]string{"--project", "p1", "--server", rs.url()})
	})
	if code != 30 {
		t.Fatalf("exit=%d, want 30 (stderr=%s)", code, out)
	}
	if !strings.Contains(out, "超过服务端上限") {
		t.Fatalf("stderr = %q, want the over-limit explanation", out)
	}
}

// runner 提交 run 必须带 --config-sha，所以「读得到 sha」是 agent 链路的入口，
// 不是管理员专属。CLI 必须把已有的列表路由接上，否则只能靠人把 sha 口头传过去。
func TestConfigListFetchesShasAndPointsAtTheNewest(t *testing.T) {
	isolateClientEnv(t)
	body := `[{"project":"p1","sha":"aaaa1111","schemaVersion":"2","createdAt":"2026-12-25T00:00:00Z"},` +
		`{"project":"p1","sha":"bbbb2222","schemaVersion":"2","createdAt":"2026-12-24T00:00:00Z"}]`
	rs := startRec(t, jsonHandler(body))
	stdout := ""
	stderr := captureStderr(t, func() {
		stdout = captureStdout(t, func() {
			if code := runConfigList([]string{"--project", "p1", "--server", rs.url()}); code != 0 {
				t.Fatalf("exit = %d, want 0", code)
			}
		})
	})
	if !rs.seen("GET /v1/projects/p1/ci-configs") {
		t.Fatalf("requests = %v, want GET /v1/projects/p1/ci-configs", rs.requests())
	}
	if !strings.Contains(stdout, "aaaa1111") || !strings.Contains(stdout, "bbbb2222") {
		t.Fatalf("sha 没打出来：%s", stdout)
	}
	// 服务端按时间倒序，所以第一条才是要传给 --config-sha 的那个——不写这句提示，
	// 拿到列表的人有相当概率挑错一条，然后 run 以 config_invalid 收场。
	if !strings.Contains(stderr, "第一条") || !strings.Contains(stderr, "生效") {
		t.Errorf("没指出哪一条是当前生效的配置：%s", stderr)
	}
}

func TestConfigListRequiresProject(t *testing.T) {
	isolateClientEnv(t)
	out := captureStderr(t, func() {
		if code := runConfigList([]string{"--server", "https://x.example.test:8165"}); code != 30 {
			t.Fatalf("exit = %d, want 30", code)
		}
	})
	if !strings.Contains(out, "--project required") {
		t.Errorf("报错没点名缺 --project：%s", out)
	}
}
