package pvetransport

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// wrapperScriptPath 指向部署脚本；契约测试保证 Go 动词表与宿主脚本同源。
const wrapperScriptPath = "../../deploy/pve-host/pve-ci-host"

func wrapperVerbsFromScript(t *testing.T) map[string]bool {
	t.Helper()
	b, err := os.ReadFile(wrapperScriptPath)
	if err != nil {
		t.Fatalf("read wrapper: %v", err)
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "VERBS=") {
			continue
		}
		raw := strings.TrimSuffix(strings.TrimPrefix(line, "VERBS="), `"`)
		raw = strings.TrimPrefix(raw, `"`)
		set := map[string]bool{}
		for _, v := range strings.Fields(raw) {
			set[v] = true
		}
		return set
	}
	t.Fatalf("VERBS= line not found in %s", wrapperScriptPath)
	return nil
}

func TestWrapperVerbTablesMatch(t *testing.T) {
	script := wrapperVerbsFromScript(t)
	if len(script) == 0 {
		t.Fatal("empty VERBS table in wrapper")
	}
	for verb := range wrapperVerbs {
		if !script[verb] {
			t.Errorf("Go verb %q missing from wrapper VERBS", verb)
		}
	}
	for verb := range script {
		if _, ok := wrapperVerbs[verb]; !ok {
			t.Errorf("wrapper verb %q missing from Go table", verb)
		}
	}
}

// 参数只能走 stdin：wrapper 里不得出现 shell 求值或内联 sh -c。
func TestWrapperNeverEvaluatesPayload(t *testing.T) {
	b, err := os.ReadFile(wrapperScriptPath)
	if err != nil {
		t.Fatal(err)
	}
	body := string(b)
	for _, bad := range []string{"eval ", `bash -c "`, "$(echo "} {
		if strings.Contains(body, bad) {
			t.Errorf("wrapper must not contain %q", bad)
		}
	}
	if regexp.MustCompile(`(^|[^A-Za-z])sh -c`).MatchString(body) {
		t.Error("wrapper must not contain a bare sh -c")
	}
	for verb := range wrapperVerbs {
		if strings.ContainsAny(verb, " ;&|") {
			t.Errorf("verb %q has forbidden characters", verb)
		}
	}
	// The only permitted bash -c is the exposure probe: a constant script
	// that only reads validated positional parameters.
	if strings.Count(body, "bash -c '") != 1 {
		t.Errorf("exactly one constant bash -c call expected (exposure probe)")
	}
}

// 探针删除的受控白名单：只匹配 ci-log-probe-*.jsonl。
func TestMirrorProbeDeleteGuarded(t *testing.T) {
	b, err := os.ReadFile(filepath.Clean(wrapperScriptPath))
	if err != nil {
		t.Fatal(err)
	}
	body := string(b)
	if !strings.Contains(body, "ci-log-probe-*.jsonl") || !strings.Contains(body, "bad probe path") {
		t.Fatal("probe delete must be path-guarded in the wrapper")
	}
}
