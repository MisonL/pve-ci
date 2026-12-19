package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// reap --execute 现在有代码级门禁（非交互 + PVE_CI_SCHEDULER_ROLE=scheduler）。
// 调度入口漏声明角色 → 每小时 reap 直接退 20，遗留的 9xx VM/ISO 再也没人回收，
// 而且只在 reap.log 里留一行错误。这里把「调度入口必须声明角色」钉死。
func TestSchedulerReapEntryPointsDeclareSchedulerRole(t *testing.T) {
	dir := filepath.Join("..", "..", "deploy", "scheduler")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	// 直接调用 reap --execute 的文件必须自带角色声明。
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		p := filepath.Join(dir, e.Name())
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		src := string(b)
		if strings.Contains(src, "reap --execute") && !strings.Contains(src, "PVE_CI_SCHEDULER_ROLE") {
			t.Errorf("%s 调用 reap --execute 但没有声明 PVE_CI_SCHEDULER_ROLE", e.Name())
		}
	}
	// 三个 reap 入口（脚本 / cron 示例 / launchd 模板）都要显式带上角色。
	for _, name := range []string{"reap.sh", "crontab.example", "dev.pve-ci-reap.plist.tmpl"} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), "PVE_CI_SCHEDULER_ROLE") {
			t.Errorf("%s 缺少 PVE_CI_SCHEDULER_ROLE 声明", name)
		}
	}
}
