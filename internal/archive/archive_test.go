package archive

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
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

// 封存归档里根本没有的路径（例如某个 run 从未写过的步骤日志）是"没找到"，
// 不是"归档损坏"：后者只应出现在清单与磁盘不一致（缺件或封存后塞入）时。
func TestOpenSealedMissingPathIsNotFound(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "steps", "a.log"), "ok")
	if err := Seal(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenSealed(dir, "steps/nosuch.log"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing path err = %v, want fs.ErrNotExist", err)
	}
	// 封存后塞进来的文件（磁盘上有、清单里没有）才是完整性损坏。
	write(t, filepath.Join(dir, "steps", "injected.log"), "x")
	if _, err := OpenSealed(dir, "steps/injected.log"); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("unlisted file err = %v, want ErrIntegrity", err)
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

// cap 必须按截断后的实际大小核算：此前按原大小扣减，实际总大小仍超 cap 也放行。
// 一轮 1/4 不够时继续把非断言证据压小；只有断言证据本身超限才报 evidence_overflow。
func TestTruncateNonAssertCountsActualPostTruncateSize(t *testing.T) {
	dir := t.TempDir()
	assertFile := filepath.Join(dir, "steps", "selftest.log")
	write(t, assertFile, strings.Repeat("A", 2000))                       // 断言证据
	write(t, filepath.Join(dir, "detail.log"), strings.Repeat("B", 3000)) // 非断言证据
	if err := TruncateNonAssert(dir, []string{"steps/selftest.log"}, 2500); err != nil {
		t.Fatalf("cap reachable by truncating non-assert evidence, got %v", err)
	}
	var total int64
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if info, ierr := d.Info(); ierr == nil {
				total += info.Size()
			}
		}
		return nil
	})
	if total > 2500 {
		t.Fatalf("evidence still %d bytes, cap 2500", total)
	}
	if b, _ := os.ReadFile(assertFile); len(b) != 2000 {
		t.Fatalf("assert evidence truncated: %d", len(b))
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

// 清单列出、磁盘已删的文件必须被 Verify 判成 integrity broken：
// 删掉不利证据正是 checksums 清单要防的篡改形态，此前只查了反方向。
func TestVerifyDetectsMissingListedFile(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "steps", "a.log"), "keep")
	write(t, filepath.Join(dir, "steps", "b.log"), "delete me")
	if err := Seal(dir); err != nil {
		t.Fatal(err)
	}
	if err := Verify(dir); err != nil {
		t.Fatalf("intact archive: %v", err)
	}
	if err := os.Remove(filepath.Join(dir, "steps", "b.log")); err != nil {
		t.Fatal(err)
	}
	if err := Verify(dir); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("missing listed file must be integrity error, got %v", err)
	}
}

// 重封（改 verdict + 重算清单）与校验并发时，Verify 不能看到「新 verdict + 旧清单」的中间态
// （线上表现是 /artifacts 偶发 409 integrity_broken）。
func TestVerifyNeverSeesPartialReseal(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "verdict.json"), `{"status":"passed"}`)
	if err := Seal(dir); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 200; i++ {
			body := []byte(`{"status":"failed","n":` + strconv.Itoa(i) + `}`)
			if err := UpdateSealed(dir, func() error {
				return os.WriteFile(filepath.Join(dir, "verdict.json"), body, 0o600)
			}); err != nil {
				t.Errorf("UpdateSealed: %v", err)
				return
			}
		}
	}()
	for {
		select {
		case <-done:
			return
		default:
			if err := Verify(dir); err != nil {
				t.Fatalf("Verify saw a partial reseal: %v", err)
			}
		}
	}
}

// logs --pin 在封存后追加 .pinned、随后归档被重封：清单不该收录 .pinned，
// 否则 Verify 的反向缺件检查会把它报成 integrity broken（/artifacts 永久 409）。
func TestPinnedMarkerSurvivesReseal(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "steps", "a.log"), "log")
	if err := Seal(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".pinned"), []byte("pinned\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := UpdateSealed(dir, func() error {
		return os.WriteFile(filepath.Join(dir, "verdict.json"), []byte(`{"status":"failed"}`), 0o600)
	}); err != nil {
		t.Fatal(err)
	}
	if err := Verify(dir); err != nil {
		t.Fatalf("pinned archive after reseal must verify: %v", err)
	}
}

// R2-PIPE-3：归档超限截断只针对非断言证据。verdict.json / attestation.json 被截成
// 半段 JSON 后既是非法证据，又会随 checksums 一起封存；attestation 不会被重写，
// 损坏是永久的。
func TestTruncateNonAssertKeepsStructuralJSON(t *testing.T) {
	dir := t.TempDir()
	verdict := []byte(`{"status":"failed","failureClass":"test_failed"}`)
	att := []byte(`{"schemaVersion":1,"facts":{"guest":"ok"}}`)
	if err := os.WriteFile(filepath.Join(dir, "verdict.json"), verdict, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "attestation.json"), att, 0o600); err != nil {
		t.Fatal(err)
	}
	logDir := filepath.Join(dir, "steps")
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logDir, "build.log"), []byte("assertion output\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("line of guest output\n", 60_000) // ~1.2MiB，非断言证据
	if err := os.WriteFile(filepath.Join(logDir, "raw.log"), []byte(big), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := TruncateNonAssert(dir, []string{"steps/build.log"}, 64<<10); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "verdict.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(verdict) {
		t.Fatalf("verdict.json was altered: %q", got)
	}
	got, err = os.ReadFile(filepath.Join(dir, "attestation.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(att) {
		t.Fatalf("attestation.json was altered: %q", got)
	}
}
