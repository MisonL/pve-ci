package version

import (
	"regexp"
	"runtime/debug"
	"testing"
)

func TestDisplayLine(t *testing.T) {
	old := Version
	Version = "0.1.0"
	defer func() { Version = old }()
	if got, want := DisplayLine("abcdef1"), "0.1.0 (contract 3, commit abcdef1)"; got != want {
		t.Fatalf("DisplayLine(commit) = %q, want %q", got, want)
	}
	if got, want := DisplayLine(""), "0.1.0 (contract 3)"; got != want {
		t.Fatalf("DisplayLine(no commit) = %q, want %q", got, want)
	}
}

// go install <mod>/cmd/pve-ci@v0.1.1 不经过 Makefile，没有人给它注入 Version。
// 这种构建里版本必须从 Go 的构建信息取回真值，否则用户装上了发布版却被报成 "dev"，
// 而 skill check / 工单排查都靠这一行判断手上是哪一版。
func TestDisplayVersionPrefersInjectedValue(t *testing.T) {
	info := &debug.BuildInfo{Main: debug.Module{Version: "v9.9.9"}}
	if got, want := displayVersion("0.1.1", info), "0.1.1"; got != want {
		t.Fatalf("displayVersion(injected) = %q, want %q（注入值必须赢过构建信息）", got, want)
	}
}

func TestDisplayVersionFallsBackToModuleVersion(t *testing.T) {
	info := &debug.BuildInfo{Main: debug.Module{Version: "v0.1.1"}}
	if got, want := displayVersion("dev", info), "0.1.1"; got != want {
		t.Fatalf("displayVersion(dev, v0.1.1) = %q, want %q（要剥掉 tag 的 v 前缀，与 Makefile 注入的同形）", got, want)
	}
}

// 仓库里直接 go build 时主模块版本是 "(devel)"，那不是版本，别把它当发布号印出去。
func TestDisplayVersionKeepsDevForUnreleasedBuilds(t *testing.T) {
	for _, injected := range []string{"dev", ""} {
		info := &debug.BuildInfo{Main: debug.Module{Version: "(devel)"}}
		if got := displayVersion(injected, info); got != "dev" {
			t.Fatalf("displayVersion(%q, (devel)) = %q, want \"dev\"", injected, got)
		}
	}
	if got := displayVersion("dev", nil); got != "dev" {
		t.Fatalf("displayVersion(dev, nil) = %q, want \"dev\"（读不到构建信息时不猜）", got)
	}
	if got := displayVersion("dev", &debug.BuildInfo{Main: debug.Module{Version: "none"}}); got != "dev" {
		t.Fatalf("displayVersion(dev, none) = %q, want \"dev\"", got)
	}
}

func TestDisplayLineUsesBuildInfoWhenUninjected(t *testing.T) {
	old := Version
	Version = "dev"
	defer func() { Version = old }()
	line := displayLine(displayVersion(Version, &debug.BuildInfo{Main: debug.Module{Version: "v0.2.0"}}), "")
	if want := "0.2.0 (contract 3)"; line != want {
		t.Fatalf("displayLine = %q, want %q", line, want)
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
