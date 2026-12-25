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

// resolveSkillSource 找仓库自带的 skill/，找不到时 ok=false。发布产物（GitHub Release 的
// 裸二进制）里没有 skill，调用方必须据此失败关闭：原先回退成相对路径 "skill"，install 会照着
// 它建一条悬空软链、打印 "installed …" 并退 0，check 才露馅。
func resolveSkillSource() (string, bool) {
	for _, c := range []string{"skill", "../../skill", filepath.Join(filepath.Dir(os.Args[0]), "..", "skill")} {
		if _, err := os.Stat(filepath.Join(c, "SKILL.md")); err == nil {
			return c, true
		}
	}
	return "", false
}

func skillSourceDir() string {
	if d, ok := resolveSkillSource(); ok {
		return d
	}
	return "skill"
}

// skillSourceMissing 给出「怎么取到 skill」而不是只说找不到：拿不到 skill 的 agent 会按
// 错误的文档往下走，比命令报错更糟。
func skillSourceMissing() string {
	return "没找到仓库自带的 skill/（发布二进制不含 skill）。先取源码：" +
		"git clone https://github.com/MisonL/pve-ci，或下载 Release 的 Source code 归档解开；" +
		"然后在仓库根目录跑 pve-ci skill install，或用 --source <skill 目录> 指过去。" +
		"详见 docs/usage.md §4「给 agent / CI 接入」。"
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
		eprintln("usage: pve-ci skill install [--agent claude|codex] [--target-dir <dir>] [--source <skill 目录>]")
		eprintln("       pve-ci skill where | pve-ci skill check [--dir <skill dir>] [--json]")
		eprintln("  install 建指向仓库 skill/ 的软链（默认 ~/.claude/skills/pve-ci）；check 校验 frontmatter 与契约号")
		eprintln("  skill 只随仓库分发：发布二进制里没有，需先 git clone 或用 --source 指到已取到的 skill 目录")
		return 0
	case "where":
		src, ok := resolveSkillSource()
		if !ok {
			eprintln("skill where:", skillSourceMissing())
			return 30
		}
		fmt.Println(src)
		return 0
	case "check":
		fs := flag.NewFlagSet("skill check", flag.ExitOnError)
		dir := fs.String("dir", "", "skill dir (默认自动找仓库 skill/)")
		jsonOut := fs.Bool("json", false, "output JSON")
		_ = fs.Parse(args[1:])
		target := *dir
		src, resolved := resolveSkillSource()
		switch {
		case target != "":
		case resolved:
			target = src
		default:
			target = skillSourceDir() // "skill"：报错里就是「open skill/SKILL.md: no such file」
		}
		err := checkSkill(target)
		// 没指 --dir、又确实找不到仓库 skill/ 时才补获取方式：源目录在、只是契约号漂移，
		// 这句话会把人往「去 clone」上带，而真正要修的是版本不匹配。
		if err != nil && *dir == "" && !resolved {
			err = fmt.Errorf("%w。%s", err, skillSourceMissing())
		}
		if *jsonOut {
			out := map[string]any{"dir": target, "ok": err == nil}
			if err != nil {
				out["error"] = err.Error()
			}
			_ = json.NewEncoder(os.Stdout).Encode(out)
		} else if err != nil {
			eprintln("skill check:", err)
		} else {
			fmt.Println("skill ok:", target)
		}
		if err != nil {
			return 1
		}
		return 0
	case "install":
		fs := flag.NewFlagSet("skill install", flag.ExitOnError)
		agent := fs.String("agent", "claude", "claude|codex")
		target := fs.String("target-dir", "", "override install dir")
		source := fs.String("source", "", "仓库的 skill 目录（默认自动找 ./skill、../../skill、<二进制目录>/../skill）")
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
		// 源目录先定下来再碰目标：源不存在还去 RemoveAll/建链，留下的就是一条悬空软链。
		src := *source
		if src == "" {
			d, ok := resolveSkillSource()
			if !ok {
				eprintln("skill install:", skillSourceMissing())
				return 30
			}
			src = d
		} else if _, err := os.Stat(filepath.Join(src, "SKILL.md")); err != nil {
			eprintf("skill install: --source %s 里没有 SKILL.md（%v）；它得是仓库的 skill 目录\n", src, err)
			return 30
		}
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
