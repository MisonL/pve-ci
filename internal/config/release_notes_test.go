package config

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// scripts/release-notes.sh 的正文是对外发布物（GitHub Release 页面读者看到的就这些），
// 而它完全依赖 CHANGELOG.md 的结构：段落标题、导语、`### 分类`、`- ` 条目少对一处，
// 产出的就不是「能给读者看的说明」而是半句话或空正文。这里把契约钉住。
//
// 脚本第一行会 cd 到自身目录的上一级再读 CHANGELOG.md，所以测试把脚本复制进
// <t.TempDir()>/scripts/、把夹具写在 <t.TempDir()>/CHANGELOG.md，
// 不需要给脚本加任何「仅测试可用」的路径参数。

// writeNotesRepo 造一个最小仓库骨架，返回脚本路径。
func writeNotesRepo(t *testing.T, changelog string) string {
	t.Helper()
	src, err := filepath.Abs(filepath.Join("..", "..", "scripts", "release-notes.sh"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("读脚本 %s: %v", src, err)
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(root, "scripts", "release-notes.sh")
	if err := os.WriteFile(script, raw, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "CHANGELOG.md"), []byte(changelog), 0o644); err != nil {
		t.Fatal(err)
	}
	return script
}

// runNotes 跑一轮，返回 stdout、stderr 和退出码（脚本自身失败也照样拿到码，不让测试直接 fatal）。
func runNotes(t *testing.T, script string, args ...string) (string, string, int) {
	t.Helper()
	cmd := exec.Command("bash", append([]string{script}, args...)...)
	var out, errb strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err := cmd.Run()
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("启动 release-notes.sh: %v", err)
		}
		code = ee.ExitCode()
	}
	return out.String(), errb.String(), code
}

const notesFixture = `# Changelog

本文件记录对外可见的变更。

## [Unreleased]

## [1.2.3] - 2026-12-24

这是导语第一段。
导语的第二行，仍然属于同一段。

### Added

- 新增甲功能。这一句是补充说明，不该出现在 Release 正文里。
  这是甲的第二行，拼回首句后面。
- 新增乙功能。
- 口径统一：queueDeadline 配 0s 现在表示不限（此前 0 被当作「未配置」静默换回默认值）、负值两面都拒绝，后面的长说明不该进正文。
- 说明（注意：这里的全角冒号在括号内）首个括号外停顿在这里。括号里的冒号不能当断点。
- 这一条故意写成一长串不带任何全角句末停顿的文字用来验证预算之外不硬切而是整条保留因为按字节切断会把三个字节的汉字切成半个并留下乱码所以一直写到确定超过预算为止这里再加一些填充文字把长度推过去直到后面的句号才出现为止。这条的尾部内容必须完整保留。

### Fixed

- 修好丙问题。

## [1.2.2] - 2026-12-20

### Added

- 上一版的条目，正文里不该出现。
`

func TestReleaseNotesKeepsCategoryHeadingsNested(t *testing.T) {
	script := writeNotesRepo(t, notesFixture)
	out, errb, code := runNotes(t, script, "v1.2.3")
	if code != 0 {
		t.Fatalf("退出码 %d，期望 0\nstderr: %s", code, errb)
	}
	// 分类必须是 `###`：正文里 `## 导语` / `## 本版本包含` 是父节，
	// 写成 `## Added` 会让它与父节同级，读者的大纲里「本版本包含」下面什么都没有。
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "## Added") || strings.HasPrefix(line, "## Fixed") {
			t.Errorf("分类标题被提到 ##，应为 ###：%q", line)
		}
	}
	for _, want := range []string{"### Added", "### Fixed"} {
		if !strings.Contains(out, want) {
			t.Errorf("正文缺少 %q\n%s", want, out)
		}
	}
}

