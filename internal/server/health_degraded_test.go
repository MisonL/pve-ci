package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// worker 降级（宿主不可达）时，状态必须能从 HTTP 出口看到：
// 此前 degraded 只活在 worker 进程内，/healthz 与 /readyz 永远报 ok/ready，
// 运维只能去翻日志。降级不改变就绪语义（仍能收 run，只是排队等待），
// 但必须在响应里显式标出。
func TestHealthEndpointsExposeWorkerDegradedState(t *testing.T) {
	fx := newServerFx(t)
	readBody := func(rec *httptest.ResponseRecorder) map[string]any {
		t.Helper()
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("body %q: %v", rec.Body.String(), err)
		}
		return body
	}

	// 正常态
	rec := fx.do("GET", "/healthz", "", "", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("healthz = %d", rec.Code)
	}
	if body := readBody(rec); body["degraded"] != false {
		t.Fatalf("healthz degraded = %v, want false", body["degraded"])
	}

	// 宿主不可达 → 收敛失败 → worker 进入降级态。
	fx.tr.On("QmList", nil, errors.New("ssh: connect to host 198.51.100.9 port 22: Connection timed out"))
	if _, err := fx.s.cfg.Worker.RunOnce(context.Background()); err != nil {
		t.Fatalf("worker round: %v", err)
	}
	if !fx.s.cfg.Worker.Degraded() {
		t.Fatal("worker must be degraded after a failed reconcile")
	}

	rec = fx.do("GET", "/readyz", "", "", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("readyz must stay 200 while degraded (server still accepts runs): %d", rec.Code)
	}
	body := readBody(rec)
	if body["degraded"] != true {
		t.Fatalf("readyz must report degraded=true, got %v (%s)", body["degraded"], rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "degraded") {
		t.Fatalf("readyz body must mention degraded: %s", rec.Body.String())
	}
	// 只报 degraded=true 等于说「坏了」不说「坏在哪」：运维得能直接看出是宿主不可达还是存储读失败。
	reason, ok := body["degradedReason"].(string)
	if !ok || reason == "" {
		t.Fatalf("readyz must explain the degraded state: %s", rec.Body.String())
	}
	if !strings.Contains(reason, "Connection timed out") {
		t.Fatalf("degradedReason = %q, want the reconcile error", reason)
	}
	// /readyz 不需要凭据，所以宿主地址按仓库的统一出口口径脱敏。
	if strings.Contains(reason, "198.51.100.9") {
		t.Fatalf("degradedReason leaks the raw host address: %q", reason)
	}
	if !strings.Contains(reason, "[REDACTED-IP]") {
		t.Fatalf("degradedReason = %q, want the redacted address placeholder", reason)
	}
	// /healthz 同一份 meta，不能只在一侧有。
	rec = fx.do("GET", "/healthz", "", "", "", "")
	if got, _ := readBody(rec)["degradedReason"].(string); got != reason {
		t.Fatalf("healthz degradedReason = %q, want same as readyz %q", got, reason)
	}
}
