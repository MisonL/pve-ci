package main

import (
	"strings"
	"testing"
)

// R2-CLI-15：本地动词与 server 命令此前静默忽略位置参数（用户以为提交了自己的
// 文件/目录）。所有不接受位置参数的入口必须显式拒绝并退 30。
func TestLocalVerbsRejectPositionals(t *testing.T) {
	t.Setenv("PVE_CI_STATE_DIR", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	cases := []struct {
		name string
		call func() int
	}{
		{"status", func() int { return runStatus([]string{"bogus"}) }},
		{"logs", func() int { return runLogs([]string{"bogus"}) }},
		{"preflight", func() int { return runPreflight([]string{"bogus"}) }},
		{"template verify", func() int { return runTemplateVerify([]string{"bogus"}) }},
		{"vm destroy", func() int { return runVMDestroy([]string{"bogus"}) }},
		{"spare status", func() int { return runSpareStatus([]string{"bogus"}) }},
		{"spare provision", func() int { return runSpareProvision([]string{"bogus"}) }},
		{"server", func() int { return runServer([]string{"bogus"}) }},
		{"server migrate", func() int { return runServerMigrate([]string{"bogus"}) }},
		{"supervisor tick", func() int { return runSupervisor([]string{"tick", "bogus"}) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var code int
			out := captureStderr(t, func() { code = tc.call() })
			if code != 30 {
				t.Fatalf("exit=%d, want 30 (stderr=%s)", code, out)
			}
			if !strings.Contains(out, "不接受位置参数") {
				t.Fatalf("stderr = %q, want the positional rejection", out)
			}
		})
	}
}