// 只按「。」断句是不够的：CHANGELOG 里的条目常写成「标题：详述……」，一条动辄上千字节，
// 首句其实就是那个标题。断点要认 。；：，且不许切进（）内部（会把括号劈成两半），
// 也绝不按字节硬切（三个字节的汉字切一半就是乱码，宁可整条保留）。
func TestReleaseNotesStopsAtClauseBoundary(t *testing.T) {
	script := writeNotesRepo(t, notesFixture)
	out, errb, code := runNotes(t, script, "v1.2.3")
	if code != 0 {
		t.Fatalf("退出码 %d，期望 0\nstderr: %s", code, errb)
	}
	if !strings.Contains(out, "- 口径统一\n") {
		t.Errorf("没在标题冒号处收住（应留「- 口径统一」）\n%s", bulletsOf(out))
	}
	if strings.Contains(out, "不该进正文") {
		t.Errorf("冒号后的详述漏进正文\n%s", bulletsOf(out))
	}
	want := "- 说明（注意：这里的全角冒号在括号内）首个括号外停顿在这里。"
	if !strings.Contains(out, want) {
		t.Errorf("括号内的冒号被当成断点了\n想要包含: %q\n实际:\n%s", want, bulletsOf(out))
	}
	if strings.Contains(out, "不能当断点") {
		t.Errorf("括号用例没在首个括号外停顿处收住\n%s", bulletsOf(out))
	}
}

// 预算内找不到自然停顿就整条保留，绝不按字节硬切——硬切会把三个字节的汉字切成半个，
// Release 页面上就是乱码；宁可让读者多看几行，也不要看到半个字。
func TestReleaseNotesKeepsOverBudgetBulletWhole(t *testing.T) {
	script := writeNotesRepo(t, notesFixture)
	out, errb, code := runNotes(t, script, "v1.2.3")
	if code != 0 {
		t.Fatalf("退出码 %d，期望 0\nstderr: %s", code, errb)
	}
	if !strings.Contains(out, "这条的尾部内容必须完整保留。") {
		t.Errorf("没有停顿的长条目被切断了（应整条保留）\n%s", bulletsOf(out))
	}
	if !utf8.ValidString(out) {
		t.Fatalf("正文含非法 UTF-8（按字节硬切的痕迹）：%q", bulletsOf(out))
	}
}

func bulletsOf(body string) string {
	var b []string
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "#") {
			b = append(b, line)
		}
	}
	return strings.Join(b, "\n")
}

func TestReleaseNotesTruncatesEachEntryToFirstSentence(t *testing.T) {
	script := writeNotesRepo(t, notesFixture)
	out, errb, code := runNotes(t, script, "v1.2.3")
	if code != 0 {
		t.Fatalf("退出码 %d，期望 0\nstderr: %s", code, errb)
	}
	if !strings.Contains(out, "- 新增甲功能。") {
		t.Errorf("缺少甲的首句摘要\n%s", out)
	}
	if strings.Contains(out, "不该出现在 Release 正文里") {
		t.Errorf("首句之后的补充说明漏进正文\n%s", out)
	}
	if !strings.Contains(out, "- 修好丙问题。") {
		t.Errorf("Fixed 条目丢失\n%s", out)
	}
	// 上一版本的段落必须切干净：脚本靠下一个 `## [` 收尾。
	if strings.Contains(out, "上一版的条目") {
		t.Errorf("混入了其他版本的条目\n%s", out)
	}
}

func TestReleaseNotesFullKeepsWholeSection(t *testing.T) {
	script := writeNotesRepo(t, notesFixture)
	out, errb, code := runNotes(t, script, "--full", "v1.2.3")
	if code != 0 {
		t.Fatalf("退出码 %d，期望 0\nstderr: %s", code, errb)
	}
	if !strings.Contains(out, "不该出现在 Release 正文里") {
		t.Errorf("--full 应保留完整说明\n%s", out)
	}
	if strings.Contains(out, "上一版的条目") {
		t.Errorf("--full 也不该跨版本\n%s", out)
	}
}

