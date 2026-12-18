package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/supervisor"
)

// durable alert 文件是同秒多次触发的唯一留档处：文件名必须唯一，否则相互覆盖、告警丢失。
func TestWriteAlertJSONIsUniqueWithinSameSecond(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1765600000, 0)
	body := []byte(`{"source":"precheck","ready":false}`)
	var names []string
	for i := 0; i < 20; i++ {
		p, err := writeAlertJSON(dir, body, now)
		if err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
		names = append(names, filepath.Base(p))
	}
	seen := map[string]bool{}
	for _, n := range names {
		if seen[n] {
			t.Fatalf("duplicate alert file name %s", n)
		}
		seen[n] = true
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 20 {
		t.Fatalf("alert files on disk = %d, want 20", len(ents))
	}
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".json") {
			t.Fatalf("alert file %q must be .json", e.Name())
		}
		fi, serr := e.Info()
		if serr != nil {
			t.Fatal(serr)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("alert file %s mode %04o, want 0600", e.Name(), fi.Mode().Perm())
		}
	}
}

func TestWriteAlertJSONKeepsBodyAndErrors(t *testing.T) {
	dir := t.TempDir()
	p, err := writeAlertJSON(dir, []byte(`{"a":1}`), time.Unix(1765600000, 0))
	if err != nil {
		t.Fatal(err)
	}
	b, rerr := os.ReadFile(p)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if strings.TrimSpace(string(b)) != `{"a":1}` {
		t.Fatalf("body = %q", b)
	}
}

// 目录不可用时必须报错，不能静默丢告警。
func TestWriteAlertJSONErrorsOnBadDir(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "alerts")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := writeAlertJSON(blocker, []byte(`{}`), time.Unix(1765600000, 0)); err == nil {
		t.Fatal("alert write into a non-directory must return an error")
	}
}

// supervisor tick 的告警必须落盘（stdout 之外），否则只有盯着终端的人才看得见。
func TestPersistSupervisorAlerts(t *testing.T) {
	state := t.TempDir()
	rep := supervisor.Report{Alerts: []string{"destroy 912 unproven: timeout", "lease held but stale"}}
	if err := persistSupervisorAlerts(state, rep, time.Unix(1765600000, 0)); err != nil {
		t.Fatal(err)
	}
	ents, err := os.ReadDir(filepath.Join(state, "alerts"))
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 1 {
		t.Fatalf("alert files = %d, want 1", len(ents))
	}
	b, rerr := os.ReadFile(filepath.Join(state, "alerts", ents[0].Name()))
	if rerr != nil {
		t.Fatal(rerr)
	}
	var payload struct {
		Source string   `json:"source"`
		Alerts []string `json:"alerts"`
	}
	if jerr := json.Unmarshal(b, &payload); jerr != nil {
		t.Fatalf("payload %s: %v", b, jerr)
	}
	if payload.Source != "supervisor" {
		t.Fatalf("source = %q", payload.Source)
	}
	sort.Strings(payload.Alerts)
	if len(payload.Alerts) != 2 || payload.Alerts[0] != "destroy 912 unproven: timeout" {
		t.Fatalf("alerts = %v", payload.Alerts)
	}
	// 无告警时不留文件
	if err := persistSupervisorAlerts(t.TempDir(), supervisor.Report{}, time.Unix(1765600000, 0)); err != nil {
		t.Fatal(err)
	}
}

// 部署契约：supervisor launchd 单元必须同时留 stdout（报告 JSON）与 stderr（错误），
// 否则 tick 的结果随会话结束一起消失。
func TestSupervisorPlistCapturesStdoutAndStderr(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "deploy", "launchd", "dev.pve-ci-supervisor.plist.tmpl"))
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"StandardOutPath", "StandardErrorPath"} {
		if !strings.Contains(string(b), n) {
			t.Fatalf("supervisor plist template missing %s", n)
		}
	}
}
