package config

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// LXC 单元/脚本的关键指令必须存在（防部署文档与实现漂移）。
func TestLXCUnitsContract(t *testing.T) {
	musts := map[string][]string{
		"pve-ci.service": {
			"User=pve-ci", "StateDirectory=pve-ci", "StateDirectoryMode=0700",
			"Environment=PVE_CI_STATE_DIR=/var/lib/pve-ci", "Restart=on-failure",
			"RestartSec=10", "TimeoutStopSec=660", "NoNewPrivileges=yes",
			"ProtectSystem=strict", "ProtectHome=yes", "PrivateTmp=yes",
			"ReadWritePaths=/var/lib/pve-ci", "OnFailure=pve-ci-alert@pve-ci.service",
			// P3-5：服务只需要出站 TCP/Unix 与状态目录写入。不给任何 capability（8165 不是
			// 特权端口），不给内核面/命名空间，进程表与文件系统视图按只读收敛。
			"CapabilityBoundingSet=", "RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX",
			"ProtectKernelTunables=yes", "ProtectKernelModules=yes", "ProtectControlGroups=yes",
			"RestrictNamespaces=yes", "RestrictRealtime=yes", "SystemCallArchitectures=native",
			"RestrictSUIDSGID=yes", "LockPersonality=yes", "UMask=0077",
		},
		"pve-ci-backup.service": {"ExecStart=/usr/local/lib/pve-ci/backup.sh",
			"OnFailure=pve-ci-alert@pve-ci-backup.service",
			// P3-5：备份只该碰状态目录与备份目录，其余按只读看。UMask=0077 保证落盘的
			// ci.db/state 副本不被同容器其他用户读到（备份里含 TLS 私钥与 HMAC 密钥）。
			// 状态目录必须在 ReadWritePaths 里：sqlite3 打开 WAL 库要把 -shm 映射成可写，
			// 只给读会把备份做成静默失败。
			"ProtectSystem=strict", "ProtectHome=yes", "NoNewPrivileges=yes", "PrivateTmp=yes",
			"UMask=0077", "ReadWritePaths=/var/lib/pve-ci /var/backups/pve-ci",
			"CapabilityBoundingSet=", "RestrictSUIDSGID=yes", "LockPersonality=yes"},
		"pve-ci-backup.timer":   {"Persistent=true"},
		"pve-ci-alert@.service": {"journalctl -u %i.service"},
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
	for _, n := range []string{"umask 077", ".backup", "integrity_check", "rsync -a", "age -r",
		"PVE_CI_BACKUP_RETAIN_DAYS", "sets/", "-mtime",
		// 链尾锚点与账本不是同一时点读取：备份必须排除它，否则恢复后账本判定锚点超前。
		"--exclude 'ledger.jsonl.head'"} {
		if !strings.Contains(string(backup), n) {
			t.Errorf("backup.sh missing %q", n)
		}
	}
}

// OnFailure= 属于 [Unit] 段：写在 [Service] 下 systemd 会忽略并在 journal 里警告，
// 「失败告警」整条失效（真机 journal 实测）。守护它必须落在 [Unit] 段内。
// 告警实例名用失败单元的真实名字（pve-ci / pve-ci-backup），
// 这样模板里的 journalctl -u %i.service 指向真实存在的单元。
func TestOnFailureIsInUnitSection(t *testing.T) {
	for _, name := range []string{"pve-ci-backup.service", "pve-ci.service"} {
		b, err := os.ReadFile(filepath.Join("..", "..", "deploy", "lxc", name))
		if err != nil {
			t.Fatal(err)
		}
		unit := string(b)
		unitIdx := strings.Index(unit, "[Unit]")
		svcIdx := strings.Index(unit, "[Service]")
		if unitIdx < 0 || svcIdx < 0 {
			t.Fatalf("%s missing sections: %q", name, unit)
		}
		failIdx := strings.Index(unit, "OnFailure=pve-ci-alert@")
		if failIdx < 0 {
			t.Fatalf("%s: OnFailure=pve-ci-alert@... missing", name)
		}
		if !(failIdx > unitIdx && failIdx < svcIdx) {
			t.Fatalf("%s: OnFailure= must be in [Unit] section (systemd ignores it in [Service]); file:\n%s", name, unit)
		}
	}
}

// backup.sh 必须可重复执行：每次生成独立备份集，DB 与 state 同一目录且不互相嵌套。
func TestBackupScriptIsRepeatable(t *testing.T) {
	requireBackupTools(t)
	state, dest := t.TempDir(), t.TempDir()
	seedState(t, state)
	script := filepath.Join("..", "..", "deploy", "lxc", "backup.sh")
	for i := 0; i < 2; i++ {
		if out, err := exec.Command("sh", script, state, dest).CombinedOutput(); err != nil {
			t.Fatalf("run %d: %v %s", i, err, out)
		}
	}
	sets := backupSets(t, dest)
	if len(sets) != 2 {
		t.Fatalf("want two backup sets, got %v", sets)
	}
	for _, set := range sets {
		if _, err := os.Stat(filepath.Join(set, "ci.db")); err != nil {
			t.Fatalf("set %s missing ci.db: %v", set, err)
		}
		if _, err := os.Stat(filepath.Join(set, "state", "config.json")); err != nil {
			t.Fatalf("set %s missing state payload: %v", set, err)
		}
		ents, err := os.ReadDir(filepath.Join(set, "state"))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range ents {
			if e.IsDir() {
				t.Fatalf("state/ nested %q inside a backup set", e.Name())
			}
		}
		// 同一备份集内 DB 与 state 必须共存（恢复不允许拿旧 DB 配新 state）。
		if _, err := os.Stat(filepath.Join(set, "state")); err != nil {
			t.Fatalf("set %s has no state: %v", set, err)
		}
		// P3-11：指纹记录必须写进备份集，且等于 sha256(reap-hmac.key) 的 64 位 hex。
		fp, err := os.ReadFile(filepath.Join(set, "hmacFingerprint"))
		if err != nil {
			t.Fatalf("set %s missing hmacFingerprint: %v", set, err)
		}
		sum := sha256.Sum256([]byte(strings.Repeat("k", 32)))
		if got := strings.TrimSpace(string(fp)); got != hex.EncodeToString(sum[:]) {
			t.Fatalf("set %s hmacFingerprint = %q, want %x", set, got, sum)
		}
	}
}

// 超过保留天数的备份集在新备份成功后清理，最新备份集保留。
func TestBackupRetentionPrunesOldSets(t *testing.T) {
	requireBackupTools(t)
	state, dest := t.TempDir(), t.TempDir()
	seedState(t, state)
	old := filepath.Join(dest, "sets", "20200101T000000Z")
	if err := os.MkdirAll(old, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(old, "ci.db"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().Add(-40 * 24 * time.Hour)
	if err := os.Chtimes(old, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join("..", "..", "deploy", "lxc", "backup.sh")
	if out, err := exec.Command("sh", script, state, dest).CombinedOutput(); err != nil {
		t.Fatalf("backup: %v %s", err, out)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("expired backup set must be pruned: %v", err)
	}
	if sets := backupSets(t, dest); len(sets) != 1 {
		t.Fatalf("want only the fresh set, got %v", sets)
	}
}

// age 收件人已配置但 age 不可用：必须失败，绝不静默退回明文备份。
func TestBackupAgeMissingBinaryFails(t *testing.T) {
	requireBackupTools(t)
	if _, err := exec.LookPath("age"); err == nil {
		t.Skip("age installed; missing-binary case not reproducible here")
	}
	state, dest := t.TempDir(), t.TempDir()
	seedState(t, state)
	script := filepath.Join("..", "..", "deploy", "lxc", "backup.sh")
	cmd := exec.Command("sh", script, state, dest)
	cmd.Env = append(os.Environ(), "PVE_CI_BACKUP_AGE_RECIPIENT=age1test")
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("missing age must fail the backup, output: %s", out)
	}
	if sets := backupSets(t, dest); len(sets) != 0 {
		t.Fatalf("failed backup must not install a set: %v", sets)
	}
}

// 加密备份落地后，旧版本遗留的明文 state/state.old/ci-*.db 必须挪出顶层
// （进 legacy-<stamp>/，0700，随保留期清理），既不暴露为当前状态也不在首份新备份后丢失。
func TestBackupScriptAgeRemovesPlaintextState(t *testing.T) {
	requireBackupTools(t)
	state, dest, binDir := t.TempDir(), t.TempDir(), t.TempDir()
	seedState(t, state)
	for _, d := range []string{"state", "state.old"} {
		if err := os.MkdirAll(filepath.Join(dest, d), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dest, d, "old.txt"), []byte("old\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dest, "ci-20200101T000000Z.db"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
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
	for _, d := range []string{"state", "state.old", "ci-20200101T000000Z.db"} {
		if _, err := os.Stat(filepath.Join(dest, d)); !os.IsNotExist(err) {
			t.Fatalf("legacy plaintext %s must be moved out of top level: %v", d, err)
		}
	}
	topEnts, _ := os.ReadDir(dest)
	var haveSets, haveLegacy bool
	var legacyName string
	for _, e := range topEnts {
		switch {
		case e.Name() == "sets":
			haveSets = true
		case strings.HasPrefix(e.Name(), "legacy-"):
			haveLegacy, legacyName = true, e.Name()
		default:
			t.Fatalf("unexpected entry in dest: %s", e.Name())
		}
	}
	if !haveSets || !haveLegacy {
		t.Fatalf("want sets/ and legacy-* after first new-format backup: %v", topEnts)
	}
	fi, err := os.Stat(filepath.Join(dest, legacyName))
	if err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("legacy dir must be 0700: %v %v", fi, err)
	}
	for _, d := range []string{"state/old.txt", "state.old/old.txt", "ci-20200101T000000Z.db"} {
		if _, err := os.Stat(filepath.Join(dest, legacyName, d)); err != nil {
			t.Fatalf("legacy %s must be preserved under %s: %v", d, legacyName, err)
		}
	}
	// 第二轮备份不应再生成 legacy 目录（旧文件已挪走）。
	cmd2 := exec.Command("sh", script, state, dest)
	cmd2.Env = cmd.Env
	if out, err := cmd2.CombinedOutput(); err != nil {
		t.Fatalf("second backup: %v %s", err, out)
	}
	if ents2, _ := os.ReadDir(dest); len(ents2) != 2 {
		t.Fatalf("second backup must not create another legacy dir: %v", ents2)
	}
	sets := backupSets(t, dest)
	if len(sets) != 2 {
		t.Fatalf("want two age sets after second backup, got %v", sets)
	}
	ents, err := os.ReadDir(sets[0])
	if err != nil {
		t.Fatal(err)
	}
	var haveAge bool
	for _, e := range ents {
		switch e.Name() {
		case "backup.tar.gz.age":
			haveAge = true
		case "ci.db", "state":
			t.Fatalf("age set must not keep plaintext %s", e.Name())
		}
	}
	if !haveAge {
		t.Fatalf("no age archive produced: %v", ents)
	}
}

// 备份目标路径含单引号时，sqlite `.backup '<path>'` 的 SQL 单引号必须转义，否则备份直接失败。
func TestBackupScriptHandlesSingleQuoteInDest(t *testing.T) {
	requireBackupTools(t)
	state := t.TempDir()
	seedState(t, state)
	dest := filepath.Join(t.TempDir(), "it's a backup")
	if err := os.MkdirAll(dest, 0o700); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join("..", "..", "deploy", "lxc", "backup.sh")
	if out, err := exec.Command("sh", script, state, dest).CombinedOutput(); err != nil {
		t.Fatalf("backup with quoted dest path: %v %s", err, out)
	}
	sets := backupSets(t, dest)
	if len(sets) != 1 {
		t.Fatalf("want one backup set, got %v", sets)
	}
	if _, err := os.Stat(filepath.Join(sets[0], "ci.db")); err != nil {
		t.Fatalf("set missing ci.db: %v", err)
	}
}

func requireBackupTools(t *testing.T) {
	t.Helper()
	for _, bin := range []string{"sh", "sqlite3", "rsync"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not available", bin)
		}
	}
}

func seedState(t *testing.T, state string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(state, "config.json"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("sqlite3", filepath.Join(state, "ci.db"), "CREATE TABLE t(x);").CombinedOutput(); err != nil {
		t.Fatalf("sqlite3: %v %s", err, out)
	}
	// 真状态目录必有 reap-hmac.key（server migrate/启动时铸造）；备份集指纹记录靠它。
	if err := os.WriteFile(filepath.Join(state, "reap-hmac.key"), []byte(strings.Repeat("k", 32)), 0o600); err != nil {
		t.Fatal(err)
	}
}

// backupSets 列出一个有效的（非 .tmp）备份集目录。
func backupSets(t *testing.T, dest string) []string {
	t.Helper()
	ents, err := os.ReadDir(filepath.Join(dest, "sets"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".tmp-") {
			out = append(out, filepath.Join(dest, "sets", e.Name()))
		}
	}
	return out
}

// age 模式下 tar 失败不能被 age 的退出码盖掉：必须报错，且不动已有备份集。
func TestBackupScriptAgeFailsWhenTarFails(t *testing.T) {
	requireBackupTools(t)
	state, dest, binDir := t.TempDir(), t.TempDir(), t.TempDir()
	seedState(t, state)
	prev := filepath.Join(dest, "sets", "20200101T000000Z")
	if err := os.MkdirAll(filepath.Join(prev, "state"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(prev, "state", "old.txt"), []byte("old\n"), 0o600); err != nil {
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
	if _, err := os.Stat(filepath.Join(prev, "state", "old.txt")); err != nil {
		t.Fatalf("previous backup set must survive a failed backup: %v", err)
	}
	if sets := backupSets(t, dest); len(sets) != 1 {
		t.Fatalf("failed backup must not install a new set: %v", sets)
	}
}

// 崩溃循环必须真的走到 failed，OnFailure= 才有机会触发：默认 StartLimitIntervalSec=10s 配
// RestartSec=10 意味着每次重启都刚好落在窗口外，计数永远攒不满 5 次，单元停在
// activating (auto-restart)，告警整条静默（reviewer C P2）。钉住显式窗口与突发数。
func TestCrashLoopReachesFailedSoOnFailureFires(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "deploy", "lxc", "pve-ci.service"))
	if err != nil {
		t.Fatal(err)
	}
	unit := string(b)
	unitIdx := strings.Index(unit, "[Unit]")
	svcIdx := strings.Index(unit, "[Service]")
	if unitIdx < 0 || svcIdx < 0 {
		t.Fatalf("missing sections:\n%s", unit)
	}
	interval := unitValue(t, unit[unitIdx:svcIdx], "StartLimitIntervalSec")
	burst := unitValue(t, unit[unitIdx:svcIdx], "StartLimitBurst")
	restartSec := unitValue(t, unit[svcIdx:], "RestartSec")
	if interval <= restartSec*burst {
		t.Fatalf("start-limit window %ds <= burst(%d) x RestartSec(%ds): a crash loop never reaches failed, OnFailure never fires",
			interval, burst, restartSec)
	}
}

func unitValue(t *testing.T, section, key string) int {
	t.Helper()
	for _, line := range strings.Split(section, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, key+"=") {
			v := strings.TrimPrefix(line, key+"=")
			n, err := strconv.Atoi(strings.TrimSuffix(v, "s"))
			if err != nil {
				t.Fatalf("%s=%q not a plain number of seconds", key, v)
			}
			return n
		}
	}
	t.Fatalf("%s missing from section:\n%s", key, section)
	return 0
}

// 关停窗口要盖住两段：等 worker 收尾（一个 stopGrace）+ HTTP 关闭（又一个 stopGrace）。
// 少一段，systemd 会在收尾中途 SIGKILL：run 停在 running、VM 可能留着，账本只能等下一轮收敛。
func TestControllerStopTimeoutCoversBothShutdownWindows(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "deploy", "lxc", "pve-ci.service"))
	if err != nil {
		t.Fatal(err)
	}
	unit := string(b)
	svcIdx := strings.Index(unit, "[Service]")
	if svcIdx < 0 {
		t.Fatalf("missing [Service]:\n%s", unit)
	}
	grace := stopGraceDefaultSeconds(t)
	timeoutStop := unitValue(t, unit[svcIdx:], "TimeoutStopSec")
	if timeoutStop < 2*grace {
		t.Fatalf("TimeoutStopSec=%ds must cover worker drain (%ds) + HTTP shutdown (%ds) = %ds",
			timeoutStop, grace, grace, 2*grace)
	}
}

// 备份单元排在 controller 之后，但不能 Requires= 它：
// 在线 sqlite3 .backup 不要求 controller 在跑，硬依赖会把两者绑在一起
// （停 controller 连带停备份，或备份起不来时把 controller 拖住）。
func TestBackupUnitOrderingWithoutHardRequires(t *testing.T) {
	backup, err := os.ReadFile(filepath.Join("..", "..", "deploy", "lxc", "pve-ci-backup.service"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(backup), "After=pve-ci.service") {
		t.Errorf("pve-ci-backup.service missing After=pve-ci.service:\n%s", backup)
	}
	for _, name := range []string{"pve-ci.service", "pve-ci-backup.service", "pve-ci-alert@.service"} {
		b, err := os.ReadFile(filepath.Join("..", "..", "deploy", "lxc", name))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, line := range strings.Split(string(b), "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "Requires=") || strings.HasPrefix(line, "Requisite=") ||
				strings.HasPrefix(line, "BindsTo=") {
				t.Errorf("%s must not hard-require another unit (%q): After=/Wants= is enough here", name, line)
			}
		}
	}
}

// stopGraceDefaultSeconds 从 server_cmd.go 读 --stop-grace 的默认值，别在测试里手抄数字。
func stopGraceDefaultSeconds(t *testing.T) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "cmd", "pve-ci", "server_cmd.go"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`fs\.Duration\("stop-grace",\s*(\d+)\*(time\.Second|time\.Minute)`).FindStringSubmatch(string(b))
	if m == nil {
		t.Fatal("--stop-grace default not found in server_cmd.go")
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		t.Fatalf("--stop-grace default %q: %v", m[1], err)
	}
	if m[2] == "time.Minute" {
		n *= 60
	}
	return n
}

