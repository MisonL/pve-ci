// Package archive：本地归档封存与读回（v3 §8 步骤 16 归档与封存 / §6.5 归档布局）。
// 封存协议：临时目录写完 → checksums.sha256 → 原子 rename → sealed 标记；
// reader/reaper 只认 sealed 目录；读回校验 checksums，不符=integrity broken。
package archive

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MisonL/pve-ci/internal/schema"
)

const (
	checksumsName = "checksums.sha256"
	sealedName    = ".sealed"
)

// ErrIntegrity：归档内容与清单不符（证据损坏/被改）。与读文件的 IO 错误区分开，
// 调用方据此决定是「证据不可用」还是「服务端故障」。
var ErrIntegrity = errors.New("archive: integrity broken")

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

// verifyMu 串行化归档的「写清单/改 verdict」与「校验/打包读」，把两者之间的
// 毫秒级窗口关掉（refreshArchiveVerdict 先写 verdict.json 再重算清单，中间读到会误报
// integrity broken）。只保护本进程；不与其他进程共享。
var verifyMu sync.RWMutex

// Seal 计算全部文件的校验和清单并写 sealed 标记（先 fsync 清单，再原子落标记）。
func Seal(dir string) error {
	verifyMu.Lock()
	defer verifyMu.Unlock()
	return sealLocked(dir)
}

func sealLocked(dir string) error {
	if err := writeChecksums(dir); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, sealedName), []byte("sealed\n"), 0o600)
}

// UpdateSealed 在写锁内先执行 mutate（例如重写 verdict.json），再整体重算清单与封存标记：
// 读路径不会观察到「新 verdict + 旧清单」的中间态。
// mutate 内不得调用本包的加锁函数（Seal/UpdateSealed/Verify/ReadSealed/OpenSealed），
// Go 的 RWMutex 不可重入，会静默自死锁。
func UpdateSealed(dir string, mutate func() error) error {
	verifyMu.Lock()
	defer verifyMu.Unlock()
	if err := mutate(); err != nil {
		return err
	}
	return sealLocked(dir)
}

// writeChecksums 按当前目录内容重写 checksums.sha256（不含清单与 sealed 标记本身）。
// Seal 与压力回收（removeNonSteps 删掉非 steps 文件后）共用：清单必须与磁盘一致，
// 否则读路径按清单逐项校验时会把已回收的文件报成 integrity broken。
func writeChecksums(dir string) error {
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
		// .pinned 是封存之后由 logs --pin 追加的人工标记：不进清单，否则重封后
		// 「清单列出但读路径跳过」会让 Verify 永远报缺件。
		if rel == checksumsName || rel == sealedName || rel == ".pinned" {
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
	return os.Rename(tmp, csPath)
}

// sha256File 流式计算文件摘要：证据单个文件可达 500MiB，整份读进内存会在
// Seal/Verify 时把并发请求打成 OOM。
func sha256File(p string) (string, error) {
	f, err := os.Open(p)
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

// Sealed 判断目录是否已封存。
func Sealed(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, sealedName))
	return err == nil
}

// ReadSealed 读封存目录中的文件：清单必须列出该文件且磁盘内容与清单一致。
func ReadSealed(dir, rel string) ([]byte, error) {
	verifyMu.RLock()
	defer verifyMu.RUnlock()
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
		return nil, fmt.Errorf("%w: %s (checksum mismatch)", ErrIntegrity, rel)
	}
	return b, nil
}

// Verify 按清单核对整个归档目录：目录已封存、清单里每个文件存在且摘要一致，
// 目录里也没有清单外的普通文件（清单/封存标记与 .pinned 元数据除外）。
// HTTP 的 /artifacts 出口在打包前用它，与 CLI logs 的逐文件校验同口径。
// VerifyThen 在同一把读锁内先校验封存完整性，再执行 fn（通常是把目录打成 tar 往外写）。
// 分两次取锁会留下窗口：removeNonSteps 与归档 rename 都持写锁，读完清单到打包之间文件可以
// 被换掉或移走 —— 表现是 500（ENOENT）或一份静默缺件的 tar，而账本里 verdict 已经封存。
//
// fn 内不得调用本包任何加锁函数（Seal/UpdateSealed/Verify/ReadSealed/VerifyThen）：
// Go 的 RWMutex 不可重入，会静默自死锁。
func VerifyThen(dir string, fn func() error) error {
	verifyMu.RLock()
	defer verifyMu.RUnlock()
	if err := verifyLocked(dir); err != nil {
		return err
	}
	return fn()
}

func Verify(dir string) error {
	verifyMu.RLock()
	defer verifyMu.RUnlock()
	return verifyLocked(dir)
}

func verifyLocked(dir string) error {
	if !Sealed(dir) {
		return fmt.Errorf("archive %s not sealed", dir)
	}
	listed, err := readChecksums(dir)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	// 清单只解析一次：ReadSealed 每次调用都会重读清单，逐文件调用在大归档上是 O(n²)。
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, rerr := filepath.Rel(dir, p)
		if rerr != nil {
			return rerr
		}
		rel = filepath.ToSlash(rel)
		switch rel {
		case checksumsName, sealedName, ".pinned":
			return nil
		}
		want, ok := listed[rel]
		if !ok {
			return fmt.Errorf("%w: %s not in checksums", ErrIntegrity, rel)
		}
		seen[rel] = true
		got, herr := sha256File(p)
		if herr != nil {
			return herr
		}
		if got != want {
			return fmt.Errorf("%w: %s (checksum mismatch)", ErrIntegrity, rel)
		}
		return nil
	})
	if err != nil {
		return err
	}
	// 反方向也要查：清单里列出、磁盘上已不存在 = 缺件（删掉不利证据正是清单要防的篡改形态）。
	for rel := range listed {
		if rel == checksumsName || rel == sealedName || rel == ".pinned" {
			continue
		}
		if !seen[rel] {
			return fmt.Errorf("%w: %s listed but missing", ErrIntegrity, rel)
		}
	}
	return nil
}

