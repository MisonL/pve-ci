package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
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

// 旧服务端（没有 queue 段的 capacity）不能被读成「队列健康」：必须报检查失败并说明版本嫌疑。
func TestWatchQueueCheckFailsWhenServerHasNoQueue(t *testing.T) {
	isolateClientEnv(t)
	rs := watchQueueServer(t, `{"allocations":{"c1":[]}}`)
	var code int
	out := captureStdout(t, func() {
		code = runWatch([]string{"--server", rs.url(), "--token", "ptk-test",
			"--backups", freshBackups(t, time.Minute), "--queue-max-wait", "10m"})
	})
	if code == 0 {
		t.Fatalf("exit = 0, want non-zero when the queue could not be read:\n%s", out)
	}
	if !strings.Contains(out, "queue_check_failed") {
		t.Fatalf("stdout = %s, want queue_check_failed", out)
	}
	if strings.Contains(out, `"queueChecked":true`) {
		t.Fatalf("stdout = %s, must not claim the queue was checked", out)
	}
}

// 阈值恰好等于队首等待时长时不该报（> 而不是 >=），钉住这条边界。
func TestWatchQueueThresholdIsStrictlyGreater(t *testing.T) {
	isolateClientEnv(t)
	rs := watchQueueServer(t, `{"allocations":{"c1":[]},"queue":{"c1":{"depth":1,"headRunId":"r1",
		"headProject":"p1","headQueuedForSeconds":600,"byProject":{"p1":1}}}}`)
	var code int
	out := captureStdout(t, func() {
		code = runWatch([]string{"--server", rs.url(), "--token", "ptk-test",
			"--backups", freshBackups(t, time.Minute), "--queue-max-wait", "10m"})
	})
	if code != 0 || strings.Contains(out, "queue_backlog") {
		t.Fatalf("wait == threshold must not alert: exit=%d out=%s", code, out)
	}
}

// 已登录会话也是凭据：只看 --token / PVE_CI_TOKEN 会把「先 login 再跑 watch」这种
// 常规用法误判成没凭据，队列检查静默跳过。
func TestWatchQueueCheckAcceptsSavedSession(t *testing.T) {
	isolateClientEnv(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	cfg := filepath.Join(home, ".config", "pve-ci")
	if err := os.MkdirAll(cfg, 0o700); err != nil {
		t.Fatal(err)
	}
	sess := `{"server":"PLACEHOLDER","token":"tok-1","csrf":"c-1","name":"admin","createdAt":"2026-12-31T00:00:00Z","lastUsedAt":"2026-12-31T00:00:00Z"}`
	rs := watchQueueServer(t, `{"allocations":{"c1":[]},"queue":{"c1":{"depth":2,"headRunId":"r1",
		"headProject":"p1","headQueuedForSeconds":3600,"byProject":{"p1":2}}}}`)
	sess = strings.Replace(sess, "PLACEHOLDER", rs.url(), 1)
	if err := os.WriteFile(filepath.Join(cfg, "client.json"), []byte(sess), 0o600); err != nil {
		t.Fatal(err)
	}
	var code int
	out := captureStdout(t, func() {
		code = runWatch([]string{"--server", rs.url(), "--backups", freshBackups(t, time.Minute),
			"--queue-max-wait", "10m"})
	})
	if code == 0 || !strings.Contains(out, "queue_backlog") {
		t.Fatalf("session-only credentials must still run the queue check: exit=%d out=%s", code, out)
	}
}
