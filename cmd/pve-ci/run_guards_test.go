package main

import (
	"strings"
	"testing"

	"github.com/MisonL/pve-ci/internal/assert"
)

// WIN-P3-14：v1 的本地 CLI 把每个 buildGuard 都拿 repoDir 求值，完全不理 root。
// 远端 worker 会把 products 与 source 指向两棵树，本地却是同一棵 —— 配置写了 root
// 却静默按另一套语义通过，是最难查的那种「本地绿、远端红」。至少要让它说出来，
// 并且不让一个拼错的 root 悄悄走默认分支。
func TestLocalGuardRootCheck(t *testing.T) {
	cases := []struct {
		name      string
		roots     []string
		wantNote  bool
		wantError bool
	}{
		{"默认产物根不提示", []string{"", ""}, false, false},
		{"显式 products 要提示", []string{"products"}, true, false},
		{"source 要提示", []string{"source"}, true, false},
		{"只提示一次", []string{"source", "source"}, true, false},
		{"未知 root 报错", []string{"artifact"}, false, true},
		{"大小写不算数", []string{"Source"}, false, true},
		{"空白 root 报错", []string{" "}, false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			guards := make([]assert.GuardSpec, 0, len(c.roots))
			for _, r := range c.roots {
				guards = append(guards, assert.GuardSpec{Type: "filesExist", Root: r, Paths: []string{"bin/a.exe"}})
			}
			note, err := localGuardRootCheck(guards)
			if c.wantError {
				if err == nil {
					t.Fatalf("root %q must be rejected", c.roots)
				}
				if !strings.Contains(err.Error(), "root") {
					t.Fatalf("error must name root: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := note != ""; got != c.wantNote {
				t.Fatalf("note emitted = %v, want %v (note=%q)", got, c.wantNote, note)
			}
			if c.wantNote && !strings.Contains(note, "本地") {
				t.Fatalf("note must explain the local single-tree semantics: %q", note)
			}
			if strings.Contains(note, "\n") {
				t.Fatalf("note must stay one line: %q", note)
			}
		})
	}
}
