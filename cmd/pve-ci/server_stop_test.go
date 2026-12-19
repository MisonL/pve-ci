package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"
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
