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

// Round-5：skill 的开场协议必须匹配 v3 server 一期部署。此前它写「任何操作前先跑 preflight」，
// 而 v3 的宿主动词只经控制器到宿主的强制命令通道暴露——工作站上 preflight 必然 exit 40
// （pvesh-get: command not found），agent 会把它当环境故障去修 SSH/存储；同时「server 模式下
// status 会直接拒绝」也只在控制器状态目录成立，工作站上 status 会 exit 0 返回陈旧的本地账本。
func TestSkillOpeningProtocolMatchesV3ServerMode(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "skill", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	start := strings.Index(s, "## 0 开场协议")
	end := strings.Index(s, "## 1 输出协议")
	if start < 0 || end < 0 || end <= start {
		t.Fatal("SKILL.md must keep the 开场协议 section between ## 0 and ## 1")
	}
	opening := s[start:end]
	for _, must := range []string{
		"pve-ci info", "pve-ci capacity", "pve-ci run list --project", // server 模式的开场检查
		"pve-ci project list", // 项目发现：未知项目名的 run list 只回空数组
		"--cacert",            // 自签证书：login 不带它只会拿到 x509 错误
		"PVE_CI_TOKEN",        // agent 长任务用 PAT，而不是 12h 会话
		"PVE_CI_CACERT",       // CA 也要能走环境，否则每条命令都得记着补 --cacert
	} {
		if !strings.Contains(opening, must) {
			t.Errorf("开场协议缺少 v3 server 模式必需内容 %q", must)
		}
	}
	// GET /v1/clusters 是 org 管理员专用（集群清单含节点地址，handlers_runs.go:589），
	// runner PAT 跑它会 403。把它写成 agent 的开场检查就是让 agent 去撞墙再误判成故障。
	for _, line := range strings.Split(opening, "\n") {
		if strings.Contains(line, "`pve-ci clusters") && !strings.Contains(line, "管理员") {
			t.Errorf("提到 clusters 的行必须写明需要 org 管理员：%s", strings.TrimSpace(line))
		}
	}
	if strings.Contains(opening, "任何操作前先跑 `pve-ci preflight") {
		t.Error("开场协议不得再把 preflight 当成通用第一步（它是 v1 本地流程的自检）")
	}
	for _, line := range strings.Split(opening, "\n") {
		if strings.Contains(line, "`pve-ci preflight") && !strings.Contains(line, "v1") {
			t.Errorf("提到 preflight 的行必须限定为 v1 本地流程：%s", strings.TrimSpace(line))
		}
	}

	pf, err := os.ReadFile(filepath.Join("..", "..", "skill", "references", "preflight.md"))
	if err != nil {
		t.Fatal(err)
	}
	pfs := string(pf)
	if !strings.Contains(pfs, "v1") || !strings.Contains(pfs, "pvesh-get") {
		t.Error("preflight.md 必须写明它是 v1 本地流程自检，以及 v3 server 拓扑下 exit 40（pvesh-get 不可见）属预期")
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

// 只装发布二进制（GitHub Release 里是裸二进制，不带 skill/）的机器上，skillSourceDir() 原先
// 回退成相对路径 "skill"：install 照着它建一条悬空软链、打印 "installed …" 并退 0，
// agent 据此以为 skill 装好了；where 也一样退 0。只有 check 会露馅。这三条现在都要失败关闭，
// 并说清怎么取到 skill。
func TestSkillVerbsFailWithoutRepoCheckout(t *testing.T) {
	t.Chdir(t.TempDir()) // 没有 ./skill
	oldArg0 := os.Args[0]
	os.Args[0] = filepath.Join(t.TempDir(), "pve-ci") // 模拟装在 PATH 里的发布二进制
	t.Cleanup(func() { os.Args[0] = oldArg0 })

	var code int
	out := captureStderr(t, func() { code = runSkill([]string{"where"}) })
	if code != 30 {
		t.Fatalf("skill where exit = %d, want 30 (stderr %s)", code, out)
	}
	if !strings.Contains(out, "git clone") {
		t.Errorf("skill where 要说清怎么取到 skill，got %s", out)
	}

	target := filepath.Join(t.TempDir(), "skills", "pve-ci")
	out = captureStderr(t, func() { code = runSkill([]string{"install", "--target-dir", target}) })
	if code != 30 {
		t.Fatalf("skill install exit = %d, want 30 (stderr %s)", code, out)
	}
	if _, lerr := os.Lstat(target); lerr == nil {
		t.Errorf("没有源目录时不能留下软链（悬空链接会让 agent 以为装好了）")
	}

	out = captureStderr(t, func() { code = runSkill([]string{"check"}) })
	if code != 1 {
		t.Fatalf("skill check exit = %d, want 1 (stderr %s)", code, out)
	}
	if !strings.Contains(out, "git clone") {
		t.Errorf("skill check 也要给获取方式，got %s", out)
	}
}

// --source 是「有源码检出但没 cd 进去」时的入口：从别的目录把仓库 skill 装上，
// 装完必须能用（软链可达、契约自检通过）。指向不含 SKILL.md 的目录要拒绝，
// 否则就从这条新路又造出一个悬空软链。
func TestSkillInstallSourceFlag(t *testing.T) {
	repoSkill, err := filepath.Abs(filepath.Join("..", "..", "skill"))
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	oldArg0 := os.Args[0]
	os.Args[0] = filepath.Join(t.TempDir(), "pve-ci")
	t.Cleanup(func() { os.Args[0] = oldArg0 })

	target := filepath.Join(t.TempDir(), "skills", "pve-ci")
	var code int
	out := captureStdout(t, func() {
		code = runSkill([]string{"install", "--source", repoSkill, "--target-dir", target})
	})
	if code != 0 {
		t.Fatalf("install --source exit = %d, want 0 (out %s)", code, out)
	}
	if err := checkSkill(target); err != nil {
		t.Fatalf("装好的 skill 自检不过: %v", err)
	}

	bad := t.TempDir()
	out = captureStderr(t, func() {
		code = runSkill([]string{"install", "--source", bad, "--target-dir", target})
	})
	if code != 30 {
		t.Fatalf("install --source <空目录> exit = %d, want 30 (stderr %s)", code, out)
	}
	if _, lerr := os.Lstat(filepath.Join(target, "SKILL.md")); lerr != nil {
		t.Errorf("拒绝安装时不能破坏上一次装好的 skill: %v", lerr)
	}
}

// --help 是"问怎么用"，不是"用错了"：顶层与 run 的 --help 都退 0，skill 不能例外。
// 混在 30 里会让脚本把一次帮助查询当成失败，也会让 agent 以为命令坏了。
func TestSkillHelpExitsZero(t *testing.T) {
	for _, arg := range []string{"-h", "--help", "help"} {
		if rc := runSkill([]string{arg}); rc != 0 {
			t.Fatalf("runSkill(%q) = %d, want 0", arg, rc)
		}
	}
	// 真正的用法错误仍然是 30，别把这条一起放宽。
	if rc := runSkill([]string{"bogus-sub"}); rc != 30 {
		t.Fatalf("runSkill(bogus-sub) = %d, want 30", rc)
	}
}
