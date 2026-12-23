package staging

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// WIN-P2-4：manifest 用两个空格分隔摘要与路径，guest 侧 stage-verify.ps1 按
// `$line -split "  "` 且要求恰好两段。目标名里写连续空格会让那条线变成三段 →
// exit 3（「缺 manifest」），一次配置笔误被读成光驱/镜像损坏。前导空格同理会干扰
// Join-Path 与后续 -split 的语义。
func TestGuestRelLayoutRejectsSpaceShapes(t *testing.T) {
	for _, to := range []string{`C:\ci\my  app.exe`, `C:\ci\ app.exe`} {
		if err := ValidStageTarget(to); err == nil {
			t.Errorf("stage.to %q with leading or consecutive spaces must be rejected", to)
		} else if !strings.Contains(err.Error(), "space") {
			t.Errorf("stage.to %q rejected for the wrong reason: %v", to, err)
		}
	}
	// 单个内部空格仍然合法（Windows 文件名常见），不能顺手收紧过头。
	if err := ValidStageTarget(`C:\ci\my app.exe`); err != nil {
		t.Errorf("single internal space must stay valid: %v", err)
	}
}

// WIN-P3-12：stage.from 指向目录时 os.Stat 成功，树里落下一个空目录，manifest 里没有
// 它的哈希行；guest 侧对目录执行 Get-FileHash 抛错 → 一次配置写错被归成 infra 故障。
func TestAssembleTreeRejectsDirectoryStageSource(t *testing.T) {
	req := fixtureRequest(t)
	write(t, filepath.Join(req.RepoDir, "assets/inner.txt"), "x")
	req.StageEntries = []StageEntry{{From: "assets", To: `C:\ci\assets`}}
	_, err := AssembleTree(req)
	if err == nil {
		t.Fatal("a directory as stage.from must fail assembly")
	}
	// 报错要落在「哪个 stage 条目写错了」上：现在的失败来自 io.Copy 的
	// "is a directory"，既没点名条目，也说明树已经建了一半（含空目录）。
	if !strings.Contains(err.Error(), "stage source") || !strings.Contains(err.Error(), "assets") {
		t.Fatalf("error must name the offending stage source, got: %v", err)
	}
	if !strings.Contains(err.Error(), "directory") {
		t.Fatalf("error must name the reason, got: %v", err)
	}
	assertNoStagingDirs(t, req.OutDir)
}

func TestAssembleTreeRejectsMalformedStageSource(t *testing.T) {
	req := fixtureRequest(t)
	req.StageEntries = []StageEntry{{From: `bin\app.exe`, To: `C:\ci\app.exe`}}
	if _, err := AssembleTree(req); err == nil {
		t.Fatal("backslash stage.from must fail assembly, not reach the ISO")
	}
}

// WIN-P3-9：AssembleTree 一旦建出临时树，之后任何一步失败都要连树一起删掉。
// 此前失败路径直接 return，调用方拿不到 TempDir，谁也不会清 —— 每次 infra 重试在
// OutDir 里留下一整份 staging 树（含源码副本），跑一整晚就把临时盘写满。
func TestAssembleTreeRemovesTreeOnFailure(t *testing.T) {
	out := t.TempDir()
	req := fixtureRequest(t)
	req.OutDir = out
	req.StageEntries = []StageEntry{{From: "bin/app.exe", To: `C:\ci\hashes.json`}} // 受信任 harness，必失败
	if _, err := AssembleTree(req); err == nil {
		t.Fatal("fixture must fail")
	}
	assertNoStagingDirs(t, out)
}

func TestBuildRemovesTreeWhenBuilderFails(t *testing.T) {
	out := t.TempDir()
	req := fixtureRequest(t)
	req.OutDir = out
	_, err := Build(req, func(srcDir, outPath string) error {
		return os.ErrInvalid
	})
	if err == nil {
		t.Fatal("builder error must propagate")
	}
	assertNoStagingDirs(t, out)
}

func TestBuildRemovesTreeOnInvariantFailure(t *testing.T) {
	out := t.TempDir()
	req := fixtureRequest(t)
	req.OutDir = out
	builder := func(srcDir, outPath string) error {
		// 打包时往树里塞一个 manifest 没有的文件：三向不变量必须抓到，且树不能留下
		write(t, filepath.Join(srcDir, "layout/ci/sneaked.exe"), "x")
		return nil
	}
	if _, err := Build(req, builder); err == nil {
		t.Fatal("invariant violation must fail the build")
	}
	assertNoStagingDirs(t, out)
}

func TestBuildKeepsTreeOnSuccess(t *testing.T) {
	out := t.TempDir()
	req := fixtureRequest(t)
	req.OutDir = out
	info, err := Build(req, fakeISOBuilder)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if info.TempDir == "" {
		t.Fatal("success must hand the tree back for the caller to clean")
	}
	if _, err := os.Stat(info.TempDir); err != nil {
		t.Fatalf("tree must survive a successful build: %v", err)
	}
	// 反例守卫：成功路径不能被清理逻辑误删
	if n := countStagingDirs(t, out); n != 1 {
		t.Fatalf("staging dirs = %d, want 1", n)
	}
}

func fakeISOBuilder(srcDir, outPath string) error {
	return os.WriteFile(outPath, []byte("iso"), 0o644)
}

func countStagingDirs(t *testing.T, dir string) int {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), "staging-") {
			n++
		}
	}
	return n
}

func assertNoStagingDirs(t *testing.T, dir string) {
	t.Helper()
	if n := countStagingDirs(t, dir); n != 0 {
		entries, _ := os.ReadDir(dir)
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("failed build left %d staging tree(s) in OutDir %s: %v", n, dir, names)
	}
}

// R2-PIPE-7：非 ASCII/控制字符的 stage.to 在 guest 侧（PS 5.1 按 ANSI 读 manifest）
// 会确定性失败，并且要等 clone/启动之后才炸；必须在配置期就拒绝。
func TestGuestRelLayoutRejectsNonASCII(t *testing.T) {
	for _, to := range []string{
		`C:\ci\应用.exe`,
		`C:\ci\app指数.txt`,
		"C:\\ci\\tab\there.txt",
		"C:\\ci\\nl\nhere.txt",
	} {
		if _, err := guestRelLayout(to); err == nil {
			t.Errorf("stage target %q must be rejected (non-ASCII/control)", to)
		}
	}
	if _, err := guestRelLayout(`C:\ci\plain.exe`); err != nil {
		t.Fatalf("plain ASCII must stay valid: %v", err)
	}
	if _, err := guestRelLayout(`C:\ci\my app.exe`); err != nil {
		t.Fatalf("spaces inside the name must stay valid: %v", err)
	}
}

// R2-PIPE-8：watchdog 依据 C:\ci\spare.flag 切换 spare 行为；stage 写到它就能让
// 非 spare VM 永不按租约关机。hashes.json.tmp 同理是 harness 的中间文件。
func TestGuestRelLayoutReservesSpareAndTmpHarnessFiles(t *testing.T) {
	for _, to := range []string{`C:\ci\spare.flag`, `C:\ci\SPARE.FLAG`, `C:\ci\hashes.json.tmp`} {
		if _, err := guestRelLayout(to); err == nil {
			t.Errorf("harness file %q must be reserved: %v", to, err)
		}
	}
}
