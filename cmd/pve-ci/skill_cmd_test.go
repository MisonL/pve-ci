package main

import (
	"os"
	"path/filepath"
	"regexp"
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
		"| 10 | build_failed |", "| 20 | build_infra_failed | true |", "| 30 | config_invalid |", "| 50 | internal |",
		"| 1 | (wrapper/tool) |", "| 2 | (usage) |",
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

// P3：SKILL.md 中出现的 pve-ci 旗标必须真实存在于命令定义（防文档引用不存在的旗标）。
func TestSkillFlagsExist(t *testing.T) {
	flagRe := regexp.MustCompile(`fs\.(?:Bool|String|Duration|Int)\(\s*"([a-z-]+)"`)
	defined := map[string]bool{}
	files, _ := filepath.Glob("*.go")
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		for _, m := range flagRe.FindAllStringSubmatch(string(b), -1) {
			defined[m[1]] = true
		}
	}
	skill, err := os.ReadFile(filepath.Join("..", "..", "skill", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	usedRe := regexp.MustCompile(`--([a-z][a-z-]+)`)
	checkLines := func(name, text string) {
		for _, line := range strings.Split(text, "\n") {
			// 只扫"可执行调用形态"（反引号包裹的 pve-ci 命令），frontmatter 与禁则里的反例（如 --skiplist）不算
			if !strings.Contains(line, "`pve-ci ") {
				continue
			}
			for _, m := range usedRe.FindAllStringSubmatch(line, -1) {
				if !defined[m[1]] {
					t.Errorf("%s references undefined flag --%s (line: %s)", name, m[1], strings.TrimSpace(line))
				}
			}
		}
	}
	checkLines("skill/SKILL.md", string(skill))
	// Round-4：references/*.md 同样是给 Agent 的可执行指引，其中 `pve-ci ...` 行的旗标也要存在。
	refs, _ := filepath.Glob(filepath.Join("..", "..", "skill", "references", "*.md"))
	if len(refs) == 0 {
		t.Fatal("skill/references/*.md not found")
	}
	for _, ref := range refs {
		b, rerr := os.ReadFile(ref)
		if rerr != nil {
			t.Fatal(rerr)
		}
		checkLines(filepath.Base(ref), string(b))
	}
}

// --target-dir 指到任意目录时直接 RemoveAll 会删掉用户数据：
// 只有「不存在/空目录/符号链接/看起来是 pve-ci skill 安装」的目标才允许替换。
func TestSkillInstallRefusesToWipeForeignDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "important")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(dir, "important.txt")
	if err := os.WriteFile(keep, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	var code int
	out := captureStderr(t, func() { code = runSkill([]string{"install", "--target-dir", dir}) })
	if code != 30 {
		t.Fatalf("exit = %d, want 30", code)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("foreign target must stay untouched: %v (stderr %s)", err, out)
	}

	// 不存在的目标照常安装（符号链接）。
	fresh := filepath.Join(t.TempDir(), "skills", "pve-ci")
	out = captureStdout(t, func() {
		code = runSkill([]string{"install", "--target-dir", fresh})
	})
	if code != 0 {
		t.Fatalf("fresh install exit = %d (stderr %s)", code, out)
	}
	fi, err := os.Lstat(fresh)
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("install must create symlink: %v %v", fi, err)
	}
}

// --target-dir 指向仓库 skill 源目录会把源删掉再链到不存在的自身：必须拒绝。
func TestSkillInstallRefusesSourceDirTarget(t *testing.T) {
	src, err := filepath.Abs(skillSourceDir())
	if err != nil {
		t.Fatal(err)
	}
	var code int
	out := captureStderr(t, func() { code = runSkill([]string{"install", "--target-dir", src}) })
	if code != 30 {
		t.Fatalf("exit = %d, want 30 (stderr %s)", code, out)
	}
	if _, err := os.Stat(filepath.Join(src, "SKILL.md")); err != nil {
		t.Fatalf("skill source must stay intact: %v", err)
	}
}
