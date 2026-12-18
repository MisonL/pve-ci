package ciproj

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func load(t *testing.T, content string) (*Project, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "ci.json")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(p)
}

const validJSON = `{
  "schemaVersion": 2,
  "project": "demoapp-uninstaller",
  "repoDir": "/Volumes/Work/code/demoapp-uninstaller",
  "source": { "requireClean": false, "allowedDirty": ["testdata/"] },
  "build": [
    { "id": "build", "cmd": "bash scripts/build.sh", "cwd": ".", "shell": "bash", "timeout": "5m" }
  ],
  "buildGuards": [
    { "type": "filesExist", "paths": ["bin/a.exe"] },
    { "type": "peSubsystem", "file": "bin/a.exe", "expect": 3 }
  ],
  "stage": [
    { "from": "bin/a.exe", "to": "C:\\ci\\a.exe" }
  ],
  "vm": { "template": 899, "clone": "linked", "network": "default-dhcp", "cpu": 4, "memoryMiB": 6144,
          "startupTimeout": "8m", "stabilityWindow": "60s", "vmAgeDeadline": "90m" },
  "policy": { "maxParallel": 1, "keepOnFailure": false,
              "failureRetain": { "workWindow": "08:00-22:00", "workRetain": "60m", "idleRetain": "30m" },
              "retainHardTtl": "2h", "runDeadline": "130m", "artifactsDir": "~/.local/state/pve-ci",
              "reuse": { "resultCache": true, "maxCacheAgeHours": 72, "warmSpare": 1, "spareMaxAgeHours": 24 } },
  "steps": [
    { "id": "pre-checks", "kind": "builtin", "run": "C:\\ci\\pre-checks.ps1", "timeout": "2m" },
    { "id": "selftest", "run": { "shell": "cmd", "command": "C:\\ci\\selftest-amd64.exe" },
      "timeout": "2m", "expectedExitCodes": [0] }
  ]
}`

func TestLoadValid(t *testing.T) {
	p, err := load(t, validJSON)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if p.SchemaVersion != 2 || len(p.Steps) != 2 || p.Steps[1].Run.Shell != "cmd" {
		t.Fatalf("parsed = %+v", p)
	}
	if p.Build[0].TimeoutDuration() != 5*time.Minute {
		t.Fatalf("build timeout = %v", p.Build[0].TimeoutDuration())
	}
	if p.Steps[1].TimeoutDuration() != 2*time.Minute {
		t.Fatalf("step timeout = %v", p.Steps[1].TimeoutDuration())
	}
}

func TestUnknownTopLevelKeyRejected(t *testing.T) {
	bad := `{"schemaVersion":2,"project":"x","repoDir":"/r","source":{"requireClean":false,"allowedDirty":[]},
	  "build":[],"buildGuards":[],"stage":[],"vm":{"template":899,"clone":"linked","network":"default-dhcp","cpu":1,"memoryMiB":1024,"startupTimeout":"8m","stabilityWindow":"60s","vmAgeDeadline":"90m"},
	  "policy":{"maxParallel":1,"keepOnFailure":false,"failureRetain":{"workWindow":"08:00-22:00","workRetain":"60m","idleRetain":"30m"},"retainHardTtl":"2h","runDeadline":"130m","artifactsDir":"x","reuse":{"resultCache":true,"maxCacheAgeHours":72,"warmSpare":1,"spareMaxAgeHours":24}},
	  "steps":[],"bogus":1}`
	if _, err := load(t, bad); err == nil {
		t.Fatal("unknown top-level key must be rejected")
	}
}

func TestNeedsClosure(t *testing.T) {
	bad := validJSON
	// 引用不存在的 step
	bad = replaceOnce(t, bad, `"timeout": "2m", "expectedExitCodes": [0] }`,
		`"timeout": "2m", "expectedExitCodes": [0], "needs": ["ghost"] }`)
	if _, err := load(t, bad); err == nil {
		t.Fatal("needs referencing missing step must fail")
	}
	// 循环引用
	cycle := replaceOnce(t, validJSON, `{ "id": "pre-checks", "kind": "builtin", "run": "C:\\ci\\pre-checks.ps1", "timeout": "2m" }`,
		`{ "id": "pre-checks", "kind": "builtin", "run": "C:\\ci\\pre-checks.ps1", "timeout": "2m", "needs": ["selftest"] }`)
	if _, err := load(t, cycle); err == nil {
		t.Fatal("needs cycle must fail")
	}
}

func TestTimeoutOutOfTable(t *testing.T) {
	bad := replaceOnce(t, validJSON, `"timeout": "2m", "expectedExitCodes": [0] }`, `"timeout": "99m", "expectedExitCodes": [0] }`)
	if _, err := load(t, bad); err == nil {
		t.Fatal("timeout outside §5.11.1 table must fail (budget single source)")
	}
}

