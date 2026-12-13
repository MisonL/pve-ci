// products GC：内容寻址产物目录按缓存引用 + 时间窗清理（reap 执行侧周期调用）。
package pipeline

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// PruneProducts 删除 productsRoot 下未被 keep 引用且 mtime 超过 maxAge 的目录。
func PruneProducts(productsRoot string, keep map[string]bool, maxAge time.Duration, now time.Time) ([]string, error) {
	entries, err := os.ReadDir(productsRoot)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var removed []string
	for _, e := range entries {
		if !e.IsDir() || keep[e.Name()] {
			continue
		}
		info, ierr := e.Info()
		if ierr != nil {
			continue
		}
		if now.Sub(info.ModTime()) <= maxAge {
			continue
		}
		if rerr := os.RemoveAll(filepath.Join(productsRoot, e.Name())); rerr != nil {
			return removed, fmt.Errorf("prune %s: %w", e.Name(), rerr)
		}
		removed = append(removed, e.Name())
	}
	return removed, nil
}