func TestReleaseNotesFailsWhenVersionSectionMissing(t *testing.T) {
	script := writeNotesRepo(t, notesFixture)
	out, errb, code := runNotes(t, script, "v9.9.9")
	if code != 1 {
		t.Fatalf("退出码 %d，期望 1（宁可发布失败也不发空正文）\nstdout: %s\nstderr: %s", code, out, errb)
	}
	if !strings.Contains(errb, "## [9.9.9]") {
		t.Errorf("报错没点名缺哪个段落：%q", errb)
	}
	if !strings.Contains(errb, "Unreleased") {
		t.Errorf("报错没指出去哪儿补：%q", errb)
	}
	if strings.TrimSpace(out) != "" {
		t.Errorf("失败时不该有正文产出：%q", out)
	}
}

func TestReleaseNotesFailsWhenLeadMissing(t *testing.T) {
	// 版本标题后直接进 `### Added`：没有导语，读者拿不到「这版是干什么的」。
	noLead := strings.Replace(notesFixture,
		"这是导语第一段。\n导语的第二行，仍然属于同一段。\n\n", "", 1)
	if noLead == notesFixture {
		t.Fatal("夹具没改成功，测试无效")
	}
	script := writeNotesRepo(t, noLead)
	out, errb, code := runNotes(t, script, "v1.2.3")
	if code != 1 {
		t.Fatalf("退出码 %d，期望 1\nstdout: %s\nstderr: %s", code, out, errb)
	}
	if !strings.Contains(errb, "导语") {
		t.Errorf("报错没说明缺导语：%q", errb)
	}
}

func TestReleaseNotesRejectsBadTag(t *testing.T) {
	script := writeNotesRepo(t, notesFixture)
	for _, tag := range []string{"", "v1.2.3/../../etc", "release-1.2.3"} {
		_, errb, code := runNotes(t, script, tag)
		if code != 1 {
			t.Errorf("tag %q：退出码 %d，期望 1（stderr: %s）", tag, code, errb)
		}
	}
}

func TestReleaseNotesInstallLineCarriesVersion(t *testing.T) {
	script := writeNotesRepo(t, notesFixture)
	out, errb, code := runNotes(t, script, "v1.2.3")
	if code != 0 {
		t.Fatalf("退出码 %d，期望 0\nstderr: %s", code, errb)
	}
	// 复制即用的安装行：版本号来自 tag，不是硬编码，否则每版都要手改脚本。
	want := fmt.Sprintf("chmod +x pve-ci-%s-<os>-<arch> && install -m 0755 pve-ci-%s-<os>-<arch>", "1.2.3", "1.2.3")
	if !strings.Contains(out, want) {
		t.Errorf("安装命令里的版本号不对\n想要包含: %s\n实际:\n%s", want, out)
	}
	if !strings.Contains(out, "不提供 Windows 二进制") {
		t.Errorf("正文没交代为什么没有 Windows 产物\n%s", out)
	}
}

// 真实仓库的 CHANGELOG.md 必须能被脚本读出当前 VERSION 对应的段落——
// 这一条把「夹具契约」接回发布当天真正会用的文件。
func TestReleaseNotesReadsRealChangelogForCurrentVersion(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(root, "VERSION"))
	if err != nil {
		t.Fatalf("读 VERSION: %v", err)
	}
	version := strings.TrimSpace(string(raw))
	out, errb, code := runNotes(t, filepath.Join(root, "scripts", "release-notes.sh"), "v"+version)
	if code != 0 {
		t.Fatalf("CHANGELOG.md 缺 [%s] 段落或没有导语（退出码 %d）\nstderr: %s", version, code, errb)
	}
	for _, must := range []string{"## 导语", "## 本版本包含", "### "} {
		if !strings.Contains(out, must) {
			t.Errorf("真实正文缺少 %q\n%s", must, out)
		}
	}
}