func TestBuiltinOnlyForPreChecks(t *testing.T) {
	bad := replaceOnce(t, validJSON, `{ "id": "selftest", "run":`, `{ "id": "selftest", "kind": "builtin", "run":`)
	if _, err := load(t, bad); err == nil {
		t.Fatal("kind=builtin outside pre-checks must fail")
	}
}

func TestFailureRetainParsed(t *testing.T) {
	p, err := load(t, validJSON)
	if err != nil {
		t.Fatal(err)
	}
	fr := p.Policy.FailureRetain
	if fr.WorkRetainDuration() != 60*time.Minute || fr.IdleRetainDuration() != 30*time.Minute {
		t.Fatalf("failureRetain = %+v", fr)
	}
	if p.Policy.RetainHardTTLDuration() != 2*time.Hour {
		t.Fatalf("hard ttl = %v", p.Policy.RetainHardTTLDuration())
	}
	if err := fr.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	bad := FailureRetain{WorkWindow: "25:00-99:00", WorkRetain: "60m", IdleRetain: "30m"}
	if err := bad.Validate(); err == nil {
		t.Fatal("invalid window must fail")
	}
}

func replaceOnce(t *testing.T, s, old, new string) string {
	t.Helper()
	for i := 0; i+len(old) <= len(s); i++ {
		if s[i:i+len(old)] == old {
			return s[:i] + new + s[i+len(old):]
		}
	}
	t.Fatalf("pattern not found: %q", old)
	return ""
}

func TestLogPathMustBeUnderCI(t *testing.T) {
	bad := replaceOnce(t, validJSON, `"timeout": "2m", "expectedExitCodes": [0] }`,
		`"timeout": "2m", "expectedExitCodes": [0], "logPath": "C:\\Windows\\x.log" }`)
	if _, err := load(t, bad); err == nil {
		t.Fatal("logPath outside C:\\ci\\ must fail (silent infra red otherwise)")
	}
}

func TestStageFromDotDotSegmentOnly(t *testing.T) {
	good := replaceOnce(t, validJSON, `"from": "bin/a.exe", "to": "C:\\ci\\a.exe"`, `"from": "bin/a..b.exe", "to": "C:\\ci\\a..b.exe"`)
	if _, err := load(t, good); err != nil {
		t.Fatalf("a..b.exe must be legal: %v", err)
	}
	bad := replaceOnce(t, validJSON, `"from": "bin/a.exe", "to": "C:\\ci\\a.exe"`, `"from": "bin/../etc/passwd", "to": "C:\\ci\\x"`)
	if _, err := load(t, bad); err == nil {
		t.Fatal("dotdot segment must be rejected")
	}
}

func TestBuildEnvNameRejected(t *testing.T) {
	bad := strings.Replace(validJSON, `"timeout": "5m" }`, `"timeout": "5m", "env": {"GOOD": "1", "BAD-NAME": "2"} }`, 1)
	if _, err := load(t, bad); err == nil || !strings.Contains(err.Error(), "env") {
		t.Fatalf("err = %v, want invalid env name", err)
	}
}

// logPath/stdoutLog 走与 guest 读路径同一谓词：Win32 别名与通配符在配置期就拒绝，并归一成规范形式。
func TestLogPathAliasesRejectedAndNormalized(t *testing.T) {
	for _, bad := range []string{
		`C:\ci\..\Users\Public\run.log`,
		`C:\ci\logs\run.log.`,
		`C:\ci\logs\run.log `,
		`C:\ci\logs\a*.log`,
		`C:\ci\logs\a[1].log`,
	} {
		esc := strings.ReplaceAll(bad, `\`, `\\`)
		cfg := replaceOnce(t, validJSON, `"timeout": "2m", "expectedExitCodes": [0] }`,
			`"timeout": "2m", "expectedExitCodes": [0], "logPath": "`+esc+`" }`)
		if _, err := load(t, cfg); err == nil {
			t.Errorf("logPath %q must be rejected at config time", bad)
		}
	}
	cfg := replaceOnce(t, validJSON, `"timeout": "2m", "expectedExitCodes": [0] }`,
		`"timeout": "2m", "expectedExitCodes": [0], "logPath": "c:/CI/logs/run.log" }`)
	p, err := load(t, cfg)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	found := ""
	for _, st := range p.Steps {
		if st.LogPath != "" {
			found = st.LogPath
		}
	}
	if found != `C:\ci\logs\run.log` {
		t.Fatalf("logPath = %q, want canonical C:\\ci\\logs\\run.log", found)
	}
}
