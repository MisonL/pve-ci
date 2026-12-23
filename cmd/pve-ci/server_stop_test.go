package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/lock"
)

// P3-11：SIGTERM 后 worker 超过 stop-grace 仍未停（teardown 可能没做完）不能伪装成 exit 0
// 正常停止——systemd 会记为失败并触发 OnFailure 告警。
func TestStopExitCodeFailsWhenWorkerOutlivesStopGrace(t *testing.T) {
	ch := make(chan error, 1) // 永不写入：worker 一直没停
	var buf bytes.Buffer
	code := stopExitCode(ch, 20*time.Millisecond, &buf)
	if code != 20 {
		t.Fatalf("exit code = %d, want 20 when worker outlives stop-grace", code)
	}
	if !strings.Contains(buf.String(), "did not stop within stop-grace") {
		t.Fatalf("stderr = %q, want stop-grace message", buf.String())
	}
}

func TestStopExitCodeFromWorkerResult(t *testing.T) {
	t.Run("clean stop", func(t *testing.T) {
		ch := make(chan error, 1)
		ch <- nil
		var buf bytes.Buffer
		if code := stopExitCode(ch, time.Second, &buf); code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if buf.Len() != 0 {
			t.Fatalf("stderr = %q, want empty", buf.String())
		}
	})
	t.Run("worker error", func(t *testing.T) {
		ch := make(chan error, 1)
		ch <- errors.New("boom")
		var buf bytes.Buffer
		if code := stopExitCode(ch, time.Second, &buf); code != 20 {
			t.Fatalf("exit code = %d, want 20", code)
		}
		if !strings.Contains(buf.String(), "server: worker: boom") {
			t.Fatalf("stderr = %q, want worker error line", buf.String())
		}
	})
}

// R2-SRV-17：单写者租约 TTL 只有 2 分钟，不刷心跳的话 leader.json 在启动两分钟后
// 就是过期状态——「谁持锁」对 supervisor/运维不再可信，接管判定也没了依据。
func TestHeartbeatLoopKeepsLeaseFresh(t *testing.T) {
	dir := t.TempDir()
	tok, err := lock.Acquire(dir, lock.LeaseSpec{PID: os.Getpid(), TTL: 2 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tok.Release() }()
	first, err := lock.ReadLeaderInfo(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var buf bytes.Buffer
	go heartbeatLoop(ctx, tok, 5*time.Millisecond, &buf)
	deadline := time.Now().Add(2 * time.Second)
	for {
		cur, rerr := lock.ReadLeaderInfo(dir)
		if rerr != nil {
			t.Fatal(rerr)
		}
		if cur.HeartbeatAt.After(first.HeartbeatAt) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("heartbeat never refreshed the lease (still %v)", first.HeartbeatAt)
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	// 停掉之后不再刷新（否则 released token 会被反复写）。
	time.Sleep(50 * time.Millisecond)
	if strings.Contains(buf.String(), "lease heartbeat") {
		t.Fatalf("heartbeat errors while the lease is held: %q", buf.String())
	}
}

// R2-SRV-17：监听失败必须以非 0 退出，并且要等 worker 收尾完再返回——提前返回会在
// teardown 还没做完时释放写锁，第二个实例于是能带着半死的 VM 现场接管。
func TestSuperviseListenFailureWaitsForWorkerTeardown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	workerDone := make(chan error, 1)
	errCh := make(chan error, 1)
	var buf bytes.Buffer
	torn := false
	go func() {
		<-ctx.Done()
		time.Sleep(20 * time.Millisecond)
		torn = true
		workerDone <- nil
	}()
	errCh <- errors.New("listen tcp 127.0.0.1:8165: address already in use")
	if code := supervise(ctx, cancel, workerDone, errCh, time.Second, &buf); code != 20 {
		t.Fatalf("exit code = %d, want 20 on listen failure", code)
	}
	if !torn {
		t.Fatal("supervise 在 worker 收尾前就返回了：写锁会被提前释放")
	}
	if !strings.Contains(buf.String(), "server: listen:") {
		t.Fatalf("stderr = %q, want listen failure line", buf.String())
	}
}

// worker 循环异常退出：取消上下文（让 HTTP/GC 一起停），并以 20 退出，
// 否则 systemd Restart=on-failure 不会重启，控制器静默停摆。
func TestSuperviseWorkerFailureCancelsAndFails(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	workerDone := make(chan error, 1)
	errCh := make(chan error, 1)
	var buf bytes.Buffer
	workerDone <- errors.New("worker loop died")
	if code := supervise(ctx, cancel, workerDone, errCh, time.Second, &buf); code != 20 {
		t.Fatalf("exit code = %d, want 20 when the worker dies", code)
	}
	if ctx.Err() == nil {
		t.Fatal("worker 退出后没有取消上下文：HTTP 与 GC 仍在跑")
	}
	if !strings.Contains(buf.String(), "server: worker: worker loop died") {
		t.Fatalf("stderr = %q, want worker error line", buf.String())
	}
}

// 优雅关闭（http.Server 返回 ErrServerClosed）与 SIGTERM 正常收尾都必须是 exit 0，
// 别让运维把「按计划停止」看成故障。
func TestSuperviseCleanStopsAreZero(t *testing.T) {
	t.Run("graceful listener close", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		workerDone := make(chan error, 1)
		errCh := make(chan error, 1)
		var buf bytes.Buffer
		errCh <- http.ErrServerClosed
		if code := supervise(ctx, cancel, workerDone, errCh, time.Second, &buf); code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if ctx.Err() != nil {
			t.Fatalf("context canceled by a graceful close: %v", ctx.Err())
		}
		if buf.Len() != 0 {
			t.Fatalf("stderr = %q, want empty", buf.String())
		}
	})
	t.Run("signal with clean worker stop", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		workerDone := make(chan error, 1)
		errCh := make(chan error, 1)
		var buf bytes.Buffer
		workerDone <- nil
		cancel()
		if code := supervise(ctx, cancel, workerDone, errCh, time.Second, &buf); code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if buf.Len() != 0 {
			t.Fatalf("stderr = %q, want empty", buf.String())
		}
	})
}
