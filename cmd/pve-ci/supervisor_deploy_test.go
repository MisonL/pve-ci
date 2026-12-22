package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// P3-12：`pve-ci supervisor install` 靠 findDeployFile 找 launchd 模板，而它只认
// 「cwd 下的 deploy/」和「二进制旁的 ../deploy/」。装到 /usr/local/bin 之后两者都不存在
// （/usr/local/deploy 不是东西），安装直接以 20 失败；从仓库里跑才碰巧能成。
// 模板必须内嵌进二进制（deploy 包 embed），仓库外安装同样可用。
func TestSupervisorInstallWorksOutsideRepo(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	// 切到仓库外的空目录：./deploy 不存在
	t.Chdir(t.TempDir())
	orig := os.Args[0]
	os.Args[0] = "/usr/local/bin/pve-ci"
	defer func() { os.Args[0] = orig }()

	if code := runSupervisor([]string{"install"}); code != 0 {
		t.Fatalf("supervisor install outside the repo must work, got exit %d", code)
	}
	plist := filepath.Join(home, "Library", "LaunchAgents", "dev.pve-ci.supervisor.plist")
	b, err := os.ReadFile(plist)
	if err != nil {
		t.Fatalf("plist not written: %v", err)
	}
	body := string(b)
	if strings.Contains(body, "__PVE_CI_BINARY__") || strings.Contains(body, "__HOME__") {
		t.Fatalf("placeholders must be substituted:\n%s", body)
	}
	if !strings.Contains(body, "dev.pve-ci.supervisor") {
		t.Fatalf("plist does not look like the supervisor template:\n%s", body)
	}
}

// 仓库里跑时仍优先读磁盘上的 deploy/（改模板不用重新编译），只有找不到才退回内嵌副本。
func TestFindDeployFilePrefersDiskThenEmbedded(t *testing.T) {
	if p := findDeployFile("launchd/dev.pve-ci-supervisor.plist.tmpl"); !strings.HasPrefix(p, "deploy") && !filepath.IsAbs(p) {
		t.Fatalf("from the repo, findDeployFile must resolve to a path, got %q", p)
	}
	// 内容层面：内嵌副本与磁盘副本必须一致（两份漂移等于埋雷）
	disk, err := os.ReadFile(filepath.Join("..", "..", "deploy", "launchd", "dev.pve-ci-supervisor.plist.tmpl"))
	if err != nil {
		t.Fatal(err)
	}
	emb, err := deployFile("launchd/dev.pve-ci-supervisor.plist.tmpl")
	if err != nil {
		t.Fatalf("embedded copy missing: %v", err)
	}
	if string(disk) != string(emb) {
		t.Fatal("embedded template differs from deploy/launchd/dev.pve-ci-supervisor.plist.tmpl")
	}
}
