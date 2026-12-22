package assert

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func sha(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func TestShasumCheckDetectsTamper(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "bin/a.exe"), "original")
	sums := sha([]byte("original")) + "  bin/a.exe\n"
	write(t, filepath.Join(dir, "bin/SHA-256SUMS.txt"), sums)
	spec := GuardSpec{Type: "shasumCheck", Manifest: "bin/SHA-256SUMS.txt"}
	if err := Check(spec, dir); err != nil {
		t.Fatalf("intact manifest: %v", err)
	}
	write(t, filepath.Join(dir, "bin/a.exe"), "tampered")
	if err := Check(spec, dir); err == nil {
		t.Fatal("tampered file must fail shasumCheck")
	}
	// 缺失被覆盖文件也要失败
	spec2 := GuardSpec{Type: "shasumCheck", Manifest: "bin/SHA-256SUMS.txt"}
	write(t, filepath.Join(dir, "bin/SHA-256SUMS.txt"), sha([]byte("x"))+"  bin/missing.exe\n")
	if err := Check(spec2, dir); err == nil {
		t.Fatal("missing listed file must fail shasumCheck")
	}
}

func TestShasumCheckResolvesRelativeToManifestDir(t *testing.T) {
	dir := t.TempDir()
	// build.sh 在 bin/ 内执行 `shasum -a 256 ... > SHA-256SUMS.txt`，manifest 里是裸文件名；
	// 仓库根可能残留同名的旧发布产物，不能拿它来核对。
	write(t, filepath.Join(dir, "a.exe"), "stale-root-copy")
	write(t, filepath.Join(dir, "bin/a.exe"), "fresh")
	write(t, filepath.Join(dir, "bin/SHA-256SUMS.txt"), sha([]byte("fresh"))+"  a.exe\n")
	spec := GuardSpec{Type: "shasumCheck", Manifest: "bin/SHA-256SUMS.txt"}
	if err := Check(spec, dir); err != nil {
		t.Fatalf("bare manifest names must resolve next to the manifest: %v", err)
	}
	// manifest 目录内的文件被篡改仍要失败
	write(t, filepath.Join(dir, "bin/a.exe"), "tampered")
	if err := Check(spec, dir); err == nil {
		t.Fatal("tampered file next to the manifest must fail shasumCheck")
	}
}

func TestStringsContainsIndependentPatterns(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "app.exe"), "prefix Global\\sample-app_ but no other token")
	spec := GuardSpec{Type: "stringsContains", File: "app.exe",
		Patterns: []string{`Global\sample-app_`, "sample-selftest", `C:\ci\sample`}}
	if err := Check(spec, dir); err == nil {
		t.Fatal("partial pattern hit must fail: all 3 patterns are independent assertions")
	}
	write(t, filepath.Join(dir, "app.exe"), `Global\sample-app_ sample-selftest C:\ci\sample`)
	if err := Check(spec, dir); err != nil {
		t.Fatalf("all patterns present: %v", err)
	}
}

func TestTextEqualAcross(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "build.sh"), "GO LDFLAGS -X main.serviceName=sampleapp end")
	write(t, filepath.Join(dir, "selftest.go"), `var serviceName = "sampleapp"`)
	spec := GuardSpec{Type: "textEqualAcross",
		A: TextRef{File: "build.sh", Regex: `-X main\.serviceName=(\w+)`},
		B: TextRef{File: "selftest.go", Regex: `var serviceName = "(\w+)"`}}
	if err := Check(spec, dir); err != nil {
		t.Fatalf("equal values: %v", err)
	}
	write(t, filepath.Join(dir, "selftest.go"), `var serviceName = "sampleappother"`)
	if err := Check(spec, dir); err == nil {
		t.Fatal("mismatched serviceName must fail (mutex name three-places invariant)")
	}
}

func buildTestPE(t *testing.T, dir, name string, gui bool) string {
	t.Helper()
	src := filepath.Join(dir, "main.go")
	write(t, src, "package main\nfunc main() {}\n")
	out := filepath.Join(dir, name)
	args := []string{"build", "-o", out}
	if gui {
		args = append(args, "-ldflags", "-H=windowsgui")
	}
	args = append(args, src)
	cmd := exec.Command("go", args...)
	cmd.Env = append(os.Environ(), "GOOS=windows", "GOARCH=amd64")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cross build: %v (%s)", err, b)
	}
	return out
}

