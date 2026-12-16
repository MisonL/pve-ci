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

func TestPriorityOrdering(t *testing.T) {
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	retain := now.Add(time.Hour)
	entries := []Entry{
		{RunID: "retained-fail", Status: "failed", TerminalAt: now.Add(-40 * day), RetainUntil: &retain},
		{RunID: "old-fail-5d", Status: "failed", TerminalAt: now.Add(-5 * day)},
		{RunID: "old-fail-40d", Status: "failed", TerminalAt: now.Add(-40 * day)},
		{RunID: "pinned-old", Status: "passed", TerminalAt: now.Add(-60 * day), Pinned: true},
		{RunID: "success-2d", Status: "passed", TerminalAt: now.Add(-2 * day)},
		{RunID: "success-10d", Status: "passed", TerminalAt: now.Add(-10 * day)},
	}
	del := SelectForDelete(entries, now, KeepOpts{KeepLast: 30, SuccessDays: 7, FailDays: 30})
	got := map[string]bool{}
	for _, d := range del {
		got[d] = true
	}
	if got["retained-fail"] {
		t.Error("retainUntil 内的失败现场绝不能删")
	}
	if got["old-fail-5d"] {
		t.Error("30 天内的失败归档必须保留（优先级高于 keep-last）")
	}
	if !got["old-fail-40d"] {
		t.Error("超 30 天的失败归档应删除")
	}
	if got["pinned-old"] {
		t.Error("pinned 永不删")
	}
	if got["success-2d"] {
		t.Error("7 天内的成功归档保留")
	}
	if !got["success-10d"] {
		t.Error("超 7 天且不在 keep-last 的成功归档应删除")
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
