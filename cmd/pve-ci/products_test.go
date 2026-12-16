package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/MisonL/pve-ci/internal/ciproj"
	"github.com/MisonL/pve-ci/internal/pvetransport"
	"github.com/MisonL/pve-ci/internal/runner"
	"github.com/MisonL/pve-ci/internal/staging"
)

// N2：内容寻址产物存储——写入、校验、缺件即不可寻址。
func TestProductStoreRoundtrip(t *testing.T) {
	t.Setenv("PVE_CI_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	os.MkdirAll(filepath.Join(repo, "bin"), 0o755)
	os.WriteFile(filepath.Join(repo, "bin/a.exe"), []byte("A"), 0o644)
	os.WriteFile(filepath.Join(repo, "bin/b.exe"), []byte("B"), 0o644)
	ci := &ciproj.Project{RepoDir: repo, Stage: []staging.StageEntry{
		{From: "bin/a.exe", To: `C:\ci\a.exe`},
		{From: "bin/b.exe", To: `C:\ci\b.exe`},
	}}
	sha, err := storeProducts(ci)
	if err != nil {
		t.Fatalf("storeProducts: %v", err)
	}
	if sha == "" {
		t.Fatal("empty products sha")
	}
	if !productsExist(sha) {
		t.Fatal("stored products must be addressable")
	}
	if productsExist("deadbeef") {
		t.Fatal("unknown sha must not be addressable")
	}
	// 删一个 blob → 不可寻址（内容寻址校验真实逐文件）
	root := filepath.Join(os.Getenv("PVE_CI_STATE_DIR"), "products", sha)
	entries, _ := os.ReadDir(root)
	for _, e := range entries {
		if e.Name() != "manifest.json" {
			os.Remove(filepath.Join(root, e.Name()))
			break
		}
	}
	if productsExist(sha) {
		t.Fatal("missing blob must break addressability")
	}
}

// m4：日志读回错误必须上浮（infra），不得静默。
func TestReadGuestLogErrorSurfaces(t *testing.T) {
	f := pvetransport.NewFake().On("FileReadAll", nil, fmt.Errorf("qga timeout"))
	_, err := runner.ReadGuestLog(context.Background(), f, 912, `C:\ci\logs\x.out.log`)
	if err == nil {
		t.Fatal("read error must surface")
	}
}

func TestProductsExistRejectsBadSHA(t *testing.T) {
	if productsExist("../etc") || productsExist("xyz") {
		t.Fatal("non-hex sha must be rejected")
	}
}
