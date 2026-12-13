package lock

import (
	"errors"
	"os"
	"testing"
	"time"
)

// --wait 排队语义：锁被占时轮询等待，超时返回 ErrHeld；期间释放可获锁。
func TestAcquireWaitTimesOutHeld(t *testing.T) {
	dir := t.TempDir()
	holder, err := Acquire(dir, LeaseSpec{PID: os.Getpid(), TTL: 60 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()
	start := time.Now()
	_, err = AcquireWait(dir, LeaseSpec{PID: os.Getpid(), TTL: 60 * time.Second}, 120*time.Millisecond, 5*time.Millisecond)
	var held *ErrHeld
	if !errors.As(err, &held) {
		t.Fatalf("err = %v, want ErrHeld", err)
	}
	if time.Since(start) < 100*time.Millisecond {
		t.Fatalf("returned too early: %v", time.Since(start))
	}
}

func TestAcquireWaitSucceedsAfterRelease(t *testing.T) {
	dir := t.TempDir()
	holder, err := Acquire(dir, LeaseSpec{PID: os.Getpid(), TTL: 60 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		holder.Release()
	}()
	tok, err := AcquireWait(dir, LeaseSpec{PID: os.Getpid(), TTL: 60 * time.Second}, 2*time.Second, 5*time.Millisecond)
	if err != nil {
		t.Fatalf("AcquireWait: %v", err)
	}
	tok.Release()
}
