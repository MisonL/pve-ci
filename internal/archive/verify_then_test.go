package archive

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// SRC-P3-3：/artifacts 此前先 Verify（取读锁、放锁），再单独遍历目录打 tar。两次取锁之间
// GC 可以插进来：removeNonSteps 与归档 rename 都持写锁，于是打包看到「清单里有、磁盘上没」
// —— 表现是一个 500（ENOENT），或者一份静默缺件的 tar 发给用户，而账本里 verdict 已封存。
// VerifyThen 必须在同一把读锁里把校验与打包做完。
func TestVerifyThenKeepsReadLockAcrossPack(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "steps", "selftest.log"), "nonce step=selftest\nok")
	write(t, filepath.Join(dir, "verdict.json"), `{"status":"passed"}`)
	if err := Seal(dir); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	stoleLock := false
	inside := make(chan struct{})
	go func() {
		<-inside
		// 这正是「分两次取锁」与「一次」的可观察差别：打包期间写锁必须拿不到。
		if verifyMu.TryLock() {
			mu.Lock()
			stoleLock = true
			mu.Unlock()
			verifyMu.Unlock()
		}
	}()

	if err := VerifyThen(dir, func() error {
		close(inside)
		time.Sleep(150 * time.Millisecond)
		return nil
	}); err != nil {
		t.Fatalf("VerifyThen: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if stoleLock {
		t.Fatal("the write lock was available while the archive was being packed")
	}
}

// fn 只在校验通过后运行；校验失败不得把一份坏归档打出去。
func TestVerifyThenSkipsPackWhenVerifyFails(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "steps", "a.log"), "x")
	if err := Seal(dir); err != nil {
		t.Fatal(err)
	}
	// 封存后偷改一个文件：Verify 必须报 ErrIntegrity，fn 不执行。
	if err := os.WriteFile(filepath.Join(dir, "steps", "a.log"), []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}
	ran := false
	err := VerifyThen(dir, func() error {
		ran = true
		return nil
	})
	if !errors.Is(err, ErrIntegrity) {
		t.Fatalf("err = %v, want ErrIntegrity", err)
	}
	if ran {
		t.Fatal("pack must not run after a failed verification")
	}
}

// 打包自身的错误要原样上抛（不能因为被包了一层就变成「校验失败」）。
func TestVerifyThenPropagatesPackError(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "verdict.json"), `{"status":"passed"}`)
	if err := Seal(dir); err != nil {
		t.Fatal(err)
	}
	sentinel := errors.New("disk gone")
	err := VerifyThen(dir, func() error { return sentinel })
	if !errors.Is(err, sentinel) {
		t.Fatalf("err = %v, want the pack error", err)
	}
}
