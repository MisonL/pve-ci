package version

import (
	"regexp"
	"testing"
)

func TestDisplayLine(t *testing.T) {
	old := Version
	Version = "0.1.0"
	defer func() { Version = old }()
	if got, want := DisplayLine("abcdef1"), "0.1.0 (contract 2, commit abcdef1)"; got != want {
		t.Fatalf("DisplayLine(commit) = %q, want %q", got, want)
	}
	if got, want := DisplayLine(""), "0.1.0 (contract 2)"; got != want {
		t.Fatalf("DisplayLine(no commit) = %q, want %q", got, want)
	}
}

func TestCommitFormat(t *testing.T) {
	c := Commit()
	if c == "" {
		return // 测试二进制可能没有 vcs 信息；格式约束只在有值时生效
	}
	if !regexp.MustCompile(`^[0-9a-f]{7}$`).MatchString(c) {
		t.Fatalf("Commit() = %q, want 7 lowercase hex chars", c)
	}
}
