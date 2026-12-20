// 归档 GC：按保留期删除成功归档；失败归档按天保留，磁盘水位压力下只回收其非 steps 文件。
package archive

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Collect 扫描 dir 下的归档目录（含 steps/ 或 .sealed），返回被删除/回收的归档名。
// referenced 键为归档目录名；命中的归档不动（仍被产物引用）。
// seamGCAfterRename 是测试缝：rename-aside 之后、RemoveAll 之前调用（生产为 nil）。
var seamGCAfterRename func(aside string)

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
		// 上次删除中途崩溃留下的 .deleting-* 目录：直接清掉（不是归档叶子，不会被收集）。
		if strings.Contains(d.Name(), ".deleting-") {
			_ = os.RemoveAll(p)
			return fs.SkipDir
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
	// 正常按保留期清理；水位压力下额外按 mtime 从旧到新回收已明确通过的归档，
	// 不受 30 天保留期限制——磁盘写满会让所有 run 失败，优先丢弃可重建的成功证据。
	// 失败/未知归档始终整份保留，只在压力下回收其非 steps 文件。
	sort.Slice(entries, func(i, j int) bool { return entries[i].mod.Before(entries[j].mod) })
	for _, e := range entries {
		if referenced[e.name] {
			continue
		}
		// pin 标记与 referenced 同权：人工要求留证的归档任何压力下都不删。
		if pinned(e.path) {
			continue
		}
		state := classifyArchive(e.path)
		if state == archivePassed && (now.Sub(e.mod) > retain || pressure) {
			// 写锁内只做原子 rename，删除在锁外：几 GiB 归档的 RemoveAll 不再阻塞
			// Verify/打包读（已在读的文件句柄不受 unlink 影响）。
			aside := e.path + ".deleting-" + strconv.FormatInt(now.UnixNano(), 36)
			verifyMu.Lock()
			rerr := os.Rename(e.path, aside)
			verifyMu.Unlock()
			if rerr != nil {
				if errors.Is(rerr, fs.ErrNotExist) {
					// 单个归档被外部删掉可跳过；但连父目录都没了说明状态目录被卸挂/清空，
					// 这一轮 GC 实际在空转，必须报出来。
					if _, perr := os.Stat(filepath.Dir(e.path)); perr == nil {
						continue
					}
					return gone, fmt.Errorf("archive root disappeared during gc: %w", rerr)
				}
				return gone, rerr
			}
			// rename 成功时归档已经从原路径消失：先记回收，再删 aside。
			// RemoveAll 失败也不能把它从 gone 里丢掉（否则调用方看不到回收项，
			// 残留的 .deleting-* 也要等下一轮才清）。
			gone = append(gone, e.name)
			if seamGCAfterRename != nil {
				seamGCAfterRename(aside)
			}
			if rerr := os.RemoveAll(aside); rerr != nil {
				return gone, rerr
			}
			// 水位压力下按需回收：回收一份就重新看水位，够了就停。
			// 此前 pressure 只在循环前算一次 → 可用空间只差 0.1GiB 也会把保留期内的
			// 成功归档一次性全删光，证据不可恢复。
			if pressure {
				free, ferr := diskFree()
				if ferr != nil {
					return gone, ferr
				}
				if free >= minFree {
					pressure = false
				}
			}
			continue
		}
		if now.Sub(e.mod) <= retain {
			continue
		}
		// 失败或状态未知（verdict 缺失/损坏/读取失败）：整份保留，只有水位压力才回收非 steps。
		// 未知不等于成功——删掉无法证明通过的归档会丢证据（spec §25.7）。
		if pressure {
			if err := removeNonSteps(e.path); err != nil {
				return gone, err
			}
			gone = append(gone, e.name)
			if free, ferr := diskFree(); ferr != nil {
				return gone, ferr
			} else if free >= minFree {
				pressure = false
			}
		}
	}
	return gone, nil
}

// pinned：`pve-ci logs --pin` 留下的免 GC 标记。
func pinned(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, ".pinned"))
	return err == nil
}

// isArchiveDir 判断一个目录是否是归档叶子。只认归档命名空间内的布局
// （RelPath：`<project>/<YYYY>/<MM>/<DD>/<runID>`）且目录名必须是合法 runID：
// stateDir 下还有 products/<sha>、work/<runID> 等同样带 steps/ 子目录的结构，
// 把它们当归档回收会静默销毁仍被缓存引用的产物束。只认叶子，避免把日期目录当归档。
func isArchiveDir(p, name, root string) bool {
	if p == root {
		return false
	}
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return false
	}
	relSlash := filepath.ToSlash(rel)
	if !ValidRelPath(relSlash) || filepath.Base(relSlash) != name {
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

type archiveState int

const (
	archivePassed  archiveState = iota // 明确 passed 且无 failureClass：唯一可整份回收的归档
	archiveFailed                      // 明确失败
	archiveUnknown                     // verdict 缺失/损坏/不可读：保守保留
)

func classifyArchive(dir string) archiveState {
	b, err := os.ReadFile(filepath.Join(dir, "verdict.json"))
	if err != nil {
		return archiveUnknown
	}
	var v struct {
		Status       string `json:"status"`
		FailureClass string `json:"failureClass"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return archiveUnknown
	}
	switch {
	case v.Status == "passed" && v.FailureClass == "":
		return archivePassed
	case v.Status == "failed" || v.FailureClass != "":
		return archiveFailed
	default:
		// pending（封存后未被最终 verdict 刷新）或未知状态：按未知保守保留，
		// 绝不因为 teardown 前还看不出失败就整份删除。
		return archiveUnknown
	}
}

func removeNonSteps(dir string) error {
	// 删除与重写清单必须在写锁内：读路径（Verify/打包）不能看到「文件已删、清单仍旧」。
	verifyMu.Lock()
	defer verifyMu.Unlock()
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
		// verdict.json 是失败判据本身；.sealed/checksums.sha256 是剩余 steps 的完整性证明，
		// 三者都留着，压力回收后失败的 steps 仍可独立验证。
		if slashed == "verdict.json" || strings.HasPrefix(slashed, ".sealed") || slashed == checksumsName {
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
	// 清单必须跟着剩余文件重算：logs 按清单逐项 ReadSealed，还列着已回收的文件会把
	// 整份证据报成 evidenceIntegrity=broken。无条件重写（不只 victims>0）：
	// 上一轮删完文件后写清单失败的话，本轮没有 victims 也要补上，否则清单永久陈旧。
	if err := writeChecksums(dir); err != nil {
		return err
	}
	return nil
}
