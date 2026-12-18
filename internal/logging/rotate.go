// Package logging 是服务端日志轮转：按大小压缩归档，按份数/天数清理（spec §17.2）。
package logging

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const tsLayout = "20060102T150405"

// Writer 是带轮转的追加写器；并发安全。
type Writer struct {
	mu        sync.Mutex
	path      string
	max       int64
	files     int
	age       int
	now       func() time.Time
	f         *os.File
	size      int64
	closed    bool
	retryAt   time.Time // 轮转失败后的退避截止时间
	rotateErr error     // 最近一次轮转失败（成功轮转后清空）
}

// Open 打开（或创建）日志文件并做一次清理。
func Open(path string, maxBytes int64, maxFiles, maxAgeDays int, now func() time.Time) (*Writer, error) {
	if now == nil {
		now = time.Now
	}
	if maxFiles <= 0 {
		maxFiles = 5
	}
	if maxAgeDays <= 0 {
		maxAgeDays = 14
	}
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	w := &Writer{path: path, max: maxBytes, files: maxFiles, age: maxAgeDays, now: now}
	if err := w.reopen(); err != nil {
		return nil, err
	}
	// 上次退出时已越过上限（或外部补写过）：启动即轮转一次。
	if w.max > 0 && w.size >= w.max {
		if err := w.rotateLocked(); err != nil {
			_ = w.f.Close()
			return nil, err
		}
	}
	w.prune()
	return w, nil
}

func (w *Writer) reopen() error {
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	w.f = f
	w.size = fi.Size()
	return nil
}

func (w *Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, os.ErrClosed
	}
	if w.f == nil {
		if err := w.reopen(); err != nil {
			return 0, err
		}
	}
	if w.max > 0 && w.size+int64(len(p)) > w.max && w.size > 0 &&
		(w.retryAt.IsZero() || !w.now().Before(w.retryAt)) {
		if err := w.rotateLocked(); err != nil {
			// 轮转失败（磁盘满/目录只读等）：退避一分钟，期间照常追加，当前这行不丢。
			// 失败经 RotateError 暴露；这一行写成功了，Write 就返回成功。
			w.retryAt = w.now().Add(time.Minute)
			w.rotateErr = err
		} else {
			w.retryAt = time.Time{}
			w.rotateErr = nil
		}
	}
	if w.f == nil {
		return 0, w.rotateErr
	}
	n, err := w.f.Write(p)
	w.size += int64(n)
	return n, err
}

// RotateError 返回最近一次轮转失败（成功轮转或尚无失败时为 nil）。
func (w *Writer) RotateError() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.rotateErr
}

func (w *Writer) rotateLocked() error {
	if err := w.f.Close(); err != nil {
		return err
	}
	w.f = nil
	ts := w.now().UTC().Format(tsLayout)
	dst := strings.TrimSuffix(w.path, ".log") + "-" + ts + ".log.gz"
	for i := 2; ; i++ {
		_, err := os.Stat(dst)
		if err == nil {
			dst = strings.TrimSuffix(w.path, ".log") + fmt.Sprintf("-%s-%d.log.gz", ts, i)
			continue
		}
		if os.IsNotExist(err) {
			break
		}
		// 权限/IO 错误不是"文件已存在"：不能无限换名，也不能把 writer 留在无句柄状态。
		if rerr := w.reopen(); rerr != nil {
			return fmt.Errorf("rotate: stat %s: %v; reopen: %w", dst, err, rerr)
		}
		return fmt.Errorf("rotate: stat %s: %w", dst, err)
	}
	if err := gzipFile(w.path, dst); err != nil {
		// 压缩失败不能把写器留在「无句柄」状态：重开原文件继续追加，
		// 清掉半截归档，下一轮再试。
		_ = os.Remove(dst)
		if rerr := w.reopen(); rerr != nil {
			return fmt.Errorf("rotate: gzip: %v; reopen: %w", err, rerr)
		}
		return err
	}
	if err := os.Remove(w.path); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := w.reopen(); err != nil {
		return err
	}
	w.prune()
	return nil
}

func gzipFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	zw := gzip.NewWriter(out)
	_, cerr := io.Copy(zw, in)
	if err := zw.Close(); err != nil && cerr == nil {
		cerr = err
	}
	if err := out.Close(); err != nil && cerr == nil {
		cerr = err
	}
	return cerr
}

// prune 只保留最近 maxFiles-1 份压缩档，并删除超过 maxAgeDays 的。
func (w *Writer) prune() {
	dir := filepath.Dir(w.path)
	base := strings.TrimSuffix(filepath.Base(w.path), ".log")
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var gz []string
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasPrefix(name, base+"-") && strings.HasSuffix(name, ".log.gz") {
			gz = append(gz, filepath.Join(dir, name))
		}
	}
	sort.Slice(gz, func(i, j int) bool { return gz[i] > gz[j] }) // 文件名带时间戳，降序=最新在前
	cutoff := w.now().Add(-time.Duration(w.age) * 24 * time.Hour)
	keep := w.files - 1
	if keep < 1 {
		keep = 1
	}
	for i, p := range gz {
		fi, err := os.Stat(p)
		if err != nil {
			continue
		}
		if i >= keep || fi.ModTime().Before(cutoff) {
			_ = os.Remove(p)
		}
	}
}

func (w *Writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true
	if w.f == nil {
		return nil
	}
	return w.f.Close()
}

// ReportRotateErrors 周期检查轮转失败并写到 out（由调用方起 goroutine，ctx 取消即返回）。
// 同一个错误只报一次，轮转恢复后再失败会重新上报。
func ReportRotateErrors(ctx context.Context, w *Writer, out io.Writer, interval time.Duration) {
	if interval <= 0 {
		interval = time.Minute
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	last := ""
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			err := w.RotateError()
			key := rotateErrKey(err)
			if key != "" && key != last {
				fmt.Fprintf(out, "logging: rotate failed: %s\n", err.Error())
			}
			last = key
		}
	}
}

// rotateErrKey 是轮转失败的稳定身份：错误文本里带时间戳归档路径，去重不能按全文比。
func rotateErrKey(err error) string {
	if err == nil {
		return ""
	}
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Op + ": " + pe.Err.Error()
	}
	return err.Error()
}