func TestPeSubsystemDetectsWrongType(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "p")
	_ = os.MkdirAll(sub, 0o755)
	console := buildTestPE(t, sub, "console.exe", false) // subsystem 3 (CUI)
	guiExe := buildTestPE(t, sub, "gui.exe", true)       // subsystem 2 (GUI)

	spec := GuardSpec{Type: "peSubsystem", File: filepath.Base(console), Expect: 3}
	if err := Check(spec, sub); err != nil {
		t.Fatalf("console exe: %v", err)
	}
	spec.File = filepath.Base(guiExe)
	if err := Check(spec, sub); err == nil {
		t.Fatal("GUI exe must fail subsystem=3 guard")
	}
}

func TestUnknownGuardTypeFails(t *testing.T) {
	if err := Check(GuardSpec{Type: "magic"}, t.TempDir()); err == nil {
		t.Fatal("unknown guard type must fail (exit 30 upstream)")
	}
}

// WIN-P2-6：safeJoin 用 HasPrefix(back, "..") 判越界，把仓库里合法的 `..foo.exe`
// 这类文件一并误拒；shasumCheck 用 strings.Fields 解析，含空格的文件名被拆成三段而
// 误判坏行，二进制标记 `*` 也被当成文件名的一部分。两者都让「能构建成功的产物」在
// 守卫阶段红掉。
func TestSafeJoinKeepsDotPrefixedNames(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "..foo.exe"), "x")
	write(t, filepath.Join(dir, "bin/..secret.dll"), "x")
	write(t, filepath.Join(dir, ".../readme"), "x")
	spec := GuardSpec{Type: "filesExist", Paths: []string{"..foo.exe", "bin/..secret.dll", ".../readme"}}
	if err := Check(spec, dir); err != nil {
		t.Fatalf("dot-prefixed names are inside the repo, not an escape: %v", err)
	}
	for _, rel := range []string{"..", "../outside", "bin/../../outside", "/etc/passwd"} {
		if _, err := safeJoin(dir, rel); err == nil {
			t.Fatalf("path %q must be rejected as an escape", rel)
		}
	}
}

func TestShasumCheckAcceptsShasumFormats(t *testing.T) {
	dir := t.TempDir()
	data := []byte("fresh build")
	write(t, filepath.Join(dir, "bin/my app.exe"), string(data))
	sum := sha(data)
	// 文本模式（双空格）与二进制模式（`*`）都是 `shasum -a 256 -b` 的真实输出。
	for _, line := range []string{sum + "  my app.exe\n", sum + " *my app.exe\n"} {
		write(t, filepath.Join(dir, "bin/SHA-256SUMS.txt"), line)
		spec := GuardSpec{Type: "shasumCheck", Manifest: "bin/SHA-256SUMS.txt"}
		if err := Check(spec, dir); err != nil {
			t.Fatalf("line %q: %v", line, err)
		}
	}
	// 含空格的文件名篡改后仍要失败（不能被拆词后当成别的文件）
	write(t, filepath.Join(dir, "bin/SHA-256SUMS.txt"), sum+"  my app.exe\n")
	write(t, filepath.Join(dir, "bin/my app.exe"), "tampered")
	spec := GuardSpec{Type: "shasumCheck", Manifest: "bin/SHA-256SUMS.txt"}
	if err := Check(spec, dir); err == nil {
		t.Fatal("tampered spaced filename must fail shasumCheck")
	}
}

func TestShasumCheckStillRejectsMalformedLines(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "bin/a.exe"), "x")
	bad := []string{
		"a.exe\n",                           // 没有摘要
		sha([]byte("x")) + "a.exe\n",        // 摘要与名字之间没有分隔
		sha([]byte("x"))[:63] + "  a.exe\n", // 摘要长度不足
		sha([]byte("x")) + "  \n",           // 只有摘要没有文件名
		sha([]byte("x")) + " X a.exe\n",     // 模式标记不是空格或 *
	}
	for _, line := range bad {
		write(t, filepath.Join(dir, "bin/SHA-256SUMS.txt"), line)
		spec := GuardSpec{Type: "shasumCheck", Manifest: "bin/SHA-256SUMS.txt"}
		if err := Check(spec, dir); err == nil {
			t.Fatalf("malformed line %q must be rejected", line)
		}
	}
}
