package main

import (
	"strings"
	"testing"
)

// 服务端已经接受可选的 priority（internal/server/handlers_runs.go），但提交入口不接它
// 就等于没有：一期串行 lane 下想插队只能等 aging。这里补 `run submit --priority N`，
// 并且越界在客户端就拦（省一次往返，也别把「填了 100」当成拿到了最高优先级）。

func TestRunSubmitSendsPriority(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, jsonHandler(`{"runId":"r1","state":"queued"}`))
	var code int
	captureStdout(t, func() {
		code = runRemoteRun([]string{"submit", "--project", "p1",
			"--tar-sha", "tar", "--config-sha", "cfg",
			"--priority", "9", "--server", rs.url()})
	})
	if code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
	rs.mu.Lock()
	body := rs.bodies[0]
	rs.mu.Unlock()
	if !strings.Contains(body, `"priority":9`) {
		t.Fatalf("body = %s, want priority 9", body)
	}
}

// 不带 --priority 时请求体里不能出现该字段：老服务端按未知字段一律 400，
// 静默带上会让默认路径在所有旧部署上坏掉。
func TestRunSubmitOmitsPriorityByDefault(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, jsonHandler(`{"runId":"r1","state":"queued"}`))
	captureStdout(t, func() {
		if code := runRemoteRun([]string{"submit", "--project", "p1",
			"--tar-sha", "tar", "--config-sha", "cfg",
			"--server", rs.url()}); code != 0 {
			t.Fatalf("exit = %d, want 0", code)
		}
	})
	rs.mu.Lock()
	body := rs.bodies[0]
	rs.mu.Unlock()
	if strings.Contains(body, "priority") {
		t.Fatalf("body = %s, want no priority field when the flag is absent", body)
	}
}

// 越界在本地拒、不发请求，且消息说清范围。
func TestRunSubmitRejectsOutOfRangePriorityLocally(t *testing.T) {
	isolateClientEnv(t)
	for _, v := range []string{"11", "-1"} {
		rs := startRec(t, nil)
		var code int
		out := captureStderr(t, func() {
			captureStdout(t, func() {
				code = runRemoteRun([]string{"submit", "--project", "p1",
					"--tar-sha", "tar", "--config-sha", "cfg",
					"--priority", v, "--server", rs.url()})
			})
		})
		if code != 30 {
			t.Errorf("--priority %s: exit = %d, want 30 (stderr=%s)", v, code, out)
		}
		if !strings.Contains(out, "0-10") {
			t.Errorf("--priority %s: stderr must state the range: %s", v, out)
		}
		if reqs := rs.requests(); len(reqs) != 0 {
			t.Errorf("--priority %s: requests = %v, want none", v, reqs)
		}
	}
}
