package main

import (
	"strings"
	"testing"
)

// CLI 错误输出统一脱敏：本地传输错误会带出内网地址，终端记录/工单/转录都会留原文。
func TestCLIErrorsAreRedacted(t *testing.T) {
	out := captureStderr(t, func() {
		eprintf("transport: dial %s:22 failed\n", "198.51.100.19")
		eprintln("plain failure:", "boom")
	})
	if strings.Contains(out, "198.51.100.19") {
		t.Fatalf("internal address leaked: %q", out)
	}
	if !strings.Contains(out, "REDACTED") {
		t.Fatalf("redaction marker missing: %q", out)
	}
	if !strings.Contains(out, "plain failure: boom") {
		t.Fatalf("ordinary text altered: %q", out)
	}
}
