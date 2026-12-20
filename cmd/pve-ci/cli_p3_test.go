package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// 没给 --vmid 时打 usage：只说 "vmid 0 outside 900-999" 让人不知道缺哪个旗标。
func TestVMDestroyWithoutVMIDShowsUsage(t *testing.T) {
	var code int
	out := captureStderr(t, func() { code = runVMDestroy(nil) })
	if code != 30 {
		t.Fatalf("exit = %d, want 30", code)
	}
	if !strings.Contains(out, "-vmid") {
		t.Fatalf("usage must show the -vmid flag, got %q", out)
	}
}

// --phase 是闭集，未知取值会让检查项按错误的阶段跑。
func TestPreflightRejectsUnknownPhase(t *testing.T) {
	var code int
	out := captureStderr(t, func() { code = runPreflight([]string{"--phase", "no-such-phase"}) })
	if code != 30 {
		t.Fatalf("exit = %d, want 30 (stderr %q)", code, out)
	}
	if !strings.Contains(out, "unknown --phase") {
		t.Fatalf("stderr = %q", out)
	}
}

// token list 不给 --project 会拼出 /v1/projects//tokens，报错答非所问。
func TestTokenListRequiresProject(t *testing.T) {
	var code int
	out := captureStderr(t, func() { code = runToken([]string{"list"}) })
	if code != 30 {
		t.Fatalf("exit = %d, want 30", code)
	}
	if !strings.Contains(out, "token list: --project required") {
		t.Fatalf("stderr = %q", out)
	}
}

// --timeout 0 此前被静默改成 30s：以为不限时，实际只等半分钟。
func TestRunWaitRejectsNonPositiveTimeout(t *testing.T) {
	for _, v := range []string{"0", "-5s"} {
		var code int
		out := captureStderr(t, func() {
			code = runRemoteRun([]string{"wait", "--run-id", "20261216T010101-p1-abcd", "--timeout", v})
		})
		if code != 30 {
			t.Errorf("--timeout %s exit = %d, want 30", v, code)
		}
		if !strings.Contains(out, "--timeout") {
			t.Errorf("--timeout %s stderr = %q", v, out)
		}
	}
}

// spare status --json 空态必须是 []，不是 null。
func TestSpareStatusJSONEmptyIsArray(t *testing.T) {
	t.Setenv("PVE_CI_STATE_DIR", t.TempDir())
	var code int
	out := captureStdout(t, func() { code = runSpareStatus([]string{"--json"}) })
	if code != 0 {
		t.Fatalf("exit = %d", code)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("spare status --json: %v (%q)", err, out)
	}
	if string(got["readySpares"]) != "[]" {
		t.Fatalf("empty readySpares = %s, want []", got["readySpares"])
	}
}
