package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MisonL/pve-ci/internal/preflight"
)

// wrapper 契约：非 0 即调度器跳过；alert 必须逐项带 state/skipped reason，不得伪装 ready。
func TestWrapperExitMapping(t *testing.T) {
	fail := preflight.Result{Ready: false, Items: []preflight.Item{
		{ID: "template", State: "fail", Reason: "checks failed: protection"},
		{ID: "storage-iso", State: "skipped", Reason: "offline-safe"},
		{ID: "ssh", State: "ok"},
	}}
	code, alert := wrapperOutput(fail)
	if code != 1 {
		t.Fatalf("code=%d, want 1", code)
	}
	var parsed struct {
		Ready bool `json:"ready"`
		Items []struct {
			ID     string `json:"id"`
			State  string `json:"state"`
			Reason string `json:"reason"`
		} `json:"items"`
	}
	if err := json.Unmarshal(alert, &parsed); err != nil {
		t.Fatalf("alert json: %v", err)
	}
	if parsed.Ready {
		t.Fatal("alert must not fake ready")
	}
	if len(parsed.Items) != 3 {
		t.Fatalf("items=%d", len(parsed.Items))
	}
	joined := string(alert)
	for _, must := range []string{"template", "fail", "offline-safe"} {
		if !strings.Contains(joined, must) {
			t.Errorf("alert missing %q", must)
		}
	}
	ok := preflight.Result{Ready: true, Items: []preflight.Item{{ID: "ssh", State: "ok"}}}
	code2, alert2 := wrapperOutput(ok)
	if code2 != 0 || alert2 != nil {
		t.Fatalf("ready case: code=%d alert=%v", code2, alert2)
	}
}

// 包装器契约：任何非 0 退出都必须留下 durable alert。此前配置读取失败直接 return 1，
// 调度器只看到「跳过」而没有任何告警文件，故障不可见。
func TestWrapperConfigFailureWritesAlert(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("PVE_CI_STATE_DIR", stateDir)
	var code int
	captureStderr(t, func() {
		code = runPrecheckWrapper([]string{"--config", filepath.Join(t.TempDir(), "missing.json"), "--json"})
	})
	if code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	entries, err := os.ReadDir(filepath.Join(stateDir, "alerts"))
	if err != nil || len(entries) == 0 {
		t.Fatalf("config failure must write an alert: entries=%d err=%v", len(entries), err)
	}
	b, err := os.ReadFile(filepath.Join(stateDir, "alerts", entries[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"ready":false`) || !strings.Contains(string(b), "config") {
		t.Fatalf("alert must record config failure: %s", b)
	}
}