// .gitattributes 必须钉住这些文件的换行：Windows checkout 成 CRLF 时，
// Makefile 的 VERSION 字符集校验会失败，systemd 单元/模板也会带 \r。
func TestGitAttributesPinLFForVersionAndDeployFiles(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", ".gitattributes"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"VERSION text eol=lf",
		"*.service text eol=lf",
		"*.timer text eol=lf",
		"*.tmpl text eol=lf",
		"*.yml text eol=lf",
		"*.toml text eol=lf",
	} {
		if !strings.Contains(string(b), want) {
			t.Errorf(".gitattributes missing %q", want)
		}
	}
}

// P3-1：PVE_CI_BACKUP_RETAIN_DAYS 没校验就进 `find -mtime +N`。两个后果：
//   - 写错成 abc：算术展开报错，而此时新备份集**已经装好**，脚本以 1 退出 ——
//     systemd OnFailure 报警，运维看到「备份失败」，实际备份是好的，下轮清理又漏掉。
//   - 写 0 或负数：`-mtime +-1` 匹配一切，retention 会把整个 sets/ 删掉。
//
// 必须在动手前失败关闭。
func TestBackupRejectsBadRetainDays(t *testing.T) {
	requireBackupTools(t)
	state, dest := t.TempDir(), t.TempDir()
	seedState(t, state)
	keep := filepath.Join(dest, "sets", "20200101T000000Z")
	if err := os.MkdirAll(keep, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keep, "ci.db"), []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join("..", "..", "deploy", "lxc", "backup.sh")
	for _, bad := range []string{"abc", "0", "-5", "3.5", " ", "30d"} {
		cmd := exec.Command("sh", script, state, dest)
		cmd.Env = append(os.Environ(), "PVE_CI_BACKUP_RETAIN_DAYS="+bad)
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("RETAIN_DAYS=%q must be refused, got success: %s", bad, out)
		}
		if !strings.Contains(string(out), "PVE_CI_BACKUP_RETAIN_DAYS") {
			t.Fatalf("RETAIN_DAYS=%q: error must name the variable: %s", bad, out)
		}
		if _, err := os.Stat(filepath.Join(keep, "ci.db")); err != nil {
			t.Fatalf("RETAIN_DAYS=%q must not touch existing sets: %v", bad, err)
		}
	}
	// 只有预先放进去的那个旧集：被拒的这几次一轮写入都不能留下。
	if sets := backupSets(t, dest); len(sets) != 1 || sets[0] != keep {
		t.Fatalf("a refused run must not install a set: %v", sets)
	}
	// 合法值仍要放行
	cmd := exec.Command("sh", script, state, dest)
	cmd.Env = append(os.Environ(), "PVE_CI_BACKUP_RETAIN_DAYS=7")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("RETAIN_DAYS=7 rejected: %v %s", err, out)
	}
}

