package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 面向用户的文档里的命令，一旦和代码/发布版本脱节，照抄的人就会撞上「命令不存在」或装到旧版。
// 这类账在本仓库已经吃过几次（发布说明里残留旧口径、runbook 的体检块按已废弃布局写），
// 所以把最容易烂的两处钉住：README 的 go install 钉版本、usage.md 对 project delete 确认门的描述。

func readRepoDoc(t *testing.T, rel ...string) string {
	t.Helper()
	p := filepath.Join(append([]string{"..", ".."}, rel...)...)
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return string(b)
}

// `go install ...@vX.Y.Z` 必须跟着 VERSION 走：v0.1.3 发出去之后 README 仍钉着 v0.1.2，
// 新用户照抄装到的是上一版，而且 --version 里没有 commit 号，他很难自己发现。
func TestReadmeGoInstallPinnedVersionMatchesVERSION(t *testing.T) {
	version := strings.TrimSpace(readRepoDoc(t, "VERSION"))
	if version == "" {
		t.Fatal("VERSION is empty")
	}
	readme := readRepoDoc(t, "README.md")
	const prefix = "go install github.com/MisonL/pve-ci/cmd/pve-ci@v"
	var found []string
	for _, line := range strings.Split(readme, "\n") {
		if i := strings.Index(line, prefix); i >= 0 {
			fields := strings.Fields(strings.TrimSpace(line[i+len(prefix):]))
			if len(fields) == 0 {
				t.Fatalf("%s 后面没有版本号: %q", prefix, line)
			}
			found = append(found, fields[0])
		}
	}
	if len(found) != 1 {
		t.Fatalf("README must carry exactly one %q line, got %d: %v", prefix, len(found), found)
	}
	if found[0] != version {
		t.Errorf("README pins go install@v%s but VERSION is %s — 发版时一并更新这一行", found[0], version)
	}
}

// project delete 的确认门在代码里（cmd/pve-ci/project_delete_gate.go），文档必须同时提到
// 两个旗标；只写 --yes 会让运维以为一个旗标就够，两个都不写就是上一个状态。
func TestUsageDocDescribesProjectDeleteGate(t *testing.T) {
	usage := readRepoDoc(t, "docs", "usage.md")
	matched := false
	for _, para := range strings.Split(usage, "\n\n") {
		p := strings.ToLower(para)
		if !strings.Contains(p, "project") || !strings.Contains(p, "delete") {
			continue
		}
		if strings.Contains(para, "--yes") && strings.Contains(para, "--confirm") {
			matched = true
			break
		}
	}
	if !matched {
		t.Error("docs/usage.md 里必须有一段同时说明 project delete 的 --yes 与 --confirm（与 cmd/pve-ci/project_delete_gate.go 对齐）")
	}
}
