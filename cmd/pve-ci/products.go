// 产物内容寻址存储（spec D8）：products/<productsSHA>/manifest.json + 逐文件 sha 命名 blob。
// productsExist 逐文件校验内容哈希——缓存 no_change 的第三道门在生产路径真实生效。
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"github.com/MisonL/pve-ci/internal/ciproj"
	"github.com/MisonL/pve-ci/internal/paths"
)

type productsManifest struct {
	Files map[string]string `json:"files"` // stage from 路径 → blob sha
}

func productsDir(productsSHA string) string {
	return filepath.Join(paths.StateDir(), "products", productsSHA)
}

// storeProducts：把当前 stage 产物写入内容寻址存储，返回联合摘要（目录名的 SHA）。
func storeProducts(ci *ciproj.Project) (string, error) {
	type blob struct {
		from  string
		sha   string
		bytes []byte
	}
	var blobs []blob
	h := sha256.New()
	for _, se := range ci.Stage {
		b, err := os.ReadFile(filepath.Join(ci.RepoDir, se.From))
		if err != nil {
			return "", fmt.Errorf("products read %s: %w", se.From, err)
		}
		sum := sha256.Sum256(b)
		blobs = append(blobs, blob{from: se.From, sha: hex.EncodeToString(sum[:]), bytes: b})
		fmt.Fprintf(h, "%s:%s\n", se.From, hex.EncodeToString(sum[:]))
	}
	productsSHA := hex.EncodeToString(h.Sum(nil))
	dir := productsDir(productsSHA)
	if productsExist(productsSHA) {
		return productsSHA, nil
	}
	tmp := dir + ".tmp"
	_ = os.RemoveAll(tmp)
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return "", err
	}
	manifest := productsManifest{Files: map[string]string{}}
	for _, b := range blobs {
		if err := os.WriteFile(filepath.Join(tmp, b.sha), b.bytes, 0o600); err != nil {
			return "", err
		}
		manifest.Files[b.from] = b.sha
	}
	mb, _ := json.MarshalIndent(manifest, "", "  ")
	if err := os.WriteFile(filepath.Join(tmp, "manifest.json"), mb, 0o600); err != nil {
		return "", err
	}
	// 崩溃窗（RemoveAll 与 Rename 之间）只会丢该 SHA 目录 → productsExist=false → 冷启动重建（fail-safe 向）
	_ = os.RemoveAll(dir)
	if err := os.Rename(tmp, dir); err != nil {
		return "", err
	}
	return productsSHA, nil
}

// productsExist：manifest 存在且每个 blob 的内容哈希与命名一致才算可寻址。
var reHex64 = regexp.MustCompile(`^[0-9a-f]{64}$`)

func productsExist(productsSHA string) bool {
	if !reHex64.MatchString(productsSHA) {
		return false
	}
	dir := productsDir(productsSHA)
	mb, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return false
	}
	var m productsManifest
	if err := json.Unmarshal(mb, &m); err != nil || len(m.Files) == 0 {
		return false
	}
	for _, fileSHA := range m.Files {
		if !reHex64.MatchString(fileSHA) {
			return false // manifest 被外部篡改时防越目录读
		}
		b, err := os.ReadFile(filepath.Join(dir, fileSHA))
		if err != nil {
			return false
		}
		sum := sha256.Sum256(b)
		if hex.EncodeToString(sum[:]) != fileSHA {
			return false
		}
	}
	return true
}