// P2-2 / P3-2：恢复演练脚本此前只存在于 install.md 的代码块里——两处各一份时，真机演练
// 跑的总是文档里那份旧的（一期评审就是这么撞上的），而且文档副本没被任何测试看过。
// 抽成文件后，这里固定它的安全属性。
func TestRestoreDrillScript(t *testing.T) {
	path := filepath.Join("..", "..", "deploy", "lxc", "restore-drill.sh")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("restore-drill.sh must live in the repo: %v", err)
	}
	script := string(b)
	if fi, serr := os.Stat(path); serr != nil || fi.Mode().Perm()&0o100 == 0 {
		t.Fatalf("restore-drill.sh must be executable, mode %v", fi.Mode())
	}
	if out, err := exec.Command("bash", "-n", path).CombinedOutput(); err != nil {
		t.Fatalf("bash -n: %v %s", err, out)
	}
	for _, want := range []string{
		"set -euo pipefail",
		// 解出来的是 TLS 私钥 / HMAC 密钥：默认 umask 022 会让它们 0644 落盘
		"umask 077",
		// 明文整包 tar 用完必须删
		`rm -f -- "$tmp/backup.tar.gz"`,
		// 711 是有意的：pve-ci 要能 traverse 进临时目录跑 migrate，700 会假失败
		`chmod 711 "$tmp"`,
		// 依赖与身份检查（缺 curl 时探针整段不可用；密钥权限不对等于没加密）
		"command -v curl",
		`$AGE_KEY must be mode 0600 and owned by root`,
		`READY_TIMEOUT must be a positive integer`,
		// 先验证再停服务、失败自动回滚
		"systemctl stop pve-ci.service",
		"failed-restore-",
		"PREV_DIR",
		// P3-11：备份集记录的 hmacFingerprint 与 migrate 输出对账，不一致直接中止
		"ORIG_SET",
		"hmacFingerprint mismatch",
		"sed -n 's/.*hmacFingerprint=\\([0-9a-f]\\{64\\}\\).*/\\1/p'",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("restore-drill.sh missing %q", want)
		}
	}
	if !strings.Contains(script, "if [ -f \"$SET/backup.tar.gz.age\" ]") {
		t.Error("restore-drill.sh must branch on encrypted vs plaintext sets")
	}
	// install.md 只留指针，不再复制正文（复制一份就会漂移一份）
	doc, err := os.ReadFile(filepath.Join("..", "..", "deploy", "lxc", "install.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(doc), "deploy/lxc/restore-drill.sh") {
		t.Error("install.md must point at deploy/lxc/restore-drill.sh")
	}
	if strings.Contains(string(doc), "SET=${1:?usage") {
		t.Error("install.md still embeds the restore script body")
	}
	// 文档里不该再塞回整段脚本：最长的代码块只可能是命令序列，不该是脚本正文。
	longest, inFence, n := 0, false, 0
	for _, line := range strings.Split(string(doc), "\n") {
		if strings.HasPrefix(line, "```") {
			if inFence {
				if n > longest {
					longest = n
				}
				n = 0
			}
			inFence = !inFence
			continue
		}
		if inFence {
			n++
		}
	}
	if longest > 25 {
		t.Errorf("install.md has a %d-line fenced block; the restore script belongs in deploy/lxc/restore-drill.sh", longest)
	}
}

