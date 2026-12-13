package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBuildTimeoutKillsProcessGroup(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "survived.txt")
	// 子进程 2 秒后写 marker；若只杀父进程，子进程会存活并写文件
	script := "( sleep 2; echo survived > " + marker + " ) & wait"
	steps := []BuildStep{{ID: "hang", Cmd: script, Shell: "bash", Timeout: 200 * time.Millisecond}}
	start := time.Now()
	err := RunBuild(context.Background(), dir, steps)
	if err == nil || !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("expected timeout error, got %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("timeout not enforced promptly: %v", time.Since(start))
	}
	time.Sleep(2500 * time.Millisecond)
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("child process survived timeout: process group not killed")
	}
}

func TestBuildRunsStepsInOrderWithEnv(t *testing.T) {
	dir := t.TempDir()
	steps := []BuildStep{
		{ID: "one", Cmd: "printf '1' >> order.txt", Shell: "bash", Timeout: 5 * time.Second},
		{ID: "two", Cmd: `printf '%s' "$MY_VAR" >> order.txt`, Shell: "bash", Timeout: 5 * time.Second,
			Env: map[string]string{"MY_VAR": "2"}},
	}
	if err := RunBuild(context.Background(), dir, steps); err != nil {
		t.Fatalf("RunBuild: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "order.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "12" {
		t.Fatalf("order file = %q, want \"12\"", b)
	}
}

func TestBuildFailureStopsChain(t *testing.T) {
	dir := t.TempDir()
	steps := []BuildStep{
		{ID: "fail", Cmd: "exit 3", Shell: "bash", Timeout: 5 * time.Second},
		{ID: "never", Cmd: "touch never.txt", Shell: "bash", Timeout: 5 * time.Second},
	}
	if err := RunBuild(context.Background(), dir, steps); err == nil {
		t.Fatal("failing step must abort build")
	}
	if _, err := os.Stat(filepath.Join(dir, "never.txt")); err == nil {
		t.Fatal("later steps must not run after failure")
	}
}

func TestCheckDirtyWhitelist(t *testing.T) {
	allowed := []string{"testdata/", "rsrc/winres.json", "rsrc_windows_386.syso", "rsrc_windows_amd64.syso"}
	if err := CheckDirty(allowed, []string{"testdata/fixture/fx64.reg", "rsrc/winres.json"}); err != nil {
		t.Fatalf("whitelisted dirt must pass: %v", err)
	}
	if err := CheckDirty(allowed, []string{"main.go"}); err == nil {
		t.Fatal("non-whitelisted dirt must fail")
	}
}
