package main_test

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// P1-8：skill/deploy 里出现的旗标必须可解析（run --json / reap --dry-run）。
func TestCmdFlagsParse(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "pve-ci")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Dir = "."
	if b, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v (%s)", err, b)
	}
	cases := [][]string{
		{"run", "--json", "--config", "/nonexistent.json"},
		{"reap", "--dry-run", "--config", "/nonexistent.json"},
	}
	for _, args := range cases {
		cmd := exec.Command(bin, args...)
		err := cmd.Run()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if code != 40 {
			t.Errorf("%v exit=%d, want 40 (unknown flag would be 2)", args, code)
		}
	}
}