// P1-B / P2-1：CI 测试网络拓扑此前只存在于生产宿主/网关 CT 上，repo 里没有资产——
// 重建环境要靠记忆重敲 nftables/dnsmasq/路由，且默认拒绝策略无法被审阅。
// 这里固定每份网络资产的安装位置与关键指令，并防止私有网段泄回公开仓库。
func TestNetworkAssetsContract(t *testing.T) {
	root := filepath.Join("..", "..", "deploy", "network")
	musts := map[string][]string{
		// PVE 宿主：无上行的隔离网桥
		"vmbr-ci.interfaces": {"auto vmbr-ci", "iface vmbr-ci inet manual", "bridge-ports none",
			"bridge-stp off", "bridge-fd 0"},
		// 网关 CT：默认拒绝转发，只放行控制器/PVE 宿主 → 测试网 + 回包；eth0 上 masquerade
		"gateway/nftables.conf": {"flush ruleset", "table inet filter", "policy drop",
			"ct state established,related accept",
			"ip saddr { 192.0.2.10, 192.0.2.251 } ip daddr 198.51.100.0/24 accept",
			"oifname \"eth0\" ip saddr 198.51.100.0/24 masquerade"},
		// 网关 CT：DHCP 只绑测试口（两个指令缺一不可，否则 DHCP 暴露到管理网）
		"gateway/dnsmasq-pve-ci.conf": {"interface=eth1", "bind-interfaces",
			"dhcp-range=198.51.100.100,198.51.100.200,255.255.255.0,12h",
			"dhcp-option=option:router,198.51.100.1", "dhcp-option=option:dns-server,198.51.100.1"},
		"gateway/99-pve-ci.conf": {"net.ipv4.ip_forward=1"},
		// 控制器 LXC：到测试网的静态路由，下一跳是网关 CT 管理口
		"lxc/pve-ci-route.service": {"Type=oneshot", "RemainAfterExit=yes",
			"ExecStart=/sbin/ip route replace 198.51.100.0/24 via 192.0.2.11", "WantedBy=multi-user.target"},
	}
	for name, needles := range musts {
		b, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatalf("deploy/network/%s: %v", name, err)
		}
		for _, n := range needles {
			if !strings.Contains(string(b), n) {
				t.Errorf("deploy/network/%s missing %q", name, n)
			}
		}
	}
	// install.md 必须指向这些资产（装错位置时 nftables/dnsmasq 静默不生效）
	doc, err := os.ReadFile(filepath.Join("..", "..", "deploy", "lxc", "install.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"deploy/network/vmbr-ci.interfaces", "deploy/network/gateway/nftables.conf",
		"deploy/network/gateway/dnsmasq-pve-ci.conf", "deploy/network/gateway/99-pve-ci.conf",
		"deploy/network/lxc/pve-ci-route.service"} {
		if !strings.Contains(string(doc), n) {
			t.Errorf("install.md does not reference %s", n)
		}
	}
	// 公开仓库不得带私有网段（审计脚本只扫已跟踪文件，这里对网络资产兜底）
	privateRE := regexp.MustCompile(`(^|[^0-9])(10|172\.(1[6-9]|2[0-9]|3[01])|192\.168)\.[0-9]+\.[0-9]+`)
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			t.Errorf("read %s: %v", path, rerr)
			return nil
		}
		if m := privateRE.FindString(string(b)); m != "" {
			t.Errorf("%s contains a private-range address %q; use RFC 5737 placeholders", path, m)
		}
		return nil
	})
}

