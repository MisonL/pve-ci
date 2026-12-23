package main

import (
	"os"
	"testing"
)

// --state-dir 此前只预扫不注册：命令里带它会被各子命令的 FlagSet 当成未知旗标退 2。
// 预扫后必须从参数里摘掉，并且设置环境变量（优先于 PVE_CI_STATE_DIR）。
func TestStripStateDirFlagConsumesFlag(t *testing.T) {
	t.Setenv("PVE_CI_STATE_DIR", "old")
	got, err := stripStateDirFlag([]string{"pve-ci", "--state-dir", "/tmp/x", "status", "--json"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[1] != "status" || got[2] != "--json" {
		t.Fatalf("leftover args = %v", got)
	}
	if url := os.Getenv("PVE_CI_STATE_DIR"); url != "/tmp/x" {
		t.Fatalf("env = %q, want /tmp/x", url)
	}
	got, err = stripStateDirFlag([]string{"pve-ci", "status", "--state-dir=/tmp/y"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[1] != "status" {
		t.Fatalf("equals form leftover = %v", got)
	}
	if v := os.Getenv("PVE_CI_STATE_DIR"); v != "/tmp/y" {
		t.Fatalf("equals form env = %q", v)
	}
	// 没有该旗标时原样返回。
	got, err = stripStateDirFlag([]string{"pve-ci", "reap", "--dry-run"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("passthrough = %v", got)
	}
}

// R2-CLI-14：单横线也是 flag 包的合法写法；缺值/后跟另一个旗标时必须报错，
// 不能把 `--json` 之类当成目录名吞掉。
func TestStripStateDirSingleDashAndMissingValue(t *testing.T) {
	t.Setenv("PVE_CI_STATE_DIR", "old")
	got, err := stripStateDirFlag([]string{"pve-ci", "status", "-state-dir", "/tmp/z"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[1] != "status" {
		t.Fatalf("single-dash leftover = %v", got)
	}
	if v := os.Getenv("PVE_CI_STATE_DIR"); v != "/tmp/z" {
		t.Fatalf("single-dash env = %q", v)
	}
	got, err = stripStateDirFlag([]string{"pve-ci", "status", "-state-dir=/tmp/w"})
	if err != nil || len(got) != 2 {
		t.Fatalf("single-dash equals: %v %v", got, err)
	}
	for _, bad := range [][]string{
		{"pve-ci", "status", "--state-dir"},
		{"pve-ci", "status", "--state-dir", "--json"},
		{"pve-ci", "status", "-state-dir", "--json"},
		{"pve-ci", "status", "--state-dir="},
	} {
		if _, err := stripStateDirFlag(bad); err == nil {
			t.Errorf("%v: missing value must be an error, not a swallowed flag", bad)
		}
	}
}
