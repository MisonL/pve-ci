// pve-ci skill install|where|check：skill 分发与契约自检。
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/MisonL/pve-ci/internal/version"
)

func skillSourceDir() string {
	for _, c := range []string{"skill", "../../skill", filepath.Join(filepath.Dir(os.Args[0]), "..", "skill")} {
		if _, err := os.Stat(filepath.Join(c, "SKILL.md")); err == nil {
			return c
		}
	}
	return "skill"
}

// checkSkill 校验 frontmatter/契约版本/references 四件。
func checkSkill(dir string) error {
	b, err := os.ReadFile(filepath.Join(dir, "SKILL.md"))
	if err != nil {
		return fmt.Errorf("SKILL.md: %w", err)
	}
	if !strings.HasPrefix(string(b), "---\n") {
		return fmt.Errorf("SKILL.md missing frontmatter")
	}
	fmEnd := strings.Index(string(b)[4:], "\n---")
	if fmEnd < 0 {
		return fmt.Errorf("SKILL.md malformed frontmatter")
	}
	fm := string(b[:fmEnd+8])
	if !strings.Contains(fm, "name: pve-ci") || !strings.Contains(fm, "description:") {
		return fmt.Errorf("SKILL.md frontmatter missing name/description")
	}
	want := "skill_contract_version: " + version.ContractVersion
	if !strings.Contains(fm, want) {
		return fmt.Errorf("skill_contract_version drift: want %q (CLI contract %s)", want, version.ContractVersion)
	}
	for _, ref := range []string{"preflight.md", "errors.md", "forbidden.md", "gotchas.md"} {
		if _, err := os.Stat(filepath.Join(dir, "references", ref)); err != nil {
			return fmt.Errorf("references/%s missing", ref)
		}
	}
	return nil
}

func runSkill(args []string) int {
	if len(args) == 0 {
		eprintln("usage: pve-ci skill install|where|check")
		return 30
	}
	switch args[0] {
	case "-h", "--help", "help":
		// 与顶层 `--help`、`run --help` 同口径：问用法不是用错用法。
		eprintln("usage: pve-ci skill install [--agent claude|codex] [--target-dir <dir>]")
		eprintln("       pve-ci skill where | pve-ci skill check [--dir <skill dir>] [--json]")
		eprintln("  install 建指向仓库 skill/ 的软链（默认 ~/.claude/skills/pve-ci）；check 校验 frontmatter 与契约号")
		return 0
	case "where":
		fmt.Println(skillSourceDir())
		return 0
	case "check":
		fs := flag.NewFlagSet("skill check", flag.ExitOnError)
		dir := fs.String("dir", skillSourceDir(), "skill dir")
		jsonOut := fs.Bool("json", false, "output JSON")
		_ = fs.Parse(args[1:])
		err := checkSkill(*dir)
		if *jsonOut {
			out := map[string]any{"dir": *dir, "ok": err == nil}
			if err != nil {
				out["error"] = err.Error()
			}
			_ = json.NewEncoder(os.Stdout).Encode(out)
		} else if err != nil {
			eprintln("skill check:", err)
		} else {
			fmt.Println("skill ok:", *dir)
		}
		if err != nil {
			return 1
		}
		return 0
	case "install":
		fs := flag.NewFlagSet("skill install", flag.ExitOnError)
		agent := fs.String("agent", "claude", "claude|codex")
		target := fs.String("target-dir", "", "override install dir")
		_ = fs.Parse(args[1:])
		home, _ := os.UserHomeDir()
		dir := *target
		if dir == "" {
			switch *agent {
			case "claude":
				dir = filepath.Join(home, ".claude", "skills", "pve-ci")
			case "codex":
				dir = filepath.Join(home, ".codex", "skills", "pve-ci")
			default:
				eprintln("skill install: unknown agent", *agent)
				return 30
			}
		}
		src := skillSourceDir()
		if err := skillInstallReplaceable(dir, src); err != nil {
			eprintln("skill install:", err)
			return 30
		}
		if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
			eprintln("skill install:", err)
			return 20
		}
		_ = os.RemoveAll(dir)
		if err := os.Symlink(absPath(src), dir); err != nil {
			eprintln("skill install:", err)
			return 20
		}
		fmt.Printf("installed %s -> %s\n", dir, absPath(src))
		return 0
	}
	eprintln("skill: unknown subcommand", args[0])
	return 30
}

// skillInstallReplaceable 判断 --target-dir 能否被替换：只允许不存在、空目录、
// 符号链接，或已经装着 pve-ci skill 的目录。此前无条件 RemoveAll：目标指到
// ~/.claude 或用户自己的任意目录会整目录删掉。
func skillInstallReplaceable(dir, source string) error {
	if dir == "" || dir == string(filepath.Separator) {
		return fmt.Errorf("refusing to install into %q", dir)
	}
	if home, err := os.UserHomeDir(); err == nil && filepath.Clean(dir) == filepath.Clean(home) {
		return fmt.Errorf("refusing to install into the home directory (%s)", dir)
	}
	// 目标就是（或包住/位于）仓库里的 skill 源目录时，RemoveAll 会把源删掉再链到不存在的自身。
	// 两侧都用绝对路径比较：源目录通常是相对路径（skill / ../../skill），直接比较会漏判。
	src := filepath.Clean(absPath(source))
	tgt := filepath.Clean(absPath(dir))
	if tgt == src || strings.HasPrefix(tgt+string(filepath.Separator), src+string(filepath.Separator)) ||
		strings.HasPrefix(src+string(filepath.Separator), tgt+string(filepath.Separator)) {
		return fmt.Errorf("refusing to replace %s: it is (or contains) the skill source directory %s", dir, source)
	}
	fi, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	if !fi.IsDir() {
		return fmt.Errorf("refusing to replace non-directory %s", dir)
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	if len(ents) == 0 {
		return nil
	}
	b, rerr := os.ReadFile(filepath.Join(dir, "SKILL.md"))
	if rerr != nil || !strings.Contains(string(b), "name: pve-ci") {
		return fmt.Errorf("refusing to replace %s: not a pve-ci skill install", dir)
	}
	return nil
}

func absPath(p string) string {
	a, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	return a
}