// P3-4：selftest.sh 以前把包装器常量（TEMPLATE_VMID=899、ISO_STORAGE=hdd）抄死在用例里，
// VMID 参数读了没用；直接调 $HOST 也绕开了 sudoers 的 env_keep SSH_ORIGINAL_COMMAND——
// 而那是强制命令链的一环（sudo 默认 env_reset 会把它丢掉，wrapper 只报 missing verb）。
// 固定：常量从已安装 wrapper 现读、参数真的被使用、sudoers 路径有一条用例。
func TestPveHostSelftestUsesWrapperConstants(t *testing.T) {
	path := filepath.Join("..", "..", "deploy", "pve-host", "selftest.sh")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	selftest := string(b)
	if out, err := exec.Command("bash", "-n", path).CombinedOutput(); err != nil {
		t.Fatalf("bash -n selftest.sh: %v %s", err, out)
	}
	for _, want := range []string{
		"TEMPLATE_VMID=$(sed -n",
		"ISO_STORAGE=$(sed -n",
		"VMID=${1:-950}",
		`"$TEMPLATE_VMID"`,
		`"$ISO_STORAGE"`,
		`"$VMID"`,
		`runuser -u pve-ci -- env SSH_ORIGINAL_COMMAND=qm-list sudo -n "$HOST"`,
		"env_keep SSH_ORIGINAL_COMMAND",
	} {
		if !strings.Contains(selftest, want) {
			t.Errorf("selftest.sh missing %q", want)
		}
	}
	for _, bad := range []string{"$'899", "$'950", `"hdd:iso/`} {
		if strings.Contains(selftest, bad) {
			t.Errorf("selftest.sh still hardcodes %q instead of wrapper constants / $VMID", bad)
		}
	}
	// wrapper 的常量名仍然是 selftest 读取的名字（改名时这里先红）
	host, err := os.ReadFile(filepath.Join("..", "..", "deploy", "pve-host", "pve-ci-host"))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"TEMPLATE_VMID=", "ISO_STORAGE=", "MIRROR_ROOT="} {
		if !strings.Contains(string(host), "\n"+c) && !strings.HasPrefix(string(host), c) {
			t.Errorf("pve-ci-host no longer defines %s at line start (selftest parses it)", c)
		}
	}
}

