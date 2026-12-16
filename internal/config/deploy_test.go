package config

import (
	"os"
	"os/exec"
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

// backup.sh 必须可重复执行：第二次运行要替换 state 镜像，不能套成 state/state.tmp。
func TestBackupScriptIsRepeatable(t *testing.T) {
	for _, bin := range []string{"sh", "sqlite3", "rsync"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not available", bin)
		}
	}
	state, dest := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(state, "config.json"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("sqlite3", filepath.Join(state, "ci.db"), "CREATE TABLE t(x);").CombinedOutput(); err != nil {
		t.Fatalf("sqlite3: %v %s", err, out)
	}
	script := filepath.Join("..", "..", "deploy", "lxc", "backup.sh")
	for i := 0; i < 2; i++ {
		if out, err := exec.Command("sh", script, state, dest).CombinedOutput(); err != nil {
			t.Fatalf("run %d: %v %s", i, err, out)
		}
	}
	if _, err := os.Stat(filepath.Join(dest, "state", "config.json")); err != nil {
		t.Fatalf("mirror payload missing: %v", err)
	}
	ents, err := os.ReadDir(filepath.Join(dest, "state"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if e.IsDir() {
			t.Fatalf("second run nested %q inside state/", e.Name())
		}
	}
}
