package main

import (
	"strings"
	"testing"
)

// 服务端/代理回了非 JSON 响应体时，原样打印并退 0 会被 agent 当成成功。
func TestPrintJSONRejectsNonJSONBody(t *testing.T) {
	var code int
	out := captureStdout(t, func() {
		var stderr string
		stderr = captureStderr(t, func() { code = printJSON([]byte("<html>gateway error</html>")) })
		if !strings.Contains(stderr, "not JSON") {
			t.Errorf("stderr = %q, want not-JSON note", stderr)
		}
	})
	_ = out
	if code != 20 {
		t.Fatalf("exit = %d, want 20", code)
	}
}
