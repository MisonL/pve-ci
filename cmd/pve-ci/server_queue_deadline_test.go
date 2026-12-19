package main

import (
	"flag"
	"os"
	"strings"
	"testing"
	"time"
)

// P2-1：server 的 --queue-deadline 未显式给出时必须回落 config.queueDeadline
// （此前 flag 默认值 30m 覆盖一切，config 的 queueDeadline 改了不生效）。
func TestServerQueueDeadlineFromConfigUnlessFlagSet(t *testing.T) {
	newFS := func(args []string) (*flag.FlagSet, *time.Duration) {
		fs := flag.NewFlagSet("server", flag.ContinueOnError)
		qd := fs.Duration("queue-deadline", 0, "")
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		return fs, qd
	}
	fs, qd := newFS(nil)
	if got := resolveQueueDeadline(fs, *qd, 5*time.Minute); got != 5*time.Minute {
		t.Fatalf("no flag: got %s, want config 5m", got)
	}
	fs, qd = newFS([]string{"--queue-deadline", "2m"})
	if got := resolveQueueDeadline(fs, *qd, 5*time.Minute); got != 2*time.Minute {
		t.Fatalf("explicit flag: got %s, want 2m", got)
	}
	// 显式 0 有意义（不限排队上限）；不能被 config 默认值盖掉。
	fs, qd = newFS([]string{"--queue-deadline", "0s"})
	if got := resolveQueueDeadline(fs, *qd, 5*time.Minute); got != 0 {
		t.Fatalf("explicit zero: got %s, want 0", got)
	}
	// 负值必须报错，不能静默变成「不限排队上限」（与 config 面同口径）。
	fs, qd = newFS([]string{"--queue-deadline", "-5m"})
	if err := validateQueueDeadline(fs, *qd); err == nil {
		t.Fatalf("negative --queue-deadline must be rejected, got %s", resolveQueueDeadline(fs, *qd, 5*time.Minute))
	}
	fs, qd = newFS(nil)
	if err := validateQueueDeadline(fs, *qd); err != nil {
		t.Fatalf("unset flag must be accepted: %v", err)
	}
	fs, qd = newFS([]string{"--queue-deadline", "0s"})
	if err := validateQueueDeadline(fs, *qd); err != nil {
		t.Fatalf("explicit zero must be accepted (unlimited): %v", err)
	}
}

// server 命令的真实接线：--queue-deadline 传负值必须由 server 自己拒绝（exit 30）。
// 只在自造的 flagset 上验过是不够的：旗标改名或校验被挪位置都会漏。
func TestServerCommandRejectsNegativeQueueDeadline(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var code int
	errOut := captureStderr(t, func() { code = runServer([]string{"--queue-deadline", "-5m"}) })
	if code != 30 {
		t.Fatalf("runServer(--queue-deadline -5m) = %d, want 30", code)
	}
	if !strings.Contains(errOut, "queue-deadline") {
		t.Fatalf("stderr = %q, want queue-deadline rejection", errOut)
	}
}

// config 的 maxSourceBytes 必须真的接到 server.Config 上。
// 只测 config 解析和 server 处理器两边的话，中间这行掉了没人会发现
// （历史上就写死过 256MiB 常量，config 改了不生效）。
func TestServerCmdWiresConfigMaxSourceBytes(t *testing.T) {
	b, err := os.ReadFile("server_cmd.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "MaxSourceBytes: cfg.MaxSourceBytes") {
		t.Fatal("server_cmd.go must pass cfg.MaxSourceBytes into server.Config")
	}
}
