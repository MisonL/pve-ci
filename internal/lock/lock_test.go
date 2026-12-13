package lock

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSecondAcquireReturnsHolder(t *testing.T) {
	dir := t.TempDir()
	t1, err := Acquire(dir, LeaseSpec{PID: os.Getpid(), TTL: 30 * time.Second})
	if err != nil {
		t.Fatalf("first Acquire: %v", err)
	}
	defer t1.Release()

	_, err = Acquire(dir, LeaseSpec{PID: os.Getpid(), TTL: 30 * time.Second})
	var held *ErrHeld
	if !errors.As(err, &held) {
		t.Fatalf("second Acquire err = %v, want *ErrHeld", err)
	}
	if held.Leader.PID != os.Getpid() || held.Leader.Epoch != t1.Epoch() {
		t.Errorf("leader info = %+v, want pid=%d epoch=%d", held.Leader, os.Getpid(), t1.Epoch())
	}
}

func TestStaleHeartbeatTakesOverWithBumpedEpoch(t *testing.T) {
	dir := t.TempDir()
	t1, err := Acquire(dir, LeaseSpec{PID: os.Getpid(), TTL: 30 * time.Second})
	if err != nil {
		t.Fatalf("first Acquire: %v", err)
	}
	e1 := t1.Epoch()
	t1.crash() // 模拟进程死亡：flock 随 fd 关闭释放，leader.json 残留

	t2, err := Acquire(dir, LeaseSpec{PID: 99999, TTL: 30 * time.Second})
	if err != nil {
		t.Fatalf("takeover Acquire: %v", err)
	}
	defer t2.Release()
	if t2.Epoch() != e1+1 {
		t.Errorf("takeover epoch = %d, want %d", t2.Epoch(), e1+1)
	}
	if err := CheckEpoch(dir, e1); !errors.Is(err, ErrFenced) {
		t.Errorf("CheckEpoch(old=%d) err = %v, want ErrFenced", e1, err)
	}
	if err := CheckEpoch(dir, t2.Epoch()); err != nil {
		t.Errorf("CheckEpoch(current) err = %v, want nil", err)
	}
}

func TestFencedTokenCannotWrite(t *testing.T) {
	dir := t.TempDir()
	t1, err := Acquire(dir, LeaseSpec{PID: os.Getpid(), TTL: 30 * time.Second})
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	e1 := t1.Epoch()
	t1.crash()

	t2, err := Acquire(dir, LeaseSpec{PID: 99999, TTL: 30 * time.Second})
	if err != nil {
		t.Fatalf("takeover: %v", err)
	}
	defer t2.Release()
	// 旧 token（进程死亡后残留对象不可用）的心跳必须被拒
	if err := t1.Heartbeat(); !errors.Is(err, ErrFenced) {
		t.Errorf("stale token Heartbeat err = %v, want ErrFenced", err)
	}
	if _, err := t2.Fence(); err != nil {
		t.Fatalf("Fence: %v", err)
	}
	if t2.Epoch() != e1+2 {
		t.Errorf("after fence epoch = %d, want %d", t2.Epoch(), e1+2)
	}
}

func TestHeartbeatWritesFreshTimestamp(t *testing.T) {
	dir := t.TempDir()
	tok, err := Acquire(dir, LeaseSpec{PID: os.Getpid(), TTL: 30 * time.Second})
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer tok.Release()
	if err := tok.Heartbeat(); err != nil {
		t.Fatalf("Heartbeat: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "leader.json"))
	if err != nil {
		t.Fatalf("read leader.json: %v", err)
	}
	var l struct {
		PID         int       `json:"pid"`
		Epoch       uint64    `json:"epoch"`
		HeartbeatAt time.Time `json:"heartbeatAt"`
		TTL         string    `json:"ttl"`
	}
	if err := json.Unmarshal(b, &l); err != nil {
		t.Fatalf("parse leader.json: %v", err)
	}
	if l.PID != os.Getpid() || l.Epoch != tok.Epoch() {
		t.Errorf("leader.json = %+v", l)
	}
	if time.Since(l.HeartbeatAt) > 5*time.Second {
		t.Errorf("heartbeatAt too old: %v", l.HeartbeatAt)
	}
}

func TestReleaseAllowsReacquire(t *testing.T) {
	dir := t.TempDir()
	t1, err := Acquire(dir, LeaseSpec{PID: os.Getpid(), TTL: 30 * time.Second})
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	e1 := t1.Epoch()
	if err := t1.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	t2, err := Acquire(dir, LeaseSpec{PID: os.Getpid(), TTL: 30 * time.Second})
	if err != nil {
		t.Fatalf("re-Acquire: %v", err)
	}
	defer t2.Release()
	if t2.Epoch() <= e1 {
		t.Errorf("epoch must be monotonic across release: %d <= %d", t2.Epoch(), e1)
	}
}
