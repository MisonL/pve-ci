package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/pipeline"
)

// run id 直接进 glob：通配符/路径分隔符会匹配到别的归档或跳出 namespace。
func TestLogsRejectsInvalidRunID(t *testing.T) {
	t.Setenv("PVE_CI_STATE_DIR", t.TempDir())
	for _, args := range [][]string{
		{"--run-id", "../x"},
		{"--run-id", "*"},
		{"--pin", "*"},
	} {
		var code int
		out := captureStderr(t, func() { code = runLogs(args) })
		if code != 30 {
			t.Errorf("%v exit=%d, want 30", args, code)
		}
		if !strings.Contains(out, "invalid run id") {
			t.Errorf("%v stderr = %q, want invalid run id", args, out)
		}
	}
}

// --json 时 --pin 必须输出单帧 JSON，而不是纯文本 "pinned ..."。
func TestLogsPinJSON(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("PVE_CI_STATE_DIR", stateDir)
	runID := "20261216T010101-p1-abcd"
	dir := filepath.Join(stateDir, "p1", "2026", "12", "16", runID)
	if err := os.MkdirAll(filepath.Join(dir, "steps"), 0o700); err != nil {
		t.Fatal(err)
	}
	var code int
	out := captureStdout(t, func() { code = runLogs([]string{"--pin", runID, "--json"}) })
	if code != 0 {
		t.Fatalf("exit = %d", code)
	}
	var got map[string]string
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("pin --json must emit JSON, got %q: %v", out, err)
	}
	if got["pinned"] != runID {
		t.Fatalf("payload = %v", got)
	}
	if _, err := os.Stat(filepath.Join(dir, ".pinned")); err != nil {
		t.Fatalf("pin marker missing: %v", err)
	}
}

// status --json --reconcile 必须是单帧 JSON：两段输出会让第二段被消费者丢掉。
func TestStatusJSONFrameIsSingleDocument(t *testing.T) {
	rep := &pipeline.Report{Adopted: []string{"a"}, Freed: []string{"901"}}
	frame := statusJSONFrame(rep, []map[string]any{{"runId": "r1"}})
	b, err := json.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}
	var back map[string]json.RawMessage
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatalf("frame must be one JSON document: %v", err)
	}
	if _, ok := back["reconcile"]; !ok {
		t.Fatalf("reconcile section missing: %s", b)
	}
	if _, ok := back["runs"]; !ok {
		t.Fatalf("runs section missing: %s", b)
	}
	// 没有 reconcile 时不出现该键（避免 --reconcile 未开时输出 null）。
	plain, _ := json.Marshal(statusJSONFrame(nil, []any{}))
	if strings.Contains(string(plain), "reconcile") {
		t.Fatalf("plain status must not carry reconcile key: %s", plain)
	}
	_ = time.Now
}

// R2-CLI-11：run id 语法对但本机没有该归档，是参数/输入问题（30），不是 infra（20）。
func TestLogsMissingArchiveIsSchemaExit(t *testing.T) {
	t.Setenv("PVE_CI_STATE_DIR", t.TempDir())
	for _, args := range [][]string{
		{"--run-id", "20261216T010101-p1-abcd"},
		{"--pin", "20261216T010101-p1-abcd"},
	} {
		var code int
		out := captureStderr(t, func() { code = runLogs(args) })
		if code != 30 {
			t.Errorf("%v exit=%d, want 30 (stderr=%s)", args, code, out)
		}
		if !strings.Contains(out, "archive not found") {
			t.Errorf("%v stderr = %q, want archive-not-found", args, out)
		}
	}
}
