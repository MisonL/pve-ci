// pve-ci skill install|where|check：skill 分发与契约自检。
package main

import (
	"encoding/json"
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
		fmt.Fprintln(os.Stderr, "usage: pve-ci skill install|where|check")
		return 30
	}
	switch args[0] {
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
			fmt.Fprintln(os.Stderr, "skill check:", err)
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
				fmt.Fprintln(os.Stderr, "skill install: unknown agent", *agent)
				return 30
			}
		}
		src := skillSourceDir()
		if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
			fmt.Fprintln(os.Stderr, "skill install:", err)
			return 20
		}
		_ = os.RemoveAll(dir)
		if err := os.Symlink(absPath(src), dir); err != nil {
			fmt.Fprintln(os.Stderr, "skill install:", err)
			return 20
		}
		fmt.Printf("installed %s -> %s\n", dir, absPath(src))
		return 0
	}
	fmt.Fprintln(os.Stderr, "skill: unknown subcommand", args[0])
	return 30
}

func absPath(p string) string {
	a, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	return a
}
