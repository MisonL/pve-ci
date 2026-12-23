// Package lock 是 pve-ci 的单写者租约：flock 独占 + leader.json 心跳 + 单调 epoch。
// epoch 只增不减（存在 stateDir/epoch），任何旧 epoch 的写入都会 CheckEpoch 拒绝，
// 用于跨进程 fencing（v3 §25.6 单写者锁）。
package lock

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var ErrFenced = errors.New("lease fenced")

type LeaseSpec struct {
	PID int
	TTL time.Duration
}

type LeaderInfo struct {
	PID         int       `json:"pid"`
	Epoch       uint64    `json:"epoch"`
	HeartbeatAt time.Time `json:"heartbeatAt"`
	TTL         string    `json:"ttl"`
}

type ErrHeld struct{ Leader LeaderInfo }

func (e *ErrHeld) Error() string {
	return fmt.Sprintf("lease held by pid %d epoch %d (heartbeat %s)", e.Leader.PID, e.Leader.Epoch, e.Leader.HeartbeatAt.Format(time.RFC3339))
}

type Token struct {
	mu    sync.Mutex
	dir   string
	f     *os.File
	epoch uint64
	ttl   time.Duration
	pid   int
	dead  bool
}

func lockFile(dir string) string   { return filepath.Join(dir, "lock") }
func epochFile(dir string) string  { return filepath.Join(dir, "epoch") }
func leaderFile(dir string) string { return filepath.Join(dir, "leader.json") }

func atomicWrite(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func readEpoch(dir string) (uint64, error) {
	b, err := os.ReadFile(epochFile(dir))
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	n, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("corrupt epoch file: %w", err)
	}
	return n, nil
}

func bumpEpoch(dir string) (uint64, error) {
	cur, err := readEpoch(dir)
	if err != nil {
		return 0, err
	}
	next := cur + 1
	if err := atomicWrite(epochFile(dir), []byte(strconv.FormatUint(next, 10))); err != nil {
		return 0, err
	}
	return next, nil
}

// AcquireWait 在锁被占时按 interval 轮询至 wait，仍占则 ErrHeld（--wait 排队语义）。
func AcquireWait(dir string, spec LeaseSpec, wait, interval time.Duration) (*Token, error) {
	deadline := time.Now().Add(wait)
	for {
		tok, err := Acquire(dir, spec)
		if err == nil {
			return tok, nil
		}
		var held *ErrHeld
		if !errors.As(err, &held) {
			return nil, err
		}
		if wait <= 0 || time.Now().After(deadline) {
			return nil, err
		}
		time.Sleep(interval)
	}
}

// ReadLeaderInfo 读取当前 leader.json（供 supervisor 复核心跳；读取失败返回 zero + err）。
func ReadLeaderInfo(dir string) (LeaderInfo, error) {
	var info LeaderInfo
	b, err := os.ReadFile(leaderFile(dir))
	if err != nil {
		return info, err
	}
	if err := json.Unmarshal(b, &info); err != nil {
		return info, err
	}
	return info, nil
}

// CheckEpoch 断言 e 仍是当前 epoch；任何不一致（过期或超前）都返回 ErrFenced。
func CheckEpoch(dir string, epoch uint64) error {
	cur, err := readEpoch(dir)
	if err != nil {
		return err
	}
	if epoch != cur {
		return fmt.Errorf("%w: epoch %d != current %d", ErrFenced, epoch, cur)
	}
	return nil
}

func Acquire(dir string, spec LeaseSpec) (*Token, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("lock: mkdir: %w", err)
	}
	f, err := os.OpenFile(lockFile(dir), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("lock: open: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		var leader LeaderInfo
		if b, rerr := os.ReadFile(leaderFile(dir)); rerr == nil {
			_ = json.Unmarshal(b, &leader)
		}
		f.Close()
		return nil, &ErrHeld{Leader: leader}
	}
	epoch, err := bumpEpoch(dir)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("lock: epoch: %w", err)
	}
	t := &Token{dir: dir, f: f, epoch: epoch, ttl: spec.TTL, pid: spec.PID}
	if err := t.writeLeader(); err != nil {
		f.Close()
		return nil, err
	}
	return t, nil
}

func (t *Token) writeLeader() error {
	info := LeaderInfo{PID: t.pid, Epoch: t.epoch, HeartbeatAt: time.Now().UTC(), TTL: t.ttl.String()}
	b, err := json.Marshal(info)
	if err != nil {
		return err
	}
	return atomicWrite(leaderFile(t.dir), b)
}

func (t *Token) Epoch() uint64 { return t.epoch }

func (t *Token) Heartbeat() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.dead {
		return fmt.Errorf("%w: token released", ErrFenced)
	}
	return t.writeLeader()
}

// Fence 单调抬升 epoch（旧 epoch 的一切写入从此被拒），返回新 epoch。
func (t *Token) Fence() (uint64, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.dead {
		return 0, fmt.Errorf("%w: token released", ErrFenced)
	}
	next, err := bumpEpoch(t.dir)
	if err != nil {
		return 0, err
	}
	t.epoch = next
	if err := t.writeLeader(); err != nil {
		return 0, err
	}
	return next, nil
}

func (t *Token) Release() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.dead {
		return nil
	}
	t.dead = true
	_ = os.Remove(leaderFile(t.dir))
	return t.f.Close()
}

// crash 模拟进程死亡：关闭 fd（flock 由内核释放）但保留 leader.json/epoch 残留。
// 仅供测试使用。
func (t *Token) crash() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.dead {
		return
	}
	t.dead = true
	_ = t.f.Close()
}
