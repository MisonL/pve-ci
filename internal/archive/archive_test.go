package archive

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSealAndReader(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "steps", "selftest.log"), "nonce step=selftest\nok")
	write(t, filepath.Join(dir, "verdict.json"), `{"status":"passed"}`)
	if err := Seal(dir); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if !Sealed(dir) {
		t.Fatal("dir must be sealed after Seal")
	}
	// reader 只处理 sealed 目录
	unsealed := t.TempDir()
	write(t, filepath.Join(unsealed, "x.log"), "x")
	if Sealed(unsealed) {
		t.Fatal("unsealed dir must not claim sealed")
	}
}

func TestChecksumMismatchBreaksIntegrity(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "steps", "a.log"), "original")
	if err := Seal(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadSealed(dir, "steps/a.log"); err != nil {
		t.Fatalf("intact read: %v", err)
	}
	// 篡改后读取必须报完整性损坏
	write(t, filepath.Join(dir, "steps", "a.log"), "tampered")
	if _, err := ReadSealed(dir, "steps/a.log"); err == nil || !strings.Contains(err.Error(), "integrity") {
		t.Fatalf("tampered read err = %v, want integrity error", err)
	}
}

func TestTruncateOnlyNonAssertEvidence(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "steps", "selftest.log"), strings.Repeat("A", 1024)) // 断言证据
	write(t, filepath.Join(dir, "msi-detail.log"), strings.Repeat("B", 8192))        // 非断言证据
	if err := TruncateNonAssert(dir, []string{"steps/selftest.log"}, 4096); err != nil {
		t.Fatalf("TruncateNonAssert: %v", err)
	}
	assertB, _ := os.ReadFile(filepath.Join(dir, "steps", "selftest.log"))
	if len(assertB) != 1024 {
		t.Fatalf("assert evidence truncated: %d bytes", len(assertB))
	}
	detail, _ := os.ReadFile(filepath.Join(dir, "msi-detail.log"))
	if len(detail) >= 8192 {
		t.Fatalf("non-assert evidence must be truncated, got %d bytes", len(detail))
	}
	if !strings.Contains(string(detail), "[truncated]") {
		t.Fatal("truncated file must carry marker")
	}
	// 断言证据本身超限 → evidence_overflow 错误（不产出残缺绿）
	big := t.TempDir()
	write(t, filepath.Join(big, "steps", "selftest.log"), strings.Repeat("C", 8192))
	if err := TruncateNonAssert(big, []string{"steps/selftest.log"}, 1024); err == nil {
		t.Fatal("assert-only overflow must error evidence_overflow")
	}
}

// cap 必须按截断后的实际大小核算：此前按原大小扣减（截断只留 1/4 的文件记成 0），
// 实际总大小仍超 cap 也放行，evidence_overflow 永远不触发。
func TestTruncateNonAssertCountsActualPostTruncateSize(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "steps", "selftest.log"), strings.Repeat("A", 2000)) // 断言证据
	write(t, filepath.Join(dir, "detail.log"), strings.Repeat("B", 3000))            // 非断言证据
	// 截断后实际约 2000 + 750 + 标记 > 2500 → 必须报 overflow。
	err := TruncateNonAssert(dir, []string{"steps/selftest.log"}, 2500)
	if err == nil || !strings.Contains(err.Error(), "evidence_overflow") {
		t.Fatalf("post-truncation size still over cap must error evidence_overflow, got %v", err)
	}
}

// 截断只保留前 1/4 并追加标记（结果与整份读入时一致），且不把整份文件读进内存。
func TestTruncateFileKeepsQuarterAndMarker(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "big.log")
	write(t, p, strings.Repeat("D", 4000))
	if err := truncateFile(p); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	want := strings.Repeat("D", 1000) + "\n[truncated]\n"
	if string(b) != want {
		t.Fatalf("truncated = %d bytes, want %d (quarter + marker)", len(b), len(want))
	}
	// 短文件原样保留。
	small := filepath.Join(dir, "small.log")
	write(t, small, "1234567890123456")
	if err := truncateFile(small); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(small); string(b) != "1234567890123456" {
		t.Fatalf("short file must stay untouched: %q", b)
	}
}

func TestRedactSensitive(t *testing.T) {
	in := []byte(`connect 192.0.2.19 mac 52:54:00:aa:bb:cc sid S-1-5-21-100-200-300-1001 ` +
		`ak LTAI5tAbCdEfGh123 token=abc123 password=hunter2 user C:\Users\demo\AppData ` +
		`proxy http://user:pass@203.0.113.20:7890 ok
普通文本 校验通过 结果：失败 0 项`)
	out := string(Redact(in))
	for _, leaked := range []string{"192.0.2.19", "52:54:00:aa:bb:cc", "S-1-5-21", "LTAI", "hunter2", "C:\\Users\\demo", "pass@"} { // audit:allow：脱敏样本，故意包含敏感形态
		if strings.Contains(out, leaked) {
			t.Errorf("redact leaked %q in %q", leaked, out)
		}
	}
	if !strings.Contains(out, "校验通过") || !strings.Contains(out, "失败 0 项") {
		t.Error("redact must not touch business assertion text")
	}
}

func TestArchiveRelativePath(t *testing.T) {
	p := RelPath("demoapp-uninstaller", time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC), "20261213T023000-x-y0z1")
	if p != "demoapp-uninstaller/2026/12/13/20261213T023000-x-y0z1" {
		t.Fatalf("RelPath = %q", p)
	}
}

func TestSealAndReadSealedRoundTrip(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Seal(dir); err != nil {
		t.Fatal(err)
	}
	if !Sealed(dir) {
		t.Fatal("sealed marker missing")
	}
	b, err := ReadSealed(dir, "a.txt")
	if err != nil || string(b) != "payload" {
		t.Fatalf("read: %q %v", b, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadSealed(dir, "a.txt"); err == nil {
		t.Fatal("tampered archive must fail checksum verification")
	}
}
