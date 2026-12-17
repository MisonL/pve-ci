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

// OnFailure= 属于 [Unit] 段：写在 [Service] 下 systemd 会忽略并在 journal 里警告，
// 「备份失败告警」整条失效（真机 journal 实测）。守护它必须落在 [Unit] 段内。
func TestBackupOnFailureIsInUnitSection(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "deploy", "lxc", "pve-ci-backup.service"))
	if err != nil {
		t.Fatal(err)
	}
	unit := string(b)
	unitIdx := strings.Index(unit, "[Unit]")
	svcIdx := strings.Index(unit, "[Service]")
	if unitIdx < 0 || svcIdx < 0 {
		t.Fatalf("pve-ci-backup.service missing sections: %q", unit)
	}
	failIdx := strings.Index(unit, "OnFailure=")
	if failIdx < 0 {
		t.Fatal("OnFailure missing")
	}
	if !(failIdx > unitIdx && failIdx < svcIdx) {
		t.Fatalf("OnFailure= must be in [Unit] section (systemd ignores it in [Service]); file:\n%s", unit)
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
	if _, err := os.Stat(filepath.Join(dest, "state.old")); !os.IsNotExist(err) {
		t.Fatalf("state.old must be cleaned up after a successful swap: %v", err)
	}
}

// age 分支落地加密备份后不能留明文 state 镜像（包括切到 age 之前的旧镜像）。
func TestBackupScriptAgeRemovesPlaintextState(t *testing.T) {
	for _, bin := range []string{"sh", "sqlite3", "rsync"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not available", bin)
		}
	}
	state, dest, binDir := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(state, "config.json"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("sqlite3", filepath.Join(state, "ci.db"), "CREATE TABLE t(x);").CombinedOutput(); err != nil {
		t.Fatalf("sqlite3: %v %s", err, out)
	}
	// 切到 age 之前留下的明文镜像（包括 swap 中途崩溃遗留的 state.old）。
	for _, d := range []string{"state", "state.old"} {
		if err := os.MkdirAll(filepath.Join(dest, d), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dest, d, "old.txt"), []byte("old\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// 假 age：把 stdin 原样写到 -o 指定的文件。
	shim := "#!/bin/sh\nout=\"\"\nwhile [ $# -gt 0 ]; do\n  case \"$1\" in -o) out=\"$2\"; shift 2;; -r) shift 2;; *) shift;; esac\ndone\ncat > \"$out\"\n"
	if err := os.WriteFile(filepath.Join(binDir, "age"), []byte(shim), 0o700); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join("..", "..", "deploy", "lxc", "backup.sh")
	cmd := exec.Command("sh", script, state, dest)
	cmd.Env = append(os.Environ(), "PVE_CI_BACKUP_AGE_RECIPIENT=age1test", "PATH="+binDir+":"+os.Getenv("PATH"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("backup age: %v %s", err, out)
	}
	for _, d := range []string{"state", "state.old"} {
		if _, err := os.Stat(filepath.Join(dest, d)); !os.IsNotExist(err) {
			t.Fatalf("plaintext %s mirror must be removed in age mode: %v", d, err)
		}
	}
	ents, err := os.ReadDir(dest)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".tar.gz.age") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no age archive produced: %v", ents)
	}
}

// age 模式下 tar 失败不能被 age 的退出码盖掉：必须报错，且保留明文镜像和数据库副本。
func TestBackupScriptAgeFailsWhenTarFails(t *testing.T) {
	for _, bin := range []string{"sh", "sqlite3", "rsync"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not available", bin)
		}
	}
	state, dest, binDir := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(state, "config.json"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("sqlite3", filepath.Join(state, "ci.db"), "CREATE TABLE t(x);").CombinedOutput(); err != nil {
		t.Fatalf("sqlite3: %v %s", err, out)
	}
	if err := os.MkdirAll(filepath.Join(dest, "state"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dest, "state", "old.txt"), []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	shimAge := "#!/bin/sh\nout=\"\"\nwhile [ $# -gt 0 ]; do\n  case \"$1\" in -o) out=\"$2\"; shift 2;; -r) shift 2;; *) shift;; esac\ndone\ncat > \"$out\"\n"
	shimTar := "#!/bin/sh\nexit 2\n"
	if err := os.WriteFile(filepath.Join(binDir, "age"), []byte(shimAge), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "tar"), []byte(shimTar), 0o700); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join("..", "..", "deploy", "lxc", "backup.sh")
	cmd := exec.Command("sh", script, state, dest)
	cmd.Env = append(os.Environ(), "PVE_CI_BACKUP_AGE_RECIPIENT=age1test", "PATH="+binDir+":"+os.Getenv("PATH"))
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("tar failure must fail the backup, output: %s", out)
	}
	if _, err := os.Stat(filepath.Join(dest, "state")); err != nil {
		t.Fatalf("plaintext mirror must survive a failed age backup: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dest, "state", "old.txt")); err != nil {
		t.Fatalf("mirror content lost: %v", err)
	}
}
