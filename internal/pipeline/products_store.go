// 产物内容寻址存储（spec §13.1）：manifest 行集 + 文件副本，key = manifest 摘要。
// 一期产物 = ci.json stage.from 列出的文件（由构建后端回传）。
package pipeline

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/MisonL/pve-ci/internal/ciproj"
)

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// StoreProducts 把 srcDir 下的 stage.from 文件收进 root/products/<sha>/，返回 sha。
func StoreProducts(root string, p *ciproj.Project, srcDir string) (string, error) {
	seen := map[string]bool{}
	var names []string
	for _, se := range p.Stage {
		if se.From == "" || seen[se.From] {
			continue
		}
		seen[se.From] = true
		names = append(names, se.From)
	}
	sort.Strings(names)
	var manifest strings.Builder
	for _, name := range names {
		sum, err := sha256File(filepath.Join(srcDir, filepath.FromSlash(name)))
		if err != nil {
			return "", fmt.Errorf("products: %s: %w", name, err)
		}
		fmt.Fprintf(&manifest, "%s  %s\n", sum, name)
	}
	sum := sha256.Sum256([]byte(manifest.String()))
	key := hex.EncodeToString(sum[:])
	dir := filepath.Join(root, "products", key)
	if _, err := os.Stat(filepath.Join(dir, "manifest.sha256")); err == nil {
		return key, nil
	}
	tmp, err := os.MkdirTemp(root, ".products-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	for _, name := range names {
		src := filepath.Join(srcDir, filepath.FromSlash(name))
		dst := filepath.Join(tmp, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return "", err
		}
		b, err := os.ReadFile(src)
		if err != nil {
			return "", err
		}
		if err := os.WriteFile(dst, b, 0o600); err != nil {
			return "", err
		}
	}
	if err := os.WriteFile(filepath.Join(tmp, "manifest.sha256"), []byte(manifest.String()), 0o600); err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, dir); err != nil {
		if _, statErr := os.Stat(filepath.Join(dir, "manifest.sha256")); statErr == nil {
			return key, nil
		}
		return "", err
	}
	return key, nil
}

// ProductsExist 报告产物束存在且每个文件哈希与 manifest 一致。
// key 必须是 64 位小写 hex：拒绝越目录路径，磁盘访问前先校验。
func ProductsExist(root, key string) bool {
	if len(key) != 64 {
		return false
	}
	for _, c := range key {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	dir := filepath.Join(root, "products", key)
	b, err := os.ReadFile(filepath.Join(dir, "manifest.sha256"))
	if err != nil {
		return false
	}
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "  ", 2)
		if len(parts) != 2 {
			return false
		}
		sum, err := sha256File(filepath.Join(dir, filepath.FromSlash(parts[1])))
		if err != nil || sum != parts[0] {
			return false
		}
	}
	return true
}
