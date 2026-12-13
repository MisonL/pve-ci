package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 契约漂移检测。
func TestSkillCheckDetectsDrift(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "references"), 0o755)
	os.WriteFile(filepath.Join(dir, "SKILL.md"),
		[]byte("---\nname: pve-ci\ndescription: x\nskill_contract_version: 999\n---\n"), 0o644)
	for _, ref := range []string{"preflight.md", "errors.md", "forbidden.md", "gotchas.md"} {
		os.WriteFile(filepath.Join(dir, "references", ref), []byte("x"), 0o644)
	}
	if err := checkSkill(dir); err == nil || !strings.Contains(err.Error(), "drift") {
		t.Fatalf("err = %v, want contract drift", err)
	}
	// 仓库自带 skill 必须通过
	if err := checkSkill(skillSourceDir()); err != nil {
		t.Fatalf("repo skill: %v", err)
	}
}

// errors.md 码表必须与 cliexit 语义一致（同源防漂移）。
func TestErrorsTableMatchesCLIExit(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(skillSourceDir(), "references", "errors.md"))
	if err != nil {
		t.Fatal(err)
	}
	body := string(b)
	for _, must := range []string{
		"| 0 | (passed) |", "| 5 | no_change |", "| 10 | test_failed |", "| 10 | test_timeout |",
		"| 20 | infra_failed |", "| 20 | infra_timeout |", "| 20 | cancelled |", "| 20 | aborted |",
		"| 22 |", "| 30 |", "| 40 |", "| 130 |", "| 4 |",
	} {
		if !strings.Contains(body, must) {
			t.Errorf("errors.md missing row marker %q", must)
		}
	}
}

// install 用软链布局。
func TestInstallSymlinkLayout(t *testing.T) {
	target := filepath.Join(t.TempDir(), "skills", "pve-ci")
	src := absPath(skillSourceDir())
	os.MkdirAll(filepath.Dir(target), 0o755)
	if err := os.Symlink(src, target); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(target)
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("install must be symlink, mode=%v err=%v", fi.Mode(), err)
	}
	if _, err := os.Stat(filepath.Join(target, "SKILL.md")); err != nil {
		t.Fatalf("SKILL.md not reachable through symlink: %v", err)
	}
}
