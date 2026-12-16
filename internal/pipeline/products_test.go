package pipeline

import (
	"os"
	"path/filepath"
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