// readChecksums 解析 checksums.sha256 为 path→摘要。
func readChecksums(dir string) (map[string]string, error) {
	b, err := os.ReadFile(filepath.Join(dir, checksumsName))
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.SplitN(line, "  ", 2)
		if len(f) == 2 {
			out[f[1]] = f[0]
		}
	}
	return out, nil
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
	// 清单里没有这个路径：磁盘上也没有就是"不存在"（调用方映射成 404）；磁盘上有
	// 说明是封存后塞进来的文件，按完整性损坏处理（与 Verify 的正向检查同口径）。
	if _, statErr := os.Stat(filepath.Join(dir, filepath.FromSlash(rel))); errors.Is(statErr, fs.ErrNotExist) {
		return "", fmt.Errorf("%w: %s", fs.ErrNotExist, rel)
	}
	return "", fmt.Errorf("%w: %s not in checksums", ErrIntegrity, rel)
}

// TruncateNonAssert：总大小超 cap 时只截断非断言证据；断言证据自身超限报 evidence_overflow。
func TruncateNonAssert(dir string, assertPaths []string, cap int64) error {
	assertSet := map[string]bool{}
	for _, a := range assertPaths {
		assertSet[filepath.ToSlash(a)] = true
	}
	var files []truncFile
	var total int64
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		rel = filepath.ToSlash(rel)
		// 结构性证据（清单、sealed 标记、verdict、attestation）不参与截断：
		// 截一段 JSON 会造出非法证据，还被 checksums 按坏内容重新封存。
		if rel == checksumsName || rel == sealedName || rel == "verdict.json" || rel == "attestation.json" {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		files = append(files, truncFile{rel, info.Size()})
		total += info.Size()
		return nil
	})
	if err != nil {
		return err
	}
	if total <= cap {
		return nil
	}
	// 第一轮保留前 1/4；仍超 cap 说明非断言证据特别大，再压到至多 4KiB 头。
	// 只有「断言证据 + 截断标记本身」就超过 cap 才算 evidence_overflow——一轮不够就
	// 判失败会把本可通过的 run 误判成 infra 失败。
	if err := truncatePass(dir, files, assertSet, 0, &total); err != nil {
		return err
	}
	if total > cap {
		if err := truncatePass(dir, files, assertSet, 4096, &total); err != nil {
			return err
		}
	}
	if total > cap {
		return fmt.Errorf("evidence_overflow: assert evidence plus truncation markers exceeds cap (%d > %d)", total, cap)
	}
	return nil
}

// truncatePass 截断非断言证据并同步更新 total（按截断后的实际大小核算）。
type truncFile struct {
	rel  string
	size int64
}

func truncatePass(dir string, files []truncFile, assertSet map[string]bool, minKeep int64, total *int64) error {
	for i := range files {
		f := &files[i]
		if assertSet[f.rel] {
			continue
		}
		p := filepath.Join(dir, filepath.FromSlash(f.rel))
		if err := truncateFileTo(p, minKeep); err != nil {
			return err
		}
		info, err := os.Stat(p)
		if err != nil {
			return err
		}
		*total += info.Size() - f.size
		f.size = info.Size()
	}
	return nil
}

// truncateFile 保留前 1/4 内容并追加 [truncated] 标记（非断言证据才允许走这里）。
func truncateFile(p string) error { return truncateFileTo(p, 0) }

// truncateFileTo 保留前 size/4 字节（maxKeep>0 时再压到至多 maxKeep）并追加 [truncated] 标记。
// 只读需要保留的前缀，不把整份文件读进内存；已很短的文件不再截断。
func truncateFileTo(p string, maxKeep int64) error {
	fi, err := os.Stat(p)
	if err != nil {
		return err
	}
	if fi.Size() <= 16 {
		return nil
	}
	keepLen := fi.Size() / 4
	if maxKeep > 0 && keepLen > maxKeep {
		keepLen = maxKeep
	}
	f, err := os.OpenFile(p, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	keep := make([]byte, keepLen)
	if _, err := io.ReadFull(f, keep); err != nil {
		return err
	}
	marker := []byte("\n[truncated]\n")
	if _, err := f.WriteAt(append(keep, marker...), 0); err != nil {
		return err
	}
	return f.Truncate(keepLen + int64(len(marker)))
}

// OpenSealed 打开封存归档中的文件并流式校验摘要（两遍：先算摘要比对清单，
// 再返回新句柄供调用方流式读取，内存占用与文件大小无关）。
// 摘要不符返回 ErrIntegrity；文件不存在返回 os.ErrNotExist。
func OpenSealed(dir, rel string) (io.ReadCloser, error) {
	verifyMu.RLock()
	defer verifyMu.RUnlock()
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
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	if _, cerr := io.Copy(h, f); cerr != nil {
		f.Close()
		return nil, cerr
	}
	f.Close()
	if hex.EncodeToString(h.Sum(nil)) != want {
		return nil, fmt.Errorf("%w: %s (checksum mismatch)", ErrIntegrity, rel)
	}
	return os.Open(p)
}
