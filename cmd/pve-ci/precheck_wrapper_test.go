package main

import (
	"encoding/json"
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