// P3-8：模板构建脚本没有 runbook，占位地址散在 ps1 里、ISO 生成脚本只在 macOS 可用（hdiutil）
// 却没有任何说明。固定 README 存在并点名每处占位与平台限制，防止替换时漏改或换机器时踩空。
func TestTemplateBuildRunbook(t *testing.T) {
	root := filepath.Join("..", "..", "scripts")
	read := func(rel string) string {
		b, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("%s: %v", rel, err)
		}
		return string(b)
	}
	readme := read("guestbuild/README.md")
	for _, want := range []string{
		"203.0.113.20:7890", "192.0.2.254", "192.0.2.0/24", "CI_PASS",
		"hdiutil", "macOS", "qm template", "finalize.ps1", "pre-sysprep.ps1",
		"ci-answer.xml", "make-provision-iso.sh", "TEMPLATE_VMID", "wim", "index", "4",
	} {
		if !strings.Contains(strings.ToLower(readme), strings.ToLower(want)) {
			t.Errorf("scripts/guestbuild/README.md missing %q", want)
		}
	}
	// 占位值仍留在脚本里（runbook 描述的是真实存在的占位，不是凭空的）
	for rel, needle := range map[string]string{
		"guestbuild/wu.ps1":       "203.0.113.20:7890",
		"guestbuild/finalize.ps1": "192.0.2.254",
		"guestbuild/fw.ps1":       "192.0.2.0/24",
	} {
		if !strings.Contains(read(rel), needle) {
			t.Errorf("%s no longer contains its placeholder %q (update README too)", rel, needle)
		}
	}
	// hostbuild 的 ISO 脚本确实依赖 hdiutil（macOS-only 的前提）
	for _, rel := range []string{"hostbuild/make-ci-answer.sh", "hostbuild/make-provision-iso.sh"} {
		if !strings.Contains(read(rel), "hdiutil") {
			t.Errorf("%s no longer uses hdiutil; README's macOS-only note must be revisited", rel)
		}
	}
	// 根 README 的仓库结构表要能指到这里
	rootReadme := read("../README.md")
	if !strings.Contains(rootReadme, "scripts/guestbuild/README.md") {
		t.Error("README.md does not point at scripts/guestbuild/README.md")
	}
}
