package pvetransport

import (
	"os"
	"os/exec"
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

// wrapper 的正则校验必须真的生效（bash 里 =~ 右侧加引号会被当字面量）。
func TestWrapperRejectsQuotedRegexRHS(t *testing.T) {
	b, err := os.ReadFile(wrapperScriptPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "=~ '") {
		t.Fatal("wrapper must not quote the RHS of =~; use regex variables")
	}
}

// 真跑 wrapper 的参数校验与动词分派（假 id/qm，不依赖 PVE）。
func TestWrapperValidatesArguments(t *testing.T) {
	wrapper, err := filepath.Abs(wrapperScriptPath)
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	for name, body := range map[string]string{
		"qm":    "#!/bin/sh\nprintf '%s\\n' \"qm $*\"\n",
		"pvesh": "#!/bin/sh\nprintf '%s\\n' \"pvesh $*\"\n",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	short, _ := os.Hostname()
	if i := strings.IndexByte(short, '.'); i >= 0 {
		short = short[:i]
	}
	cases := []struct {
		name, verb, stdin string
		code              int
		want              string
	}{
		{"qm-list", "qm-list", "", 0, "qm list"},
		{"config-899", "qm-config", "899\n", 0, "qm config 899"},
		{"config-100", "qm-config", "100\n", 65, "vmid outside 900-999"},
		{"extra-line", "qm-config", "950\n950\n", 65, "extra input line"},
		{"bad-verb", "qm;rm", "", 65, "bad verb"},
		{"bad-tags", "qm-set-tags", "950\na b\n", 65, "bad tags"},
		{"tags-ok", "qm-set-tags", "950\npve-ci;ok\n", 0, "qm set 950 --tags pve-ci;ok"},
		{"clone-template", "qm-clone", "899\nci-x\nd\n", 65, "vmid outside 900-999"},
		{"clone-bad-name", "qm-clone", "950\nBAD\nd\n", 65, "bad clone name"},
		{"clone-ok", "qm-clone", "950\nci-abc\ndesc\n", 0, "qm clone 899 950 --full 0 --name ci-abc --description desc"},
		{"iso-ok", "qm-set-scsi-iso", "950\nhdd:iso/ci-abc.iso\n", 0, "qm set 950 --scsi1 hdd:iso/ci-abc.iso"},
		{"iso-uppercase-runid", "qm-set-scsi-iso", "950\nhdd:iso/ci-20261217T031112-hellowin-d9c5.iso\n", 0, "qm set 950 --scsi1 hdd:iso/ci-20261217T031112-hellowin-d9c5.iso"},
		{"iso-media-cdrom", "qm-set-scsi-iso", "950\nhdd:iso/ci-20261217T031629-hellowin-93cf.iso,media=cdrom\n", 0, "qm set 950 --scsi1 hdd:iso/ci-20261217T031629-hellowin-93cf.iso,media=cdrom"},
		{"iso-bad", "qm-set-scsi-iso", "950\nhdd:iso/evil.iso\n", 65, "bad iso volid"},
		{"probe-outside", "exposure-probe", "8.8.8.8\n", 66, "ip outside CI network"},
		{"argc-65", "qm-guest-exec", "950\n0\n0\n65\nx\n", 65, "argc out of range"},
		{"argc-0", "qm-guest-exec", "950\n0\n0\n0\n", 65, "argc out of range"},
		{"guest-arg-bad", "qm-guest-exec", "950\n0\n0\n1\na;b\n", 65, "guest arg rejected"},
		{"guest-exec-ok", "qm-guest-exec", "950\n60\n0\n2\npowershell\n-NoProfile\n", 0, "qm guest exec 950 --synchronous 0 --timeout 60 -- powershell -NoProfile"},
		{"guest-arg-winpath", "qm-guest-exec", "950\n60\n0\n3\npowershell\n-File\nC:\\ci\\run-step.ps1\n", 0, "qm guest exec 950 --synchronous 0 --timeout 60 -- powershell -File C:\\ci\\run-step.ps1"},
		{"guest-pid-bad", "qm-guest-exec-status", "950\nabc\n", 65, "bad pid"},
		{"protection-bad", "qm-set-protection", "950\n2\n", 65, "bad protection flag"},
		{"pvesh-node-status", "pvesh-get", "/nodes/" + short + "/status\n", 0, "pvesh get /nodes/" + short + "/status"},
		{"pvesh-extra-line", "pvesh-get", "/nodes/" + short + "/status\nextra\n", 65, "extra input line"},
		{"pvesh-bad-path", "pvesh-get", "/nodes/" + short + "/evil\n", 66, "pvesh path not allowed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			harness := `id() { echo 0; }; export PATH="$1:$PATH"; . "$2"`
			cmd := exec.Command("bash", "-c", harness, "_", bin, wrapper)
			cmd.Stdin = strings.NewReader(tc.stdin)
			cmd.Env = append(os.Environ(), "SSH_ORIGINAL_COMMAND="+tc.verb)
			out, err := cmd.CombinedOutput()
			code := 0
			if err != nil {
				if ee, ok := err.(*exec.ExitError); ok {
					code = ee.ExitCode()
				} else {
					t.Fatalf("run: %v", err)
				}
			}
			if code != tc.code {
				t.Fatalf("exit = %d, want %d; out=%q", code, tc.code, out)
			}
			if !strings.Contains(string(out), tc.want) {
				t.Fatalf("output %q missing %q", out, tc.want)
			}
		})
	}
}

// 大 payload 经管道传输时 dd 会先读到短块；缺少 fullblock 会在 64 KiB 处截断。
func TestWrapperDDUsesFullblock(t *testing.T) {
	b, err := os.ReadFile(wrapperScriptPath)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "dd of=") {
			continue
		}
		n++
		if !strings.Contains(line, "iflag=count_bytes,fullblock") {
			t.Errorf("dd line missing fullblock: %s", line)
		}
	}
	if n == 0 {
		t.Fatal("no dd lines found in wrapper")
	}
}
