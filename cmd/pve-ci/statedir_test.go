package main

import (
	"os"
	"testing"
)

// --state-dir 此前只预扫不注册：命令里带它会被各子命令的 FlagSet 当成未知旗标退 2。
// 预扫后必须从参数里摘掉，并且设置环境变量（优先于 PVE_CI_STATE_DIR）。
func TestStripStateDirFlagConsumesFlag(t *testing.T) {
	t.Setenv("PVE_CI_STATE_DIR", "old")
	got := stripStateDirFlag([]string{"pve-ci", "--state-dir", "/tmp/x", "status", "--json"})
	if len(got) != 3 || got[1] != "status" || got[2] != "--json" {
		t.Fatalf("leftover args = %v", got)
	}
	if url := os.Getenv("PVE_CI_STATE_DIR"); url != "/tmp/x" {
		t.Fatalf("env = %q, want /tmp/x", url)
	}
	got = stripStateDirFlag([]string{"pve-ci", "status", "--state-dir=/tmp/y"})
	if len(got) != 2 || got[1] != "status" {
		t.Fatalf("equals form leftover = %v", got)
	}
	if v := os.Getenv("PVE_CI_STATE_DIR"); v != "/tmp/y" {
		t.Fatalf("equals form env = %q", v)
	}
	// 没有该旗标时原样返回。
	got = stripStateDirFlag([]string{"pve-ci", "reap", "--dry-run"})
	if len(got) != 3 {
		t.Fatalf("passthrough = %v", got)
	}
}
