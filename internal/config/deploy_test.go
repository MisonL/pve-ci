package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// LXC 单元/脚本的关键指令必须存在（防部署文档与实现漂移）。
func TestLXCUnitsContract(t *testing.T) {
	musts := map[string][]string{
		"pve-ci.service": {
			"User=pve-ci", "StateDirectory=pve-ci", "StateDirectoryMode=0700",
			"Environment=PVE_CI_STATE_DIR=/var/lib/pve-ci", "Restart=on-failure",
			"RestartSec=10", "TimeoutStopSec=600", "NoNewPrivileges=yes",
			"ProtectSystem=strict", "ProtectHome=yes", "PrivateTmp=yes",
			"ReadWritePaths=/var/lib/pve-ci",
		},
		"pve-ci-backup.service": {"ExecStart=/usr/local/lib/pve-ci/backup.sh", "OnFailure=pve-ci-alert@backup.service"},
		"pve-ci-backup.timer":   {"Persistent=true"},
	}
	for name, needles := range musts {
		p := filepath.Join("..", "..", "deploy", "lxc", name)
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, n := range needles {
			if !strings.Contains(string(b), n) {
				t.Errorf("%s missing %q", name, n)
			}
		}
	}
	backup, err := os.ReadFile(filepath.Join("..", "..", "deploy", "lxc", "backup.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"umask 077", ".backup", "integrity_check", "rsync -a", "age -r"} {
		if !strings.Contains(string(backup), n) {
			t.Errorf("backup.sh missing %q", n)
		}
	}
}
