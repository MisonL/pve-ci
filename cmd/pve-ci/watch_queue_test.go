package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/version"
)

// 巡检此前只看「服务活着没」和「备份新不新」，不看队列。一期是串行 lane，
// 排队超时会静默结算成 queue_refused（12-26/12-27 两条就是这么过的：服务是 ready 的，
// 备份也是新的，但没有一条 run 真跑起来）。这条 finding 让「卡住了」在巡检里可见。

func watchQueueServer(t *testing.T, capacity string) *recServer {
	t.Helper()
	return startRec(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/readyz":
			_, _ = w.Write([]byte(`{"status":"ready","degraded":false,"version":"0.1.3","contract":"` +
				version.ContractVersion + `"}`))
		case "/v1/capacity":
			_, _ = w.Write([]byte(capacity))
		default:
			http.NotFound(w, r)
		}
	})
}

func TestWatchReportsQueueBacklog(t *testing.T) {
	isolateClientEnv(t)
	rs := watchQueueServer(t, `{"allocations":{"c1":[]},"queue":{"c1":{"depth":3,"headRunId":"r1",
		"headProject":"p1","headQueuedForSeconds":2400,"byProject":{"p1":3}}}}`)
	var code int
	out := captureStdout(t, func() {
		code = runWatch([]string{"--server", rs.url(), "--token", "ptk-test",
			"--backups", freshBackups(t, time.Minute), "--queue-max-wait", "10m"})
	})
	if code == 0 {
		t.Fatalf("exit = 0, want non-zero for a queue backlog:\n%s", out)
	}
	if !strings.Contains(out, "queue_backlog") {
		t.Fatalf("stdout = %s, want queue_backlog finding", out)
	}
	if !strings.Contains(out, "40m") {
		t.Fatalf("stdout = %s, want the wait spelled out (40m)", out)
	}
}

// 队首没超阈值就不该报——夜间回归本来就会有一条在跑，队列空是常态但短暂排队不是故障。
func TestWatchQueueHealthyBelowThreshold(t *testing.T) {
	isolateClientEnv(t)
	rs := watchQueueServer(t, `{"allocations":{"c1":[]},"queue":{"c1":{"depth":1,"headRunId":"r1",
		"headProject":"p1","headQueuedForSeconds":60,"byProject":{"p1":1}}}}`)
	var code int
	out := captureStdout(t, func() {
		code = runWatch([]string{"--server", rs.url(), "--token", "ptk-test",
			"--backups", freshBackups(t, time.Minute), "--queue-max-wait", "10m"})
	})
	if code != 0 {
		t.Fatalf("exit = %d, want 0:\n%s", code, out)
	}
	if strings.Contains(out, "queue_backlog") {
		t.Fatalf("stdout = %s, want no queue finding", out)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("stdout must stay JSON: %v\n%s", err, out)
	}
	if doc["queueChecked"] != true {
		t.Fatalf("stdout = %s, want queueChecked true", out)
	}
}

// 没凭据时不猜：capacity 是要鉴权的读口，匿名访问拿不到队列。跳过必须显式写进输出，
// 否则「没报队列问题」会被读成「队列是健康的」。
func TestWatchSkipsQueueWithoutCredentials(t *testing.T) {
	isolateClientEnv(t)
	rs := watchQueueServer(t, `{}`)
	var code int
	out := captureStdout(t, func() {
		code = runWatch([]string{"--server", rs.url(),
			"--backups", freshBackups(t, time.Minute), "--queue-max-wait", "10m"})
	})
	if code != 0 {
		t.Fatalf("exit = %d, want 0 (skipping is not a failure):\n%s", code, out)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("stdout must stay JSON: %v\n%s", err, out)
	}
	if v, ok := doc["queueChecked"].(bool); !ok || v {
		t.Fatalf("stdout = %s, want queueChecked false", out)
	}
	for _, r := range rs.requests() {
		if strings.Contains(r, "capacity") {
			t.Fatalf("requests = %v, want no capacity call without credentials", rs.requests())
		}
	}
}
