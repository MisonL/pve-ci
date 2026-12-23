package verdict

import (
	"bufio"
	"bytes"
	"encoding/json"
	"reflect"
	"testing"
)

// 状态、失败分类、nextAction 闭集（v3 附录 A / §25.5）
func TestCodeTableExhaustive(t *testing.T) {
	// 由 cliexit 测试覆盖映射；此处钉死 verdict 侧闭集常量
	if len(AllStatuses) != 3 {
		t.Fatalf("statuses = %v", AllStatuses)
	}
	for _, fc := range AllFailureClasses {
		if !ValidFailureClass(fc) {
			t.Fatalf("failureClass %q should be valid", fc)
		}
	}
	if ValidFailureClass("oops") {
		t.Fatal("unknown failure class must be invalid")
	}
	for _, na := range []string{"", "inspect-logs", "run-reap", "fix-preflight:template", "human:inspect-vm:912"} {
		if err := ValidNextAction(na); err != nil {
			t.Fatalf("nextAction %q: %v", na, err)
		}
	}
	for _, na := range []string{"retry", "inspect-logs-now", "human:", "fix-preflight:"} {
		if err := ValidNextAction(na); err == nil {
			t.Fatalf("nextAction %q must be invalid", na)
		}
	}
}

// 候选 verdict 永不进 stdout；stdout 只允许一帧最终 JSON，进度走 stderr。
func TestCandidateNeverPrinted(t *testing.T) {
	var out, errb bytes.Buffer
	e := NewEmitter(&out, &errb)
	cand := &Candidate{Status: StatusPassed, RunID: "r1"}
	_ = e.Progress(map[string]any{"phase": "build"})
	_ = e.Progress(map[string]any{"phase": "vm_started"})
	final := cand.Final()
	if err := e.Final(final); err != nil {
		t.Fatalf("Final: %v", err)
	}
	// stdout 恰好一个 JSON 对象
	dec := json.NewDecoder(&out)
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		t.Fatalf("stdout frame decode: %v (%q)", err, out.String())
	}
	if dec.More() {
		t.Fatalf("stdout must contain exactly one verdict frame, got %q", out.String())
	}
	if e.StdoutFrames() != 1 {
		t.Fatalf("stdout frames = %d, want 1", e.StdoutFrames())
	}
	// stderr 两行 NDJSON
	sc := bufio.NewScanner(&errb)
	n := 0
	for sc.Scan() {
		n++
		var p map[string]any
		if err := json.Unmarshal(sc.Bytes(), &p); err != nil {
			t.Fatalf("stderr line not NDJSON: %q", sc.Text())
		}
	}
	if n != 2 {
		t.Fatalf("stderr ndjson lines = %d, want 2", n)
	}
}

const goldenVerdict = `{
  "schemaVersion": 2, "runId": "20261213T023000-demoapp-e5f6", "identity": "sha256:aa", "preKey": "sha256:bb",
  "action": "done", "status": "passed", "evidence": "this-run", "cachedFromRunId": null, "cachedAgeHours": null,
  "failureClass": null, "errorKind": null, "retryable": false,
  "source": {"sha": "dde3e02", "dirty": ["testdata/"]},
  "template": {"vmid": 899, "digest": "sha256:cc"},
  "vm": {"vmid": 912, "spare": true},
  "attestation": {"nonce": "n1", "machineGuid": "g1", "bootId": "b1", "preChecksSha": "sha256:dd", "hashReconcile": true},
  "steps": [{"id": "selftest", "state": "passed", "attempt": 1, "exitCode": 0, "durationMs": 1234, "log": "steps/selftest.log", "assertsPassed": 2}],
  "attempts": [{"vmid": 912, "class": "infra_failed", "reason": "clone retry"}],
  "checks": {"hashReconcile": true, "preChecks": true, "teardown": true, "teardownSkipped": false},
  "timings": {"build": 10, "boot": 20, "steps": 30, "teardown": 5},
  "cleanup": {"destroyed": true, "isoDeleted": true, "retainUntil": null},
  "nextAction": null,
  "archive": "demoapp-uninstaller/2026-12-13/20261213T023000-demoapp-e5f6",
  "flags": {"keepOnFailure": false, "noDestroy": false, "force": false}
}`

func TestSchemaRoundTrip(t *testing.T) {
	var v Verdict
	if err := json.Unmarshal([]byte(goldenVerdict), &v); err != nil {
		t.Fatalf("unmarshal golden: %v", err)
	}
	if v.SchemaVersion != 2 || v.Status != "passed" || v.VM.Spare != true || len(v.Steps) != 1 {
		t.Fatalf("parsed verdict = %+v", v)
	}
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var a, c map[string]any
	_ = json.Unmarshal([]byte(goldenVerdict), &a)
	_ = json.Unmarshal(b, &c)
	if !reflect.DeepEqual(a, c) {
		t.Fatalf("roundtrip mismatch:\n%v\n%v", a, c)
	}
}
