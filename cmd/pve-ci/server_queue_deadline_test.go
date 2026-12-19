package main

import (
	"flag"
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
}
