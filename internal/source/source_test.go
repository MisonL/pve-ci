package source

import (
	"archive/tar"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/store"
	"github.com/MisonL/pve-ci/internal/testutil"
)

func openSource(t *testing.T) *Store {
	t.Helper()
	st, err := store.Open(t.TempDir()+"/state.db", store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return NewStore(t.TempDir(), st)
}

func TestPruneSnapshotsRespectsRefsAgeAndNames(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	root := t.TempDir()
	st, err := store.Open(filepath.Join(root, "ci.db"), store.Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	sourcesDir := filepath.Join(root, "sources")
	if err := os.MkdirAll(sourcesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	old := testutil.Hex64("old-unreferenced")
	referenced := testutil.Hex64("old-referenced")
	young := testutil.Hex64("young-unreferenced")
	write := func(name string, age time.Duration) {
		t.Helper()
		path := filepath.Join(sourcesDir, name+".tar")
		if err := os.WriteFile(path, []byte("snapshot"), 0o600); err != nil {
			t.Fatal(err)
		}
		mt := now.Add(-age)
		if err := os.Chtimes(path, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	write(old, 8*24*time.Hour)
	write(referenced, 8*24*time.Hour)
	write(young, 2*24*time.Hour)
	if err := os.WriteFile(filepath.Join(sourcesDir, "not-a-sha.tar"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.PutSnapshot(ctx, store.SnapshotRow{Project: "p1", TarSHA: referenced, ContentSHA: "c", Actor: "u"}); err != nil {
		t.Fatal(err)
	}
	// 引用 = 还有活跃 run 在用它（登记行不算：登记行只说明「曾上传过」）。
	if _, _, err := st.CreateRun(ctx, store.CreateRunParams{
		ID: "r-keep", Project: "p1", Actor: "u", TarSHA: referenced, FlagsJSON: "{}",
		IdempotencyKey: "k-keep", RequestHash: "rh-keep",
	}); err != nil {
		t.Fatal(err)
	}
	removed, err := PruneSnapshots(ctx, root, st, SnapshotRetentionWindow, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || removed[0] != old {
		t.Fatalf("removed = %v, want [%s]", removed, old)
	}
	for _, tc := range []struct {
		name string
		want bool
	}{
		{old, false}, {referenced, true}, {young, true}, {"not-a-sha", true},
	} {
		_, statErr := os.Stat(filepath.Join(sourcesDir, tc.name+".tar"))
		if got := statErr == nil; got != tc.want {
			t.Fatalf("%s exists = %v, want %v (err=%v)", tc.name, got, tc.want, statErr)
		}
	}
}

func TestValidateMatrix(t *testing.T) {
	cases := []struct {
		name string
		typ  byte
		want error
	}{
		{"../evil", tar.TypeReg, ErrPathEscape}, {"/abs", tar.TypeReg, ErrPathEscape},
		{"a\\..\\..\\x", tar.TypeReg, ErrPathEscape}, {"a/../../x", tar.TypeReg, ErrPathEscape},
		{".. ", tar.TypeReg, ErrPathEscape}, {"dir/x. ", tar.TypeReg, ErrUnsupportedEntry},
		// SRC-P2-2：Win32 会剥掉尾随的空格与点，所以「尾随空格」和「尾随点」是同一类别名，
		// 只拒点等于让 "x " 落盘成 x；保留名也要按剥完的样子比，否则 "CON "/"NUL..." 绕过。
		{"x ", tar.TypeReg, ErrUnsupportedEntry}, {"dir/y ", tar.TypeReg, ErrUnsupportedEntry},
		{"CON ", tar.TypeReg, ErrUnsupportedEntry}, {"NUL...", tar.TypeReg, ErrUnsupportedEntry},
		{"CON", tar.TypeReg, ErrUnsupportedEntry}, {"CON.txt", tar.TypeReg, ErrUnsupportedEntry},
		{"dir/NUL/x", tar.TypeReg, ErrUnsupportedEntry}, {"a\x01b", tar.TypeReg, ErrUnsupportedEntry},
		{"C:x", tar.TypeReg, ErrUnsupportedEntry}, {"a<b", tar.TypeReg, ErrUnsupportedEntry},
		{"a//b", tar.TypeReg, ErrUnsupportedEntry}, {strings.Repeat("a", 256), tar.TypeReg, ErrUnsupportedEntry},
		{"link", tar.TypeSymlink, ErrUnsupportedEntry}, {"hard", tar.TypeLink, ErrUnsupportedEntry},
		{"dev", tar.TypeChar, ErrUnsupportedEntry}, {"fifo", tar.TypeFifo, ErrUnsupportedEntry},
	}
	for _, c := range cases {
		if _, err := Validate(testutil.MkTar(t, []testutil.Entry{{Name: c.name, Type: c.typ}}), DefaultLimits()); !errors.Is(err, c.want) {
			t.Fatalf("%q: %v", c.name, err)
		}
	}
	if _, err := Validate(testutil.MkTarMode(t, "bin/x", 0o4755), DefaultLimits()); !errors.Is(err, ErrUnsupportedEntry) {
		t.Fatalf("setuid: %v", err)
	}
}

func TestValidateAcceptsRecursiveDirectoryEntries(t *testing.T) {
	// The documented packaging command is `tar -C . -cf src.tar examples/hello-win`,
	// which emits TypeDir headers for each directory. Those are legal and must
	// be accepted, including the implied prefix relationship with their files.
	p := testutil.MkTar(t, []testutil.Entry{
		{Name: "examples/", Type: tar.TypeDir},
		{Name: "examples/hello-win/", Type: tar.TypeDir},
		{Name: "examples/hello-win/go.mod", Type: tar.TypeReg},
		{Name: "examples/hello-win/main.go", Type: tar.TypeReg},
	})
	m, err := Validate(p, DefaultLimits())
	if err != nil {
		t.Fatalf("recursive tar rejected: %v", err)
	}
	if len(m.Files) != 2 {
		t.Fatalf("want 2 files, got %d", len(m.Files))
	}
}

func TestValidateAcceptsDotRelativePaths(t *testing.T) {
	// `tar -C <dir> -cf src.tar .` emits "./" and "./file" member names.
	p := testutil.MkTar(t, []testutil.Entry{
		{Name: "./", Type: tar.TypeDir},
		{Name: "./go.mod", Type: tar.TypeReg},
	})
	m, err := Validate(p, DefaultLimits())
	if err != nil {
		t.Fatalf("dot-relative tar rejected: %v", err)
	}
	if _, ok := m.Files["go.mod"]; !ok {
		t.Fatalf("dot path not normalized: %+v", m.Files)
	}
}

// 单段 255 字节有上限，但整条路径没有：深路径在解包/构建侧可能超出文件系统限制
// （Linux PATH_MAX 4096），也会让 tar 成员名撑爆下游按路径处理的位置。
func TestCleanPathRejectsOverlongPath(t *testing.T) {
	seg := strings.Repeat("a", 100)
	deep := strings.Repeat(seg+"/", 50) + "f.txt"
	if len(deep) <= 4096 {
		t.Fatalf("fixture path too short: %d", len(deep))
	}
	if _, err := CleanPath(deep); !errors.Is(err, ErrUnsupportedEntry) {
		t.Fatalf("overlong path must be rejected, got %v", err)
	}
	ok := strings.Repeat("b", 100) + "/" + strings.Repeat("c", 100) + ".txt"
	if _, err := CleanPath(ok); err != nil {
		t.Fatalf("legal path rejected: %v", err)
	}
}

func TestValidateRejectsRegularFileAtArchiveRoot(t *testing.T) {
	// A regular file whose name normalizes to the archive root has no
	// place to land; it must be rejected rather than mapped to "".
	p := testutil.MkTar(t, []testutil.Entry{{Name: ".", Type: tar.TypeReg}})
	if _, err := Validate(p, DefaultLimits()); !errors.Is(err, ErrUnsupportedEntry) {
		t.Fatalf("root regular file: %v", err)
	}
}

func TestValidateStillRejectsFileUsedAsDirectory(t *testing.T) {
	p := testutil.MkTar(t, []testutil.Entry{
		{Name: "a", Type: tar.TypeReg},
		{Name: "a/b", Type: tar.TypeReg},
	})
	if _, err := Validate(p, DefaultLimits()); !errors.Is(err, ErrUnsupportedEntry) {
		t.Fatalf("file-as-directory: %v", err)
	}
}

func TestValidateDuplicatesPrefixLimitsAndPax(t *testing.T) {
	lim := Limits{MaxEntryBytes: 1 << 20, MaxTotalBytes: 1 << 20, MaxEntries: 2}
	if _, err := Validate(testutil.MkTar(t, []testutil.Entry{{Name: "a.txt", Type: tar.TypeReg}, {Name: "a.txt", Type: tar.TypeReg}}), lim); !errors.Is(err, ErrUnsupportedEntry) {
		t.Fatalf("dup: %v", err)
	}
	if _, err := Validate(testutil.MkTar(t, []testutil.Entry{{Name: "a", Type: tar.TypeReg}, {Name: "a/b", Type: tar.TypeReg}}), lim); !errors.Is(err, ErrUnsupportedEntry) {
		t.Fatalf("prefix: %v", err)
	}
	if _, err := Validate(testutil.MkTar(t, []testutil.Entry{{Name: "a", Type: tar.TypeReg}, {Name: "b", Type: tar.TypeReg}, {Name: "c", Type: tar.TypeReg}}), lim); !errors.Is(err, ErrArchiveTooLarge) {
		t.Fatalf("count: %v", err)
	}
	if _, err := Validate(testutil.MkTarWithPax(t, "../../evil"), lim); !errors.Is(err, ErrPathEscape) {
		t.Fatalf("pax: %v", err)
	}
	if _, err := Validate(testutil.MkTarWithGnuLongName(t, "../../evil"), lim); !errors.Is(err, ErrPathEscape) {
		t.Fatalf("gnu: %v", err)
	}
}

func TestUnpackRevalidatesAndCleans(t *testing.T) {
	bad := testutil.MkTar(t, []testutil.Entry{{Name: "../x", Type: tar.TypeReg}})
	dst := t.TempDir()
	if _, err := Unpack(bad, dst, "", DefaultLimits()); !errors.Is(err, ErrPathEscape) {
		t.Fatalf("revalidate: %v", err)
	}
	if ents, _ := os.ReadDir(dst); len(ents) != 0 {
		t.Fatalf("dst must stay empty, got %d", len(ents))
	}
	good := testutil.MkTar(t, []testutil.Entry{{Name: "a.txt", Type: tar.TypeReg}})
	if _, err := Unpack(good, dst, testutil.Hex64("wrong"), DefaultLimits()); !errors.Is(err, ErrTarSHAMismatch) {
		t.Fatalf("sha gate: %v", err)
	}
	if _, err := Unpack(good, dst, "", DefaultLimits()); err != nil {
		t.Fatalf("good: %v", err)
	}
}

// pemFixture 生成扫描用例的假 PEM：标记分段拼接（运行时仍是同一个字符串），源码里不出现
// 连续的 BEGIN…END 私钥文本，历史密钥扫描就不会把夹具当真实私钥（无需全局豁免）。
func pemFixture(label, body string) string {
	return "-----BEGIN " + label + "\n" + body + "\n" + "-----END " + label + "\n"
}

func TestSaveScansSecretsAndAudits(t *testing.T) {
	ctx := context.Background()
	s := openSource(t)
	cases := map[string]string{
		"pem":     pemFixture("OPENSSH PRIVATE KEY-----", "AAA"),
		"pem-ec":  pemFixture("EC PRIVATE KEY-----", "AAA"),
		"pem-dsa": pemFixture("DSA PRIVATE KEY-----", "AAA"),
		"pem-enc": pemFixture("ENCRYPTED PRIVATE KEY-----", "AAA"),
		"pem-pgp": pemFixture("PGP PRIVATE KEY BLOCK-----", "AAA"),
		"pve":     "PVEAPIToken=root@pam!ci=A1b2C3d4E5f6\n",
		"bearer":  "Authorization: Bearer " + fakeCredential() + "\n",
		"akia":    "AKIA" + "ABCDEFGHIJKLMNOP\n",
		"github":  "token: ghp_" + "abcdefghijklmnopqrstuvwxyz0123456789\n",
		"env-tok": "PVE_CI_TOKEN=" + "abcd1234efgh5678\n",
	}
	for name, body := range cases {
		f, err := os.Open(testutil.MkTarBody(t, "s", body))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Save(ctx, "demo", "actor", f, 1<<20); !errors.Is(err, ErrSecretDetected) {
			t.Fatalf("%s: %v", name, err)
		}
		f.Close()
	}
	n, err := s.st.CountAudit(ctx, "secret_detected")
	if err != nil || n != len(cases) {
		t.Fatalf("audit: %d %v", n, err)
	}
	if _, statErr := os.Stat(filepath.Join(s.root, "sources")); !os.IsNotExist(statErr) {
		t.Fatal("sources dir must not exist")
	}
}

func TestSaveEnforcesSizeLimit(t *testing.T) {
	ctx := context.Background()
	s := openSource(t)
	big := strings.Repeat("x", 2048)
	f, err := os.Open(testutil.MkTarBody(t, "big", big))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// 请求体超过 MaxSourceBytes 是「上传太大」(413)，与 tar 结构超限
	// （单条目/总量/条目数，400 archive_too_large）必须能分开：spec §25.1。
	if _, err := s.Save(ctx, "demo", "actor", f, 1024); !errors.Is(err, ErrBodyTooLarge) {
		t.Fatalf("size: %v, want ErrBodyTooLarge", err)
	}
}

func TestContentSHAIsDeterministic(t *testing.T) {
	m1 := &Manifest{Files: map[string]string{"b": testutil.Hex64("b"), "a": testutil.Hex64("a")}}
	m2 := &Manifest{Files: map[string]string{"a": testutil.Hex64("a"), "b": testutil.Hex64("b")}}
	s1, err := ContentSHA(m1)
	if err != nil {
		t.Fatal(err)
	}
	s2, _ := ContentSHA(m2)
	if s1 != s2 || len(s1) != 64 {
		t.Fatalf("%q %q", s1, s2)
	}
}

func TestSaveAcceptsBinaryWithoutNewlines(t *testing.T) {
	ctx := context.Background()
	s := openSource(t)
	// 单行 3MiB 的二进制形态内容：不能因为“行太长”被拒。
	body := "MZ\x00\x01" + strings.Repeat("\x00", 3<<20)
	f, err := os.Open(testutil.MkTarBody(t, "bin/app.exe", body))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := s.Save(ctx, "demo", "actor", f, 64<<20); err != nil {
		t.Fatalf("binary snapshot must upload: %v", err)
	}
}

func TestScanSecretsAcrossChunkBoundary(t *testing.T) {
	ctx := context.Background()
	s := openSource(t)
	// 让 "bearer " 正好跨过 1MiB 扫描块边界（tar 头 512 字节）。
	idx := (1 << 20) - 512 - 3
	body := strings.Repeat("x", idx) + "bearer " + fakeCredential() + "\n"
	f, err := os.Open(testutil.MkTarBody(t, "s", body))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := s.Save(ctx, "demo", "actor", f, 64<<20); !errors.Is(err, ErrSecretDetected) {
		t.Fatalf("secret across chunk boundary must be detected: %v", err)
	}
}

func TestShortPrefixesInBinariesAreFalsePositives(t *testing.T) {
	for _, body := range []string{
		"prefix ghp_ suffix",
		"akia at offset",
		"xoxb-nothing",
		"sk-ant-notlong",
	} {
		f := testutil.MkTarBody(t, "s", body)
		if ok, err := scanSecrets(context.Background(), f); err != nil {
			t.Fatal(err)
		} else if ok {
			t.Fatalf("short prefix %q rejected as secret", body)
		}
	}
	for _, body := range []string{
		"ghp_" + strings.Repeat("a", 20),
		"AKIA" + strings.Repeat("1", 16),
		"xoxb-" + strings.Repeat("T", 12),
		"sk-ant-" + strings.Repeat("k", 10),
	} {
		f := testutil.MkTarBody(t, "s", body)
		if ok, err := scanSecrets(context.Background(), f); err != nil || !ok {
			t.Fatalf("long token %q not detected: ok=%v err=%v", body, ok, err)
		}
	}
}

// 上限要给解包前缀留余量：4096 是 PATH_MAX，但落盘路径是 <StateDir>/work/<runID>/<rel>，
// 4090 字节的相对路径会通过校验、在 os.OpenFile 处变成 ENAMETOOLONG（infra 失败）。
func TestCleanPathReservesUnpackPrefix(t *testing.T) {
	long := strings.Repeat(strings.Repeat("a", 199)+"/", 20) // 4000 字节
	if len(long) != 4000 {
		t.Fatalf("fixture length %d", len(long))
	}
	if _, err := CleanPath(long); !errors.Is(err, ErrUnsupportedEntry) {
		t.Fatalf("path longer than reserved limit must be rejected, got %v", err)
	}
	ok := strings.Repeat(strings.Repeat("b", 199)+"/", 15) // 3000 字节
	if _, err := CleanPath(ok); err != nil {
		t.Fatalf("ordinary path rejected: %v", err)
	}
}
