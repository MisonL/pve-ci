// 归档 GC：按保留期删除成功归档；失败归档按天保留，磁盘水位压力下只回收其非 steps 文件。
package archive

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Collect 扫描 dir 下的归档目录（含 steps/ 或 .sealed），返回被删除/回收的归档名。
// referenced 键为归档目录名；命中的归档不动（仍被产物引用）。
func Collect(dir string, retain time.Duration, now time.Time, referenced map[string]bool, diskFree func() (int64, error), minFree int64) ([]string, error) {
	var gone []string
	type entry struct {
		path string
		name string
		mod  time.Time
	}
	var entries []entry
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if !d.IsDir() {
			return nil
		}
		if !isArchiveDir(p, d.Name(), dir) {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return ierr
		}
		entries = append(entries, entry{path: p, name: d.Name(), mod: info.ModTime()})
		return filepath.SkipDir
	})
	if err != nil {
		return nil, err
	}
	pressure := false
	if minFree > 0 && diskFree != nil {
		free, ferr := diskFree()
		if ferr != nil {
			return nil, ferr
		}
		pressure = free < minFree
	}
	for _, e := range entries {
		if referenced[e.name] {
			continue
		}
		if now.Sub(e.mod) <= retain {
			continue
		}
		if archiveFailed(e.path) {
			// 失败归档按天保留；只有水位压力才回收非 steps 文件。
			if pressure {
				if err := removeNonSteps(e.path); err != nil {
					return gone, err
				}
				gone = append(gone, e.name)
			}
			continue
		}
		if err := os.RemoveAll(e.path); err != nil {
			return gone, err
		}
		gone = append(gone, e.name)
	}
	return gone, nil
}

// isArchiveDir 判断一个目录是否是归档叶子：含 steps/ 子目录或 .sealed 标记。
// 只认叶子，避免把 project/年/月/日 当成归档。
func isArchiveDir(p, name, root string) bool {
	if p == root {
		return false
	}
	if _, err := os.Stat(filepath.Join(p, "steps")); err == nil {
		return true
	}
	if _, err := os.Stat(filepath.Join(p, sealedName)); err == nil {
		return true
	}
	return false
}

func archiveFailed(dir string) bool {
	b, err := os.ReadFile(filepath.Join(dir, "verdict.json"))
	if err != nil {
		return false // 老归档无 verdict：按成功处理，保留期后可删
	}
	var v struct {
		Status       string `json:"status"`
		FailureClass string `json:"failureClass"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return false
	}
	return v.Status == "failed" || v.FailureClass != ""
}

func removeNonSteps(dir string) error {
	var victims []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if d.IsDir() {
			return nil
		}
		rel, rerr := filepath.Rel(dir, p)
		if rerr != nil {
			return rerr
		}
		slashed := filepath.ToSlash(rel)
		if strings.HasPrefix(slashed, "steps/") && strings.HasSuffix(slashed, ".log") {
			return nil
		}
		// verdict.json 是失败判据本身：留着，下轮 GC 才不会把失败归档当成功删掉。
		if slashed == "verdict.json" {
			return nil
		}
		victims = append(victims, p)
		return nil
	})
	if err != nil {
		return err
	}
	for _, p := range victims {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}
