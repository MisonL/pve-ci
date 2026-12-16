package pipeline

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MisonL/pve-ci/internal/ciproj"
	"github.com/MisonL/pve-ci/internal/staging"
)

func TestStoreProductsContentAddressed(t *testing.T) {
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "hello-win.exe"), []byte("bin"), 0o600); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	key, err := StoreProducts(root, &ciproj.Project{Stage: []staging.StageEntry{{From: "hello-win.exe", To: "hello-win.exe"}}}, src)
	if err != nil || len(key) != 64 {
		t.Fatalf("key=%q err=%v", key, err)
	}
	if !ProductsExist(root, key) {
		t.Fatal("stored bundle must verify")
	}
	// 内容变化 → 新 key
	if err := os.WriteFile(filepath.Join(src, "hello-win.exe"), []byte("bin2"), 0o600); err != nil {
		t.Fatal(err)
	}
	key2, _ := StoreProducts(root, &ciproj.Project{Stage: []staging.StageEntry{{From: "hello-win.exe", To: "hello-win.exe"}}}, src)
	if key2 == key {
		t.Fatal("content change must change the key")
	}
	os.Remove(filepath.Join(root, "products", key2, "hello-win.exe"))
	if ProductsExist(root, key2) {
		t.Fatal("missing file must fail verification")
	}
}

func TestProductsExistRejectsTamperedAndBadKeys(t *testing.T) {
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "app.exe"), []byte("bin"), 0o600); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	p := &ciproj.Project{Stage: []staging.StageEntry{{From: "app.exe", To: "app.exe"}}}
	key, err := StoreProducts(root, p, src)
	if err != nil {
		t.Fatal(err)
	}
	// 同名文件内容被换掉 → manifest 哈希不符
	if err := os.WriteFile(filepath.Join(root, "products", key, "app.exe"), []byte("evil"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ProductsExist(root, key) {
		t.Fatal("tampered blob must fail verification")
	}
	for _, bad := range []string{"", "xyz", "../products", strings.Repeat("a", 63), strings.Repeat("A", 64)} {
		if ProductsExist(root, bad) {
			t.Fatalf("bad key %q must be rejected", bad)
		}
	}
	// 越目录 key：root/evil 自洽也不得被 "../evil" 命中
	evil := filepath.Join(root, "evil")
	if err := os.MkdirAll(evil, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(evil, "f.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256File2(t, filepath.Join(evil, "f.txt"))
	if err := os.WriteFile(filepath.Join(evil, "manifest.sha256"), []byte(sum+"  f.txt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ProductsExist(root, "../evil") {
		t.Fatal("path traversal key must be rejected before touching the filesystem")
	}
}

func sha256File2(t *testing.T, p string) string {
	t.Helper()
	sum, err := sha256File(p)
	if err != nil {
		t.Fatal(err)
	}
	return sum
}
