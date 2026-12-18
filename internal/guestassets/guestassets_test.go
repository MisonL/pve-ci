package guestassets

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestAllScriptsEmbedded(t *testing.T) {
	names, err := Names()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"pre-checks.ps1", "run-step.ps1", "stage-verify.ps1", "watchdog.ps1",
	}
	if len(names) != len(want) {
		t.Fatalf("scripts = %v, want %d entries", names, len(want))
	}
	for i, n := range want {
		if names[i] != n {
			t.Fatalf("scripts[%d] = %s, want %s", i, names[i], n)
		}
	}
	set, err := SHA256Set()
	if err != nil {
		t.Fatal(err)
	}
	for n, sum := range set {
		if len(sum) != 64 {
			t.Fatalf("%s sha = %q", n, sum)
		}
	}
}

func TestBOMContract(t *testing.T) {
	if err := VerifyBOM(); err != nil {
		t.Fatal(err)
	}
}

// run-step 契约：必须有 AppLog 参数与见证盖戳实现；witness 语义不得只写 out.log。
func TestRunStepAppLogContract(t *testing.T) {
	b, err := fs.ReadFile(FS(), "run-step.ps1")
	if err != nil {
		t.Fatal(err)
	}
	// -LiteralPath 防通配符：AppLog 来自 ci.json，即使上游校验漏了也不得被 PS 当通配符解析。
	for _, must := range []string{"$AppLog", "WriteAllBytes", "Test-Path -LiteralPath $AppLog"} {
		if !bytes.Contains(b, []byte(must)) {
			t.Errorf("run-step.ps1 missing %q", must)
		}
	}
}

// run-step 契约：stdout/stderr 必须并发读（ReadToEndAsync）。
// 顺序 ReadToEnd 遇到向 stderr 猛写的被测程序会填满管道缓冲，整步死锁到超时。
func TestRunStepPipesAreDrainedConcurrently(t *testing.T) {
	b, err := fs.ReadFile(FS(), "run-step.ps1")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(b, []byte("ReadToEndAsync")) || bytes.Count(b, []byte("ReadToEndAsync")) < 2 {
		t.Fatal("run-step.ps1 must drain stdout/stderr via ReadToEndAsync (x2)")
	}
	if bytes.Contains(b, []byte(".StandardOutput.ReadToEnd()")) || bytes.Contains(b, []byte(".StandardError.ReadToEnd()")) {
		t.Fatal("run-step.ps1 must not call blocking ReadToEnd sequentially")
	}
}

// 有 pwsh 时做语法解析：guest 脚本必须能被 PowerShell 解析（不执行）。
func TestGuestScriptsParseUnderPowerShell(t *testing.T) {
	pwsh, err := exec.LookPath("pwsh")
	if err != nil {
		t.Skip("pwsh not installed")
	}
	names, err := Names()
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		src, rerr := fs.ReadFile(FS(), n)
		if rerr != nil {
			t.Fatal(rerr)
		}
		dir := t.TempDir()
		f := filepath.Join(dir, n)
		if err := os.WriteFile(f, src, 0o600); err != nil {
			t.Fatal(err)
		}
		script := fmt.Sprintf(
			"$t=$null;$e=$null;[System.Management.Automation.Language.Parser]::ParseFile('%s',[ref]$t,[ref]$e)>$null;if($e.Count -gt 0){exit 1}", f)
		if out, perr := exec.Command(pwsh, "-NoProfile", "-Command", script).CombinedOutput(); perr != nil {
			t.Fatalf("%s failed to parse: %v %s", n, perr, out)
		}
	}
}
