package main

import (
	"errors"
	"strings"
	"testing"
)

// 工作站上 `pve-ci audit` 不带 --server 会走 v1 的 SSH 会话核对，本机没有 ssh-audit 时
// 只剩一句 exit 127——看起来像环境坏了，会让人去装包或改 SSH，而 v3 的审计其实在服务端的库里。
// 失败信息必须点名 --server 这条路（同 watch 缺地址时点名 PVE_CI_SERVER 的口径）。
func TestAuditLocalFailureHintNamesServerFlag(t *testing.T) {
	hint := auditLocalFailureHint(errors.New("ssh ssh-audit failed: exit status 127"))
	for _, want := range []string{"--server", "audit", "--json"} {
		if !strings.Contains(hint, want) {
			t.Fatalf("hint %q missing %q", hint, want)
		}
	}
	if !strings.HasPrefix(hint, "audit:") {
		t.Fatalf("hint should be prefixed with the command name: %q", hint)
	}
}
