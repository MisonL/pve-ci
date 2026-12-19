// Package archive：本地归档封存与读回（spec §5.8）。
// 封存协议：临时目录写完 → checksums.sha256 → 原子 rename → sealed 标记；
// reader/reaper 只认 sealed 目录；读回校验 checksums，不符=integrity broken。
package archive

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/MisonL/pve-ci/internal/schema"
)

const (
	checksumsName = "checksums.sha256"
	sealedName    = ".sealed"
)

// RelPath 返回 verdict.archive 相对路径：<project>/<YYYY>/<MM>/<DD>/<runId>。
func RelPath(project string, day time.Time, runID string) string {
	return path.Join(project, day.UTC().Format("2006/01/02"), runID)
}

// ValidRelPath 判断 verdict.archive 是否是归档 namespace 内的合法叶子相对路径：
// <project>/<YYYY>/<MM>/<DD>/<runID>。项目段必须是合法 slug（否则 ".." 之类的值会
// 让归档写出状态目录），日期段必须全是数字，末段必须是合法 runID。
// 读回路径（server.archiveDir）与写入路径（pipeline.writeRunArchive）同口径。
func ValidRelPath(rel string) bool {
	if rel == "" || strings.HasPrefix(rel, "/") || strings.Contains(rel, "\\") {
		return false
	}
	parts := strings.Split(rel, "/")
	if len(parts) != 5 {
		return false
	}
	if !schema.ValidProjectSlug(parts[0]) || !schema.ValidRunID(parts[4]) {
		return false
	}
	if len(parts[1]) != 4 || len(parts[2]) != 2 || len(parts[3]) != 2 {
		return false
	}
	for _, seg := range parts[1:4] {
		for _, r := range seg {
			if r < '0' || r > '9' {
				return false
			}
		}
	}
	return true
}

// Seal 计算全部文件的校验和清单并写 sealed 标记（先 fsync 清单，再原子落标记）。
func Seal(dir string) error {
	var files []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == checksumsName || rel == sealedName {
			return nil
		}
		files = append(files, rel)
		return nil
	})
	if err != nil {
		return fmt.Errorf("seal walk: %w", err)
	}
	sort.Strings(files)
	var b strings.Builder
	for _, rel := range files {
		sum, err := sha256File(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			return fmt.Errorf("seal %s: %w", rel, err)
		}
		fmt.Fprintf(&b, "%s  %s\n", sum, rel)
	}
	csPath := filepath.Join(dir, checksumsName)
	tmp := csPath + ".tmp"
	if err := os.WriteFile(tmp, []byte(b.String()), 0o600); err != nil {
		return err
	}
	if f, err := os.Open(tmp); err == nil {
		_ = f.Sync()
		f.Close()
	}
	if err := os.Rename(tmp, csPath); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, sealedName), []byte("sealed\n"), 0o600)
}

func sha256File(p string) (string, error) {
	b, err := os.ReadFile(p)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// Sealed 判断目录是否已封存。
func Sealed(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, sealedName))
	return err == nil
}

// ReadSealed 读封存目录中的文件：清单必须列出该文件且磁盘内容与清单一致。
func ReadSealed(dir, rel string) ([]byte, error) {
	if !Sealed(dir) {
		return nil, fmt.Errorf("archive %s not sealed", dir)
	}
	rel = filepath.ToSlash(rel)
	want, err := checksumOf(dir, rel)
	if err != nil {
		return nil, err
	}
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if !strings.HasPrefix(p, filepath.Clean(dir)+string(os.PathSeparator)) {
		return nil, fmt.Errorf("archive path escape: %s", rel)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(b)
	if hex.EncodeToString(sum[:]) != want {
		return nil, fmt.Errorf("integrity broken: %s (checksum mismatch)", rel)
	}
	return b, nil
}

func checksumOf(dir, rel string) (string, error) {
	b, err := os.ReadFile(filepath.Join(dir, checksumsName))
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.SplitN(line, "  ", 2)
		if len(f) == 2 && f[1] == rel {
			return f[0], nil
		}
	}
	return "", fmt.Errorf("integrity broken: %s not in checksums", rel)
}

// Entry 是清理判定的输入（reaper/GC 共用）。
type Entry struct {
	RunID       string
	Dir         string
	Status      string
	TerminalAt  time.Time
	RetainUntil *time.Time
	Pinned      bool
}

type KeepOpts struct {
	KeepLast    int
	SuccessDays int
	FailDays    int
}

// SelectForDelete 按 spec §5.8 优先级：retainUntil/pinned 永不删 > 失败 30 天 >
// keep-last N（按完成时间）> 成功 7 天。返回待删 RunID 列表。
func SelectForDelete(entries []Entry, now time.Time, opts KeepOpts) []string {
	sorted := append([]Entry{}, entries...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].TerminalAt.After(sorted[j].TerminalAt) })

	var del []string
	successKept := 0
	for _, e := range sorted {
		if e.Pinned {
			continue
		}
		if e.RetainUntil != nil && now.Before(*e.RetainUntil) {
			continue
		}
		age := now.Sub(e.TerminalAt)
		if e.Status == "failed" {
			if age > time.Duration(opts.FailDays)*24*time.Hour {
				del = append(del, e.RunID)
			}
			continue // 30 天内的失败归档保留（优先级高于 keep-last）
		}
		// 成功归档
		if age > time.Duration(opts.SuccessDays)*24*time.Hour {
			del = append(del, e.RunID)
			continue
		}
		successKept++
		if successKept > opts.KeepLast {
			del = append(del, e.RunID)
		}
	}
	return del
}

// TruncateNonAssert：总大小超 cap 时只截断非断言证据；断言证据自身超限报 evidence_overflow。
func TruncateNonAssert(dir string, assertPaths []string, cap int64) error {
	assertSet := map[string]bool{}
	for _, a := range assertPaths {
		assertSet[filepath.ToSlash(a)] = true
	}
	type fileInfo struct {
		rel  string
		size int64
	}
	var files []fileInfo
	var total int64
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		rel = filepath.ToSlash(rel)
		if rel == checksumsName || rel == sealedName {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		files = append(files, fileInfo{rel, info.Size()})
		total += info.Size()
		return nil
	})
	if err != nil {
		return err
	}
	if total <= cap {
		return nil
	}
	for _, f := range files {
		if !assertSet[f.rel] {
			if err := truncateFile(filepath.Join(dir, filepath.FromSlash(f.rel))); err != nil {
				return err
			}
			total -= f.size
		}
	}
	if total > cap {
		return fmt.Errorf("evidence_overflow: assert evidence alone exceeds cap (%d > %d)", total, cap)
	}
	return nil
}

// truncateFile 保留前 1/4 内容并追加 [truncated] 标记（非断言证据才允许走这里）。
func truncateFile(p string) error {
	b, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	if len(b) <= 16 {
		return nil
	}
	keep := b[:len(b)/4]
	return os.WriteFile(p, append(append([]byte{}, keep...), []byte("\n[truncated]\n")...), 0o600)
}
