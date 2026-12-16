// Package guestassets 以 go:embed 携带 guest 脚本（嵌入点见 scripts 包）：
// SHA256Set 进身份哈希与 staging manifest；BOM 契约在此钉死。
package guestassets

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"sort"

	"github.com/MisonL/pve-ci/scripts"
)

// FS 返回 guest 脚本目录视图（文件名平铺，如 run-step.ps1）。
func FS() fs.FS {
	sub, err := fs.Sub(scripts.FS, "guest")
	if err != nil {
		panic(err)
	}
	return sub
}

// SHA256Set 返回 文件名 → sha256 hex（身份与 manifest 的唯一来源）。
func SHA256Set() (map[string]string, error) {
	out := map[string]string{}
	err := fs.WalkDir(FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(FS(), p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		out[p] = hex.EncodeToString(sum[:])
		return nil
	})
	return out, err
}

// Names 返回排序后的脚本名清单。
func Names() ([]string, error) {
	set, err := SHA256Set()
	if err != nil {
		return nil, err
	}
	var names []string
	for n := range set {
		names = append(names, n)
	}
	sort.Strings(names)
	return names, nil
}

// VerifyBOM 校验每个 .ps1 以 UTF-8 BOM 开头（PS 5.1 中文断言恒真的前提）。
func VerifyBOM() error {
	return fs.WalkDir(FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(FS(), p)
		if err != nil {
			return err
		}
		if !bytes.HasPrefix(b, []byte{0xEF, 0xBB, 0xBF}) {
			return fmt.Errorf("guest script %s missing UTF-8 BOM", p)
		}
		return nil
	})
}
