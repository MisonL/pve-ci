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
  "repoDir": "/opt/apps/demoapp-uninstaller",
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
		t.Fatal("timeout outside allowed timeout budget must fail (budget single source)")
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

// project 会成为归档路径的第一段（<project>/<YYYY>/<MM>/<DD>/<runID>）：必须是合法项目
// slug（schema.ValidProjectSlug），否则 ../ 之类的值会让归档写出状态目录。
func TestProjectMustBeValidSlug(t *testing.T) {
	for _, bad := range []string{"../../../../tmp/pwn", "../p1", "P1", "a b", "proj/sub", ".hidden", "-lead", "p1_", "proj..x"} {
		raw := strings.Replace(validJSON, `"project": "demoapp-uninstaller"`, `"project": "`+bad+`"`, 1)
		if _, err := load(t, raw); err == nil {
			t.Errorf("project %q must be rejected", bad)
		}
	}
	for _, ok := range []string{"demoapp-uninstaller", "p1", "a-b-c"} {
		raw := strings.Replace(validJSON, `"project": "demoapp-uninstaller"`, `"project": "`+ok+`"`, 1)
		if _, err := load(t, raw); err != nil {
			t.Errorf("project %q should be accepted: %v", ok, err)
		}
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

// assert 里的 guest 路径（fileExists/fileAbsent/recordProbe/powershell.script）在配置期就要
// 过与 guest 读路径同一套谓词：否则提交能过、VM 拉起来跑完步骤才在 probe 阶段报 infra。
func withAssert(t *testing.T, a string) (*Project, error) {
	t.Helper()
	cfg := strings.Replace(validJSON,
		`{ "id": "selftest", "run": { "shell": "cmd", "command": "C:\\ci\\selftest-amd64.exe" },
      "timeout": "2m", "expectedExitCodes": [0] }`,
		`{ "id": "selftest", "run": { "shell": "cmd", "command": "C:\\ci\\selftest-amd64.exe" },
      "timeout": "2m", "expectedExitCodes": [0], "assert": `+a+` }`, 1)
	if cfg == validJSON {
		t.Fatal("fixture replace failed")
	}
	return load(t, cfg)
}

func TestAssertGuestPathsValidatedAtParse(t *testing.T) {
	for _, tc := range []struct{ name, assert, want string }{
		{"fileExists non-ascii", `{"fileExists": ["C:\\ci\\logs\\中文.log"]}`, "assert path"},
		{"fileAbsent space", `{"fileAbsent": ["C:\\ci\\a b.log"]}`, "assert path"},
		{"fileExists dotdot", `{"fileExists": ["C:\\ci\\..\\Windows\\win.ini"]}`, "assert path"},
		{"recordProbe dotdot", `{"recordProbe": "..\\x.json"}`, "recordProbe"},
		{"recordProbe space", `{"recordProbe": "bad name.json"}`, "recordProbe"},
		{"powershell space", `{"powershell": {"script": "a b.ps1", "expectExit": 0}}`, "powershell.script"},
		{"powershell colon", `{"powershell": {"script": "a:b.ps1", "expectExit": 0}}`, "powershell.script"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := withAssert(t, tc.assert); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
	p, err := withAssert(t, `{"fileExists": ["c:/ci/evidence/ok.json"], "recordProbe": "probe-1.json",
		"powershell": {"script": "checks/a.ps1", "expectExit": 0}}`)
	if err != nil {
		t.Fatalf("valid assert rejected: %v", err)
	}
	a := p.Steps[1].Assert
	if a.FileExists[0] != `C:\ci\evidence\ok.json` {
		t.Errorf("fileExists not normalized: %q", a.FileExists[0])
	}
	if a.RecordProbe != "probe-1.json" {
		t.Errorf("recordProbe = %q", a.RecordProbe)
	}
	if a.Powershell.Script != `checks\a.ps1` {
		t.Errorf("powershell.script = %q", a.Powershell.Script)
	}
}

// 暂存目标必须在 C:\ci\ 下：C:\ 根目标（可覆盖系统盘根目录文件）在配置期就拒绝，
// 不要等到组装 ISO 时以可重试的 infra_failed 收场。
func TestStageTargetMustBeUnderCICi(t *testing.T) {
	bad := replaceOnce(t, validJSON, `"from": "bin/a.exe", "to": "C:\\ci\\a.exe"`, `"from": "bin/a.exe", "to": "C:\\fx64.reg"`)
	if _, err := load(t, bad); err == nil || !strings.Contains(err.Error(), "stage.to") {
		t.Fatalf("drive-root stage target must be rejected at config time, err = %v", err)
	}
	// 嵌套目录同样非法（单一事实来源在 guestRelLayout），这里一并钉住。
	nested := replaceOnce(t, validJSON, `"from": "bin/a.exe", "to": "C:\\ci\\a.exe"`, `"from": "bin/a.exe", "to": "C:\\ci\\sub\\a.exe"`)
	if _, err := load(t, nested); err == nil {
		t.Fatal("nested stage target must be rejected by the same rule")
	}
}

// WIN-P2-5：stage.from 的配置期口径此前只查「绝对路径 + .. 段」，比远端构建后端宽得多。
// 反斜杠、%、尾随点/空格、`<>|*?` 这些能过 ci.json，一路走到远端才失败，并被归成可重试
// 的 infra_failed（确定性配置错误被反复重试，verdict 还指不到 ci.json）。
func TestParseRejectsStageFromBeyondBackendPredicate(t *testing.T) {
	// 每一项都是 ci.json 里的 JSON 字面量原文（含引号）。
	bad := []string{`"bin\\app.exe"`, `"bin/%TEMP%.exe"`, `"bin/a p.exe."`, `"bin/a<p>.exe"`,
		`"bin\\..\\a.exe"`, `"C:/Windows/a.exe"`}
	for _, lit := range bad {
		raw := strings.Replace(validJSON, `"from": "bin/a.exe"`, `"from": `+lit, 1)
		if _, err := Parse([]byte(raw), "test"); err == nil {
			t.Errorf("stage.from %s must be rejected at config time", lit)
		} else if !strings.Contains(err.Error(), "stage.from") {
			t.Errorf("stage.from %s rejected for the wrong reason: %v", lit, err)
		}
	}
}

// WIN-P2-4：只差大小写的 stage.to 在 Windows 上是同一个文件，互相覆盖。
// 此前只在 AssembleTree 里查，配置期放行 → 到组装 ISO 才失败 → infra_failed。
func TestParseRejectsCaseCollidingStageTargets(t *testing.T) {
	raw := strings.Replace(validJSON,
		`{ "from": "bin/a.exe", "to": "C:\\ci\\a.exe" }`,
		`{ "from": "bin/a.exe", "to": "C:\\ci\\a.exe" }, { "from": "bin/a.exe", "to": "C:\\ci\\A.EXE" }`, 1)
	if _, err := Parse([]byte(raw), "test"); err == nil {
		t.Fatal("case-only differing stage.to must be rejected at config time")
	} else if !strings.Contains(err.Error(), "collide") {
		t.Fatalf("unexpected error: %v", err)
	}
	// 合法目标不能顺手被拒
	if _, err := Parse([]byte(validJSON), "test"); err != nil {
		t.Fatalf("valid stage must parse: %v", err)
	}
}

// WIN-P2-4 的另一半：manifest 行用两个空格分隔摘要与路径，guest 侧 stage-verify.ps1 按
// `-split "  "` 且要求恰好两段。名字里写连续空格会让那一行变三段 → exit 3（读成「缺
// manifest」）。前导空格同理。配置期就要拒掉。
func TestParseRejectsSpaceShapesInStageTarget(t *testing.T) {
	for _, to := range []string{`C:\\ci\\my  app.exe`, `C:\\ci\\ app.exe`} {
		raw := strings.Replace(validJSON, `"to": "C:\\ci\\a.exe"`, `"to": "`+to+`"`, 1)
		if _, err := Parse([]byte(raw), "test"); err == nil {
			t.Errorf("stage.to %s must be rejected at config time", to)
		} else if !strings.Contains(err.Error(), "space") {
			t.Errorf("stage.to %s rejected for the wrong reason: %v", to, err)
		}
	}
}

// R2-PIPE-9：这些形状错误此前通过配置校验，到运行期才炸（白烧一次 VM 准备）。
func TestStepShapeValidations(t *testing.T) {
	cases := []struct{ name, old, new string }{
		{"zero-template", `"template": 899`, `"template": 0`},
		{"unknown-shell", `{ "id": "selftest", "run": { "shell": "cmd", "command": "C:\\ci\\selftest-amd64.exe" }`,
			`{ "id": "selftest", "run": { "shell": "sh", "command": "C:\\ci\\selftest-amd64.exe" }`},
		{"empty-exit-codes", `"timeout": "2m", "expectedExitCodes": [0] }`, `"timeout": "2m" }`},
		{"empty-powershell-script", `"timeout": "2m", "expectedExitCodes": [0] }`,
			`"timeout": "2m", "expectedExitCodes": [0], "assert": {"powershell": {"script": "  "}} }`},
		{"logpath-harness-file", `"timeout": "2m", "expectedExitCodes": [0] }`,
			`"timeout": "2m", "expectedExitCodes": [0], "logPath": "C:\\ci\\step.seq" }`},
		{"logpath-ci-root", `"timeout": "2m", "expectedExitCodes": [0] }`,
			`"timeout": "2m", "expectedExitCodes": [0], "logPath": "C:\\ci" }`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := load(t, replaceOnce(t, validJSON, tc.old, tc.new)); err == nil {
				t.Fatalf("%s: must be rejected at config time", tc.name)
			}
		})
	}
}

// 公开示例 examples/hello-win/ci.json 必须始终是合法 ci.json（此前无任何测试读取它）。
func TestExampleHelloWinCIJSON(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "examples", "hello-win", "ci.json"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := Parse(raw, "examples/hello-win/ci.json")
	if err != nil {
		t.Fatalf("Parse examples/hello-win/ci.json: %v", err)
	}
	if p.Project != "hello-win" || len(p.Steps) == 0 {
		t.Fatalf("unexpected parsed project: %+v", p)
	}
}
