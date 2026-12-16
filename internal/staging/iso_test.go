package staging

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"testing/fstest"

	"github.com/MisonL/pve-ci/internal/pvetransport"
)

func write(t *testing.T, p, content string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func fixtureRequest(t *testing.T) BuildRequest {
	t.Helper()
	repo := t.TempDir()
	write(t, filepath.Join(repo, "bin/app.exe"), "app-bytes")
	write(t, filepath.Join(repo, "fixture/fx64.reg"), "reg-bytes")
	fsys := fstest.MapFS{
		"run-step.ps1":   &fstest.MapFile{Data: []byte("write-host hi")},
		"pre-checks.ps1": &fstest.MapFile{Data: []byte("write-host pre")},
	}
	return BuildRequest{
		RunID:   "20261213T023000-demoapp-e5f6",
		RepoDir: repo,
		StageEntries: []StageEntry{
			{From: "bin/app.exe", To: `C:\ci\app.exe`},
			{From: "fixture/fx64.reg", To: `C:\fx64.reg`},
		},
		GuestScripts: fsys,
		OutDir:       t.TempDir(),
		Nonce:        "nonce-abc123",
	}
}

// 同一 run 重试时上一次的本地 ISO 还在：Build 必须先清掉旧产物再打盘（hdiutil 拒绝覆盖）。
func TestBuildReplacesStaleLocalISO(t *testing.T) {
	req := fixtureRequest(t)
	stale := filepath.Join(req.OutDir, "ci-"+req.RunID+".iso")
	write(t, stale, "stale")
	builder := func(_, outPath string) error {
		if _, err := os.Stat(outPath); err == nil {
			return os.ErrExist
		}
		return os.WriteFile(outPath, []byte("iso"), 0o600)
	}
	info, err := Build(req, builder)
	if err != nil {
		t.Fatalf("stale output must be replaced, got: %v", err)
	}
	if info.Path != stale {
		t.Fatalf("path = %s, want %s", info.Path, stale)
	}
	if b, _ := os.ReadFile(stale); string(b) != "iso" {
		t.Fatalf("output not rewritten: %q", b)
	}
}

// 三向不变量：staging 目录实际文件 = manifest 行集 = stage 条目 + guest 脚本集。
func TestISOInvariantThreeWayEqual(t *testing.T) {
	req := fixtureRequest(t)
	tree, err := AssembleTree(req)
	if err != nil {
		t.Fatalf("AssembleTree: %v", err)
	}
	if err := CheckInvariant(tree); err != nil {
		t.Fatalf("fresh tree: %v", err)
	}
	// 往 staging 根塞一个不在 manifest 里的文件 → 不变量破坏
	stray := filepath.Join(tree.Dir, "layout", "stray.txt")
	write(t, stray, "x")
	if err := CheckInvariant(tree); err == nil {
		t.Fatal("stray file must break the three-way invariant")
	}
	// manifest 行数 = stage 条目 + guest 脚本数
	lines := strings.Split(strings.TrimSpace(string(tree.Manifest)), "\n")
	if len(lines) != len(req.StageEntries)+2 {
		t.Fatalf("manifest lines = %d, want %d", len(lines), len(req.StageEntries)+2)
	}
	// stage 条目本地文件缺失 → 组装失败（filesExist ring）
	req2 := fixtureRequest(t)
	req2.StageEntries = append(req2.StageEntries, StageEntry{From: "missing/nope.bin", To: `C:\ci\nope.bin`})
	if _, err := AssembleTree(req2); err == nil {
		t.Fatal("missing stage source must fail assembly")
	}
}

func TestRejectsAutounattendAtRoot(t *testing.T) {
	req := fixtureRequest(t)
	// guest 脚本里混入 autounattend.xml → 拒绝（Windows 会把可移动介质根目录的它当答案回放）
	req.GuestScripts = fstest.MapFS{
		"autounattend.xml": &fstest.MapFile{Data: []byte("<xml/>")},
		"run-step.ps1":     &fstest.MapFile{Data: []byte("x")},
	}
	if _, err := AssembleTree(req); err == nil {
		t.Fatal("autounattend.xml in staging set must be rejected")
	}
}

func TestManifestFormat(t *testing.T) {
	tree, err := AssembleTree(fixtureRequest(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(tree.Manifest)), "\n") {
		parts := strings.Split(line, "  ")
		if len(parts) != 2 || len(parts[0]) != 64 || !strings.HasPrefix(parts[1], "/") {
			t.Fatalf("bad manifest line %q", line)
		}
	}
}

func TestGuestScriptsLayout(t *testing.T) {
	tree, err := AssembleTree(fixtureRequest(t))
	if err != nil {
		t.Fatal(err)
	}
	// guest 脚本落在 /guest/，staged 文件按 guest 目标映射到 /layout/ci/ 或 /layout/C_/
	for _, p := range []string{
		filepath.Join(tree.Dir, "guest", "run-step.ps1"),
		filepath.Join(tree.Dir, "layout", "ci", "app.exe"),
		filepath.Join(tree.Dir, "layout", "C_", "fx64.reg"),
		filepath.Join(tree.Dir, "nonce.txt"),
		filepath.Join(tree.Dir, "manifest.sha256"),
	} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("missing in staging dir: %s", p)
		}
	}
}

func TestUploadAndVerifyHostSHA(t *testing.T) {
	iso := ISOInfo{Path: "/tmp/ci-x.iso", SHA256: strings.Repeat("ab", 32)}
	f := pvetransport.NewFake().
		On("ISOPath", []byte("/mnt/pve-data/template/iso/ci-x.iso\n"), nil).
		On("IsoPut", nil, nil).
		On("Sha256", []byte(strings.Repeat("ab", 32)+"  /mnt/pve-data/template/iso/ci-x.iso\n"), nil)
	if err := UploadAndVerify(context.Background(), f, "hdd", iso); err != nil {
		t.Fatalf("UploadAndVerify: %v", err)
	}
	// 宿主哈希不符 → 拒收（三向第一环）
	f2 := pvetransport.NewFake().
		On("ISOPath", []byte("/mnt/pve-data/template/iso/ci-x.iso\n"), nil).
		On("IsoPut", nil, nil).
		On("Sha256", []byte(strings.Repeat("cd", 32)+"  /mnt/pve-data/template/iso/ci-x.iso\n"), nil)
	if err := UploadAndVerify(context.Background(), f2, "hdd", iso); err == nil {
		t.Fatal("host sha mismatch must be rejected")
	}
}

func TestDefaultBuilderSelectionOnly(t *testing.T) {
	if reflect.ValueOf(DefaultBuilder()).IsNil() {
		t.Fatal("default builder")
	}
	if runtime.GOOS == "linux" {
		got := reflect.ValueOf(DefaultBuilder()).Pointer()
		want := reflect.ValueOf(LinuxBuilder).Pointer()
		if got != want {
			t.Fatal("linux default must be LinuxBuilder")
		}
	}
}
