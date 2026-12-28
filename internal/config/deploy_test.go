package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// activeLines 去掉整行注释（# / ; 开头）与行内 " #" 注释后按行返回指令文本。
// Round-4 注入实证：全文 strings.Contains 会被注释里的同名字串影子命中——把 dnsmasq 的
// no-resolv/interface 指令删掉、只留注释，契约测试仍绿。所有 musts 断言都以这里的结果为准。
func activeLines(b []byte) string {
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") || strings.HasPrefix(t, ";") {
			continue
		}
		if i := strings.Index(t, " #"); i >= 0 {
			t = strings.TrimSpace(t[:i])
		}
		if t != "" {
			out = append(out, t)
		}
	}
	return strings.Join(out, "\n")
}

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
			"CapabilityBoundingSet=",
			// R2-INF-12：整行等值断言——旧断言是子串，漏掉 AF_NETLINK 也会绿（Go 的 net 枚举网卡要用它）。
			"RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX AF_NETLINK",
			// 路由 unit 先于服务就绪（pve-ci-route.service 的 After= 顺序）
			"After=network-online.target pve-ci-route.service",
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
			"CapabilityBoundingSet=", "RestrictSUIDSGID=yes", "LockPersonality=yes",
			// R2-INF-5：oneshot 默认 90s 启动超时会在状态变大后掐断备份；显式给足 1h。
			"TimeoutStartSec=1h"},
		"pve-ci-backup.timer":   {"Persistent=true"},
		"pve-ci-alert@.service": {"journalctl -u %i.service"},
		// watch 是一期唯一的生产告警生产者：readyz 的 degraded 与「备份集还在不在长」
		// 原本都没人看。单元里不放任何凭据（/readyz 不需要认证），投递通道在 watch.env。
		"pve-ci-watch.service": {
			"Type=oneshot",
			"ExecStart=/usr/local/bin/pve-ci watch",
			"User=pve-ci", "Group=pve-ci",
			"Environment=PVE_CI_STATE_DIR=/var/lib/pve-ci",
			"EnvironmentFile=-/etc/pve-ci/watch.env",
			"OnFailure=pve-ci-alert@pve-ci-watch.service",
			"TimeoutStartSec=120",
			"NoNewPrivileges=yes", "PrivateTmp=yes", "ProtectSystem=strict", "ProtectHome=yes",
			"UMask=0077", "ReadWritePaths=/var/lib/pve-ci", "CapabilityBoundingSet=",
			"RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX AF_NETLINK",
			"RestrictSUIDSGID=yes", "LockPersonality=yes",
		},
		"pve-ci-watch.timer": {
			"OnUnitActiveSec=5min", "OnBootSec=2min", "Persistent=true", "RandomizedDelaySec=20s",
			"WantedBy=timers.target",
		},
		// v3 的夜间回归：一期没有内置调度器，所以这里给一份可直接装的 unit+timer+脚本，
		// 而不是只在文档里写一句「由外部 cron 触发」。
		"pve-ci-nightly.service": {
			"Type=oneshot",
			"ExecStart=/usr/local/lib/pve-ci/nightly.sh",
			"User=pve-ci", "Group=pve-ci",
			"EnvironmentFile=-/etc/pve-ci/nightly.env",
			"OnFailure=pve-ci-alert@pve-ci-nightly.service",
			"TimeoutStartSec=60m",
			"NoNewPrivileges=yes", "PrivateTmp=yes", "ProtectSystem=strict", "ProtectHome=yes",
		},
		"pve-ci-nightly.timer": {
			"OnCalendar=*-*-* 02:30:00", "Persistent=true", "RandomizedDelaySec=5min",
			"WantedBy=timers.target",
		},
	}
	// 健康巡检单元不得依赖 controller 起着（Wants/After 会把停掉的 controller 拉起来，
	// 与 pve-ci.service 的 stop 语义打架）：server 停了时它要报 server_unreachable，而不是救活它。
	for _, name := range []string{"pve-ci-watch.service", "pve-ci-backup.service", "pve-ci-nightly.service"} {
		b, err := os.ReadFile(filepath.Join("..", "..", "deploy", "lxc", name))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, line := range strings.Split(activeLines(b), "\n") {
			if strings.HasPrefix(line, "Wants=pve-ci.service") || strings.HasPrefix(line, "Requires=pve-ci.service") {
				t.Errorf("%s must not pull the controller up: %q", name, line)
			}
		}
	}
	for name, needles := range musts {
		p := filepath.Join("..", "..", "deploy", "lxc", name)
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		active := activeLines(b)
		for _, n := range needles {
			if !strings.Contains(active, n) {
				t.Errorf("%s missing %q", name, n)
			}
		}
	}
	// 巡检与夜间单元里都不许出现部署相关字面量。install.md §2 把 server 的 addr 绑成 LXC 自身地址
	// 而不是回环，单元若硬编码 127.0.0.1 就在标准安装上必然报 server_unreachable
	// （2026-12-25 升级 v0.1.0 时真踩过：readyz 正常，watch 永远连不上）。
	// 地址、CA、项目 id 一律来自 EnvironmentFile，改部署不用改单元。
	for _, unitName := range []string{"pve-ci-watch.service", "pve-ci-nightly.service"} {
		unit, err := os.ReadFile(filepath.Join("..", "..", "deploy", "lxc", unitName))
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(activeLines(unit), "\n") {
			if !strings.HasPrefix(line, "ExecStart=") {
				continue
			}
			for _, bad := range []string{"127.0.0.1", "://", "--server", "--cacert", "--project", "--token"} {
				if strings.Contains(line, bad) {
					t.Errorf("%s 的 ExecStart 含部署相关字面量 %q：%q（应交给 env 文件）", unitName, bad, line)
				}
			}
		}
	}
	// nightly.sh 只用 v3 公开动词，且必须把重复触发挡住：
	// 幂等键按提交生成、临时文件自己回收、不许出现 v1 的 --ci-file 与绕缓存的 --force。
	nightly, err := os.ReadFile(filepath.Join("..", "..", "deploy", "lxc", "nightly.sh"))
	if err != nil {
		t.Fatal(err)
	}
	nb := string(nightly)
	for _, n := range []string{
		"set -euo pipefail", "mktemp", "trap cleanup EXIT",
		"snapshot upload", "config list", "run submit", "run wait", "--idempotency-key",
		`--exclude .git`, "PVE_CI_NIGHTLY_PROJECT", "PVE_CI_TOKEN",
	} {
		if !strings.Contains(nb, n) {
			t.Errorf("nightly.sh missing %q", n)
		}
	}
	// 禁则只看可执行行（activeLines 会剥掉整行与行尾注释）：脚本里的解释性注释本来就该写
	// 「别用 --force 绕缓存」这种话，拿全文匹配会让守卫把说明当成行为，改不动文档。
	nightlyCode := activeLines(nightly)
	for _, bad := range []string{"--ci-file", "--force", "qm ", "pvesh", "ssh "} {
		if strings.Contains(nightlyCode, bad) {
			t.Errorf("nightly.sh must not use %q（v1 流程或绕过 CLI 直连宿主）", bad)
		}
	}
	backup, err := os.ReadFile(filepath.Join("..", "..", "deploy", "lxc", "backup.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"umask 077", ".backup", "integrity_check", "rsync -a", "age -r",
		"PVE_CI_BACKUP_RETAIN_DAYS", "sets/", "-mtime",
		// 链尾锚点与账本不是同一时点读取：备份必须排除它，否则恢复后账本判定锚点超前。
		"--exclude 'ledger.jsonl.head'",
		// R2-INF-5：可重建的大临时产物不进备份集（崩溃残留由 Reconcile 扫）。
		"--exclude 'staging-*' --exclude 'ci-*.iso'",
		// R2-INF-9：被 SIGKILL/掉电打断留下的 .tmp-*（含明文密钥）兜底回收。
		"-name '.tmp-*' -mtime +1"} {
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
	for _, name := range []string{"pve-ci-backup.service", "pve-ci.service", "pve-ci-watch.service", "pve-ci-nightly.service"} {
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
// Round-4：此前在装了 age 的机器上整条 skip（本机/部分 CI 实测跳了），安全守护等于没运行。
// 改为构造一个不含 age 的隔离 PATH，让「缺 age」在哪儿都能真跑。
func TestBackupAgeMissingBinaryFails(t *testing.T) {
	requireBackupTools(t)
	binDir := pathWithout(t, "age")
	if _, err := os.Lstat(filepath.Join(binDir, "age")); err == nil {
		t.Fatal("isolated PATH unexpectedly contains age")
	}
	state, dest := t.TempDir(), t.TempDir()
	seedState(t, state)
	script := filepath.Join("..", "..", "deploy", "lxc", "backup.sh")
	cmd := exec.Command("sh", script, state, dest)
	cmd.Env = append(os.Environ(), "PVE_CI_BACKUP_AGE_RECIPIENT=age1test", "PATH="+binDir)
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("missing age must fail the backup, output: %s", out)
	}
	if sets := backupSets(t, dest); len(sets) != 0 {
		t.Fatalf("failed backup must not install a set: %v", sets)
	}
}

// pathWithout 把当前 PATH 各目录里的可执行文件逐个软链进一个临时目录，唯独跳过 name。
func pathWithout(t *testing.T, name string) string {
	t.Helper()
	dir := t.TempDir()
	seen := map[string]bool{}
	for _, d := range filepath.SplitList(os.Getenv("PATH")) {
		ents, err := os.ReadDir(d)
		if err != nil {
			continue
		}
		for _, e := range ents {
			if e.Name() == name || seen[e.Name()] {
				continue
			}
			src := filepath.Join(d, e.Name())
			fi, serr := os.Stat(src)
			if serr != nil || fi.IsDir() || fi.Mode().Perm()&0o111 == 0 {
				continue
			}
			if werr := os.Symlink(src, filepath.Join(dir, e.Name())); werr != nil {
				continue
			}
			seen[e.Name()] = true
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "sh")); err != nil {
		t.Fatalf("pathWithout(%q): isolated PATH has no sh: %v", name, err)
	}
	return dir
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
		"deploy/network/** text eol=lf",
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
		// Round-4：最小化 Debian 模板没有 sudo，演练会在 migrate 校验一步报成 "migrate check failed"。
		"for bin in sqlite3 rsync sudo; do",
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
		// PVE 宿主：无上行的隔离网桥。Round-4：宿主在 vmbr-ci 上关 IPv6——网桥默认生成
		// IPv6 link-local 地址，测试 VM 与宿主同桥同 L2，可绕过网关隔离直连宿主 sshd/pveproxy。
		"vmbr-ci.interfaces": {"auto vmbr-ci", "iface vmbr-ci inet manual", "bridge-ports none",
			"bridge-stp off", "bridge-fd 0",
			"post-up sysctl -q -w net.ipv6.conf.vmbr-ci.disable_ipv6=1"},
		// 网关 CT：forward 默认拒绝，只放行控制器/PVE 宿主 → 测试网（限入口 eth0/出口 eth1）+ 回包；
		// eth0 上 masquerade。R2-INF-4：input 同样默认拒绝，管理侧 eth0 整面放行；Round-4：测试口 eth1
		// 只放 DHCP（IPv4 广播）、DNS 与 ICMP echo-request，且 DNS/ICMP 限目标 198.51.100.1。
		"gateway/nftables.conf": {"flush ruleset", "table inet filter",
			"ct state established,related accept",
			"iifname \"eth0\" oifname \"eth1\" ip saddr { 192.0.2.10, 192.0.2.251 } ip daddr 198.51.100.0/24 accept",
			"oifname \"eth0\" ip saddr 198.51.100.0/24 masquerade",
			"iifname \"lo\" accept", "iifname \"eth0\" accept",
			"iifname \"eth1\" meta nfproto ipv4 udp dport 67 accept",
			"iifname \"eth1\" ip daddr 198.51.100.1 udp dport 53 accept",
			"iifname \"eth1\" ip daddr 198.51.100.1 tcp dport 53 accept",
			"iifname \"eth1\" ip daddr 198.51.100.1 icmp type echo-request accept"},
		// 网关 CT：DHCP 只绑测试口（两个指令缺一不可，否则 DHCP 暴露到管理网）；
		// R2-INF-1：no-resolv——DNS 是网关本机进程，不关上游就会把查询转发到管理网，绕过 forward drop；
		// Round-4：no-hosts——不把网关 /etc/hosts 里的管理侧主机名解析给测试网。
		"gateway/dnsmasq-pve-ci.conf": {"interface=eth1", "bind-interfaces", "no-resolv", "no-hosts",
			"dhcp-range=198.51.100.100,198.51.100.200,255.255.255.0,12h",
			"dhcp-option=option:router,198.51.100.1", "dhcp-option=option:dns-server,198.51.100.1"},
		// Round-4：eth1 上关闭 IPv6 并显式关 IPv6 转发，不把 IPv6 面留给未来规则兜底。
		"gateway/99-pve-ci.conf": {"net.ipv4.ip_forward=1",
			"net.ipv6.conf.eth1.disable_ipv6=1", "net.ipv6.conf.all.forwarding=0"},
		// 控制器 LXC：到测试网的静态路由，下一跳是网关 CT 管理口
		"lxc/pve-ci-route.service": {"Type=oneshot", "RemainAfterExit=yes",
			"ExecStart=/sbin/ip route replace 198.51.100.0/24 via 192.0.2.11", "WantedBy=multi-user.target",
			"ExecStop=-/sbin/ip route del 198.51.100.0/24 via 192.0.2.11"},
		// R2-INF-2：PVE 宿主侧同样要路由（exposure-probe 的正向对照前提；此前只在生产机上有）。
		"host/pve-ci-route.service": {"Type=oneshot", "RemainAfterExit=yes",
			"ExecStart=/usr/sbin/ip route replace 198.51.100.0/24 via 192.0.2.11",
			"ExecStop=-/usr/sbin/ip route del 198.51.100.0/24 via 192.0.2.11",
			"WantedBy=multi-user.target"},
	}
	nftRaw, err := os.ReadFile(filepath.Join(root, "gateway", "nftables.conf"))
	if err != nil {
		t.Fatal(err)
	}
	nft := activeLines(nftRaw)
	// 两处必须各有 policy drop：forward 与 input（缺一处就等于那份默认拒绝不存在）
	if n := strings.Count(nft, "policy drop"); n != 2 {
		t.Errorf("nftables.conf must have exactly 2 policy drop chains (forward+input), found %d", n)
	}
	// Round-4：musts 只证明子串存在，挡不住注释影子或「新增放行规则」（注入只加 "eth1 tcp dport 22 accept"
	// 仍绿）。对 input/forward 做整链精确规则集断言：多一条、少一条、改一条都红。
	chains := parseNFTChains(nft)
	wantInput := []string{
		"type filter hook input priority 0; policy drop;",
		`iifname "lo" accept`,
		"ct state established,related accept",
		`iifname "eth0" accept`,
		`iifname "eth1" meta nfproto ipv4 udp dport 67 accept`,
		`iifname "eth1" ip daddr 198.51.100.1 udp dport 53 accept`,
		`iifname "eth1" ip daddr 198.51.100.1 tcp dport 53 accept`,
		`iifname "eth1" ip daddr 198.51.100.1 icmp type echo-request accept`,
	}
	wantForward := []string{
		"type filter hook forward priority 0; policy drop;",
		"ct state established,related accept",
		`iifname "eth0" oifname "eth1" ip saddr { 192.0.2.10, 192.0.2.251 } ip daddr 198.51.100.0/24 accept`,
	}
	if got := chains["input"]; !reflect.DeepEqual(got, wantInput) {
		t.Errorf("nftables.conf input chain drifted:\n got %q\nwant %q", got, wantInput)
	}
	if got := chains["forward"]; !reflect.DeepEqual(got, wantForward) {
		t.Errorf("nftables.conf forward chain drifted:\n got %q\nwant %q", got, wantForward)
	}
	for name, needles := range musts {
		b, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatalf("deploy/network/%s: %v", name, err)
		}
		active := activeLines(b)
		for _, n := range needles {
			if !strings.Contains(active, n) {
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
		"deploy/network/lxc/pve-ci-route.service", "deploy/network/host/pve-ci-route.service",
		"deploy/pve-host/README.md"} {
		if !strings.Contains(string(doc), n) {
			t.Errorf("install.md does not reference %s", n)
		}
	}
	// 公开仓库不得带私有网段（审计脚本只扫已跟踪文件，这里对全仓库兜底：Round-4 实测原正则漏
	// 3 段/通配/CIDR/IPv6 ULA/link-local，且只扫 deploy/scripts/examples、吞 WalkDir 错误）。
	// 重名测试夹具在 scripts/audit-allowlist.txt 里豁免，与 CI 审计脚本同口径。
	privateREs := privateRangeREs()
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	skipDirs := map[string]bool{".git": true, "dist": true, "node_modules": true, ".superpowers": true}
	allow := map[string]bool{}
	if b, aerr := os.ReadFile(filepath.Join(repoRoot, "scripts", "audit-allowlist.txt")); aerr == nil {
		for _, l := range strings.Split(string(b), "\n") {
			l = strings.TrimSpace(l)
			if l != "" && !strings.HasPrefix(l, "#") {
				allow[l] = true
			}
		}
	}
	scanned := 0
	walkErr := filepath.WalkDir(repoRoot, func(path string, d os.DirEntry, werr error) error {
		if werr != nil {
			t.Errorf("walk %s: %v", path, werr)
			return nil
		}
		if d.IsDir() {
			if skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		rel, rerr := filepath.Rel(repoRoot, path)
		if rerr != nil {
			t.Errorf("rel %s: %v", path, rerr)
			return nil
		}
		rel = filepath.ToSlash(rel)
		if allow[rel] || rel == "scripts/audit-generic.sh" || rel == "scripts/audit-allowlist.txt" {
			return nil
		}
		// 构建产物（仓库根可能留有 20MB 的 pve-ci 二进制）：只扫文本资产，跳过 >1MiB 的文件。
		if info, ierr := d.Info(); ierr == nil && info.Size() > 1<<20 {
			return nil
		}
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			t.Errorf("read %s: %v", path, rerr)
			return nil
		}
		scanned++
		for _, re := range privateREs {
			if m := re.FindString(string(b)); m != "" {
				t.Errorf("%s contains a private-range address %q; use RFC 5737 placeholders", rel, strings.TrimSpace(m))
				break
			}
		}
		return nil
	})
	if walkErr != nil {
		t.Fatalf("walk repo: %v", walkErr)
	}
	if scanned == 0 {
		t.Fatal("private-range scan walked 0 files")
	}
}

// privateRangeREs 是仓库兜底的私有网段正则：各段必须是合法 octet 且有结束边界，
// 否则 Windows 版本号（如 10.0.26300）这类 3 段数字串会被误判成内网地址。
func privateRangeREs() []*regexp.Regexp {
	oct := `(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])`
	ow := `(` + oct + `|\*)`
	priv := `(10|172\.(1[6-9]|2[0-9]|3[01])|192\.168)`
	end := `([^0-9*]|$)`
	return []*regexp.Regexp{
		regexp.MustCompile(`(^|[^0-9.])` + priv + `\.` + ow + `\.` + ow + end),
		regexp.MustCompile(`(^|[^0-9.])0+` + priv + `\.` + ow + `\.` + ow + end),
		regexp.MustCompile(`(^|[^0-9.])172\.(1[6-9]|2[0-9]|3[01])\.` + ow + end),
		regexp.MustCompile(`(^|[^0-9.])192\.168\.` + ow + end),
		regexp.MustCompile(`(^|[^0-9.])(172\.(1[6-9]|2[0-9]|3[01])/(1[2-9]|2[0-9]|3[0-2])|192\.168/(1[6-9]|2[0-9]|3[0-2]))([^0-9]|$)`),
		regexp.MustCompile(`(^|[^0-9.])100\.(6[4-9]|[7-9][0-9]|1[01][0-9]|12[0-7])\.` + ow + `\.` + ow + end),
		regexp.MustCompile(`(?i)(^|[^0-9a-f:])(fc|fd)[0-9a-f]{2}:[0-9a-f:]+`),
		regexp.MustCompile(`(?i)(^|[^0-9a-f:])fe80:[0-9a-f:]+`),
	}
}

func TestPrivateRangeREsRespectOctetBoundaries(t *testing.T) {
	res := privateRangeREs()
	for _, benign := range []string{"hello-win ok: 10.0.26300 arch=amd64", "10.0.26300", "192.168.30000", "172.16.844"} {
		for _, re := range res {
			if m := re.FindString(benign); m != "" {
				t.Errorf("%q falsely matched private range %q", benign, m)
			}
		}
	}
	// 测试夹具运行时拼接：仓库审计/本扫描不允许源码里出现内网地址字面量。
	for _, want := range []string{"10." + "0.0.1", "10." + "1.2", "172.20." + "0.1", "192.168." + "1.1",
		"10." + "*.1.2", "100.64." + "0.1", "fd" + "00::1", "fe80" + "::1"} {
		matched := false
		for _, re := range res {
			if re.FindString(want) != "" {
				matched = true
				break
			}
		}
		if !matched {
			t.Errorf("%q was not detected as a private range", want)
		}
	}
}

// parseNFTChains 把 nftables.conf 的非注释行按 chain 名分组（每行已 TrimSpace）；
// 只给契约测试做整链精确比对用。
func parseNFTChains(active string) map[string][]string {
	chains := map[string][]string{}
	cur := ""
	for _, line := range strings.Split(active, "\n") {
		s := strings.TrimSpace(line)
		if strings.HasPrefix(s, "chain ") && strings.HasSuffix(s, "{") {
			cur = strings.Fields(s)[1]
			chains[cur] = []string{}
			continue
		}
		if s == "}" {
			cur = ""
			continue
		}
		if cur == "" || s == "" {
			continue
		}
		chains[cur] = append(chains[cur], s)
	}
	return chains
}

// P3-4：selftest.sh 以前把包装器常量（TEMPLATE_VMID=899、ISO_STORAGE=hdd）抄死在用例里，
// VMID 参数读了没用；直接调 $HOST 也绕开了 sudoers 的 env_keep SSH_ORIGINAL_COMMAND——
// 而那是强制命令链的一环（sudo 默认 env_reset 会把它丢掉，wrapper 只报 missing verb）。
// 固定：常量从已安装 wrapper 现读、参数真的被使用、sudoers 路径有一条用例。
// wrapperRunsBlind 报告这一行是否存在「把 wrapper（"$HOST"）放在执行位上、却没给它供给
// stdin」的简单命令。wrapper 对非成帧动词会读满一段 stdin（pve-ci-host 里的
// `head -c 1048577`），调用方不给 `</dev/null` 也不接管道时，它会在无人写入的 stdin 上挂着。
// 判法：整行注释不算；先把行按引号**外**的简单命令分隔符（`;`、`|`、`||`、`&&`、单独的 `&`、
// `(`、`)`、`{`、`}`）切段——引号内的括号不算分隔，所以 `echo "… (sudo -n $HOST …)"` 这类提示文本
// 不会被切开（整段带引号的串是一个词，首词是 `echo`）；再逐段丢掉头部的控制字（if/then/…）、
// 前缀命令（sudo/runuser/env/timeout/command/…）及其选项、`NAME=value` 赋值——剩下的第一个词是
// wrapper（`"$HOST"`、`$HOST`、`${HOST}`，或安装路径 `…/pve-ci-host`）才算执行；该段若来自管道
// （前一段以单个 `|` 结尾）或段内有 `<` 重定向，就算 stdin 已供给。
// 这样 `sed -n '…' "$HOST"`（把 wrapper 当文件读来取常量）不会被误判成执行。
//
// 已知边界（都是有意接受的方向，动这里要同步改 TestWrapperStdinDetection 的表测）：
//   - 漏判：引号内的间接执行不解析，`bash -c '… "$HOST" …'`、`sh -c`、`eval` 都不判；脚本内容
//     在运行时生成再执行（`printf … > t.sh; bash t.sh`）同样不判。selftest 现在没有这类写法；
//     要加新用例就把命令直接写在脚本里，别写进 `-c` 串或先生成再跑。
//   - 漏判：`wrapperPrefixWords` 没列名的前缀命令（自定义函数名、`perl -e` 之类）不剥；带修饰的参数
//     展开（`${HOST#x}`、`${HOST%%/*}`）不认成 wrapper。
//   - 误红（保守方向，宁可多报）：函数级/循环级重定向（`check() { … "$HOST" …; } </dev/null`、
//     `for …; do … "$HOST"; done </dev/null`）里 `</dev/null` 落在别的段上，会被判成没供给；
//     跨行管道（上一行以 `|` 结尾）看不见，同样误红；`xargs -I{} "$HOST" {}` 因 `{`/`}` 是分隔符也会
//     被判红；表里列过的前缀命令后面跟**选项**时不区分语义，`command -v "$HOST"`（查路径，没执行）
//     会被读成执行——所以别用 `command -v` 探 wrapper，改用 `test -x <字面路径>`。
//     前两种（函数级/循环级重定向、跨行管道）靠把重定向写在同一行的同一命令上避开；`xargs -I{}`
//     这条避不开——`xargs -I{} "$HOST" {} </dev/null` 仍判红（12-28 实测），因为 `</dev/null` 会落到
//     切出来的另一段上，大括号本身也已被当成分隔符。
//   - 位置操作数只认数字形状（`5`、`0.5`、`30s`）：`timeout` 之后跟非数字参数（自定义变量名等）
//     仍会当命令词处理而漏判。
func wrapperRunsBlind(line string) bool {
	if t := strings.TrimSpace(line); t == "" || strings.HasPrefix(t, "#") {
		return false
	}
	for _, seg := range shellSegments(line) {
		if !commandIsWrapper(seg.toks) || seg.stdinFromPipe || hasStdinRedirect(seg.toks) {
			continue
		}
		return true
	}
	return false
}

var wrapperPrefixWords = map[string]bool{
	"if": true, "then": true, "else": true, "elif": true, "while": true, "until": true,
	"do": true, "for": true, "time": true, "!": true, "sudo": true, "runuser": true,
	"env": true, "timeout": true, "nohup": true, "command": true, "builtin": true,
	"exec": true, "setsid": true, "nice": true, "ionice": true, "stdbuf": true,
}

// shellSeg 是一行里的一段简单命令。
type shellSeg struct {
	toks          []string
	stdinFromPipe bool // 前一段以单个 `|` 结束，本段的 stdin 来自管道
}

// shellSegments 按引号外的命令分隔符切段，并把每段拆成词（词里保留原有引号）。
func shellSegments(line string) []shellSeg {
	var segs []shellSeg
	var cur []string
	var word strings.Builder
	pendingPipe := false
	flushWord := func() {
		if word.Len() > 0 {
			cur = append(cur, word.String())
			word.Reset()
		}
	}
	flushSeg := func() {
		flushWord()
		if len(cur) > 0 {
			segs = append(segs, shellSeg{toks: cur, stdinFromPipe: pendingPipe})
			cur = nil
		}
		pendingPipe = false
	}
	inDQ, inSQ := false, false
	braceDepth := 0 // >0 表示正在读 `${…}`，里面的 `{`/`}`/空格都属于同一个词
	for i := 0; i < len(line); i++ {
		c := line[i]
		if braceDepth > 0 {
			word.WriteByte(c)
			switch c {
			case '{':
				braceDepth++
			case '}':
				braceDepth--
			}
			continue
		}
		switch {
		case inSQ:
			if c == '\'' {
				inSQ = false
			}
			word.WriteByte(c)
		case inDQ:
			if c == '"' {
				inDQ = false
			}
			word.WriteByte(c)
		case c == '\'':
			inSQ = true
			word.WriteByte(c)
		case c == '"':
			inDQ = true
			word.WriteByte(c)
		case c == '\\' && i+1 < len(line):
			word.WriteByte(c)
			i++
			word.WriteByte(line[i])
		case c == '$' && i+1 < len(line) && line[i+1] == '{':
			// `${HOST}` 不带引号时也是一个词：`{`/`}` 是分隔符，但紧跟 `$` 的这层是变量名的一部分。
			word.WriteByte(c)
			i++
			word.WriteByte(line[i])
			braceDepth = 1
		case c == ' ' || c == '\t':
			flushWord()
		case c == ';' || c == '(' || c == '{' || c == ')' || c == '}':
			flushSeg()
		case c == '|':
			if i+1 < len(line) && line[i+1] == '|' { // `||` 是逻辑或，不是管道
				i++
				flushSeg()
			} else {
				flushSeg()
				pendingPipe = true
			}
		case c == '&':
			switch {
			case i+1 < len(line) && line[i+1] == '&': // `&&` 是逻辑与，算分隔符
				i++
				flushSeg()
			case word.Len() > 0 && (line[i-1] == '<' || line[i-1] == '>'):
				word.WriteByte(c) // `2>&1` / `<&3` 里的 dup 记号，不是分隔符
			default:
				flushSeg() // 单独的 `&`：后台执行，算分隔
			}
		default:
			word.WriteByte(c)
		}
	}
	flushSeg()
	return segs
}

// isWrapperToken 报告一个词是否指向 wrapper 本身，按实现认这几种：去引号后等于 `$HOST`、`${HOST}`、
// `$WRAPPER`、`$WRAPPER_PATH`、裸 `pve-ci-host`，或以 `/pve-ci-host` 结尾的安装路径。引号在切词时
// 保留原样，所以带引号的形态要各自去引号再比；不带引号的 `${HOST}` 靠 shellSegments 整词切出来。
// 带修饰的参数展开（`${HOST#x}`、`${HOST%%/*}`）不在表里，那是已记录的漏判。
func isWrapperToken(tk string) bool {
	t := strings.Trim(tk, `"'`)
	switch t {
	case "$HOST", "${HOST}", "$WRAPPER", "pve-ci-host", "$WRAPPER_PATH":
		return true
	}
	return strings.HasSuffix(t, "/pve-ci-host")
}

// commandIsWrapper 在一条简单命令的词序列里找首个真正的命令词，判断它是不是 wrapper。
func commandIsWrapper(toks []string) bool {
	skipOptArg := false
	for _, raw := range toks {
		tk := raw
		if strings.HasPrefix(tk, "!") { // `!` 是取反前缀，`!"$HOST" …` 同样在执行 wrapper
			tk = strings.TrimLeft(tk, "!")
			if tk == "" {
				continue
			}
		}
		switch {
		case skipOptArg: // 上一个词是需要取值的选项（-u pve-ci）
			skipOptArg = false
			continue
		case strings.Contains(tk, "=") && !strings.HasPrefix(strings.Trim(tk, `"'`), "$"):
			continue // NAME=value 赋值前缀——必须先于 wrapper 判定，否则 `HOST=…/pve-ci-host` 会被当成执行
		case isWrapperToken(tk):
			return true
		case isNumericOperand(tk):
			continue // `timeout 5`/`timeout 30s`/`timeout 0.5`、`nice -n 5` 这类前缀命令的位置操作数
		case strings.HasPrefix(tk, "-"):
			if tk == "--" {
				continue
			}
			skipOptArg = tk == "-u" || tk == "--user" || tk == "-g" || tk == "--group"
			continue
		case wrapperPrefixWords[tk]:
			continue
		}
		return false // 撞上别的命令词（sed/grep/echo/…）→ 不是执行 wrapper
	}
	return false
}

// isNumericOperand 报告一个词是不是前缀命令的位置操作数：整数、小数、以及带时间单位的时长，含复合
// 写法（`5`、`0.5`、`30s`、`1m30s`、`4.5`）。只认这些形状，`7z`、`2to3`、`0x1F` 这类以数字开头的
// 命令名不算操作数。
func isNumericOperand(tk string) bool {
	units := []string{"ns", "us", "ms", "s", "m", "h", "d"} // 长的在前，避免 `5ms` 被 `m` 截断
	i, seen := 0, false
	for i < len(tk) {
		j := i
		for j < len(tk) && tk[j] >= '0' && tk[j] <= '9' {
			j++
		}
		if j == i {
			return false // 这一段不以数字开头（单位后的杂字符、或整词无数字）
		}
		if j < len(tk) && (tk[j] == '.' || tk[j] == ',') { // 小数部分
			k := j + 1
			for k < len(tk) && tk[k] >= '0' && tk[k] <= '9' {
				k++
			}
			if k == j+1 {
				return false // `5.` 这种不算
			}
			j = k
		}
		seen = true
		i = j
		for _, u := range units {
			if strings.HasPrefix(tk[i:], u) {
				i += len(u)
				break
			}
		}
	}
	return seen
}

// hasStdinRedirect 报告段内是否有 `<` 重定向（含 `2<`、`<<EOF`），即 stdin 已被供给。
func hasStdinRedirect(toks []string) bool {
	for _, tk := range toks {
		s := strings.TrimLeft(tk, "0123456789")
		if strings.HasPrefix(s, "<") {
			return true
		}
	}
	return false
}

func TestWrapperStdinDetection(t *testing.T) {
	// 执行 wrapper 且没供给 stdin → 必须被点名。
	blind := []string{
		`probe() { SSH_ORIGINAL_COMMAND=qm-list "$HOST" >/dev/null 2>&1; }`,
		`if runuser -u pve-ci -- env SSH_ORIGINAL_COMMAND=qm-list sudo -n "$HOST" >/dev/null 2>&1; then`,
		`out=$(SSH_ORIGINAL_COMMAND=$verb "$HOST" 2>/dev/null)`,
		`sudo -u pve-ci SSH_ORIGINAL_COMMAND=qm-list $HOST >/dev/null 2>&1`,           // 不带引号也算执行
		`SSH_ORIGINAL_COMMAND=qm-list /usr/local/sbin/pve-ci-host >/dev/null 2>&1`,    // 字面安装路径
		`command SSH_ORIGINAL_COMMAND=qm-list "$HOST" >/dev/null 2>&1`,                // 前缀命令也要剥掉
		`SSH_ORIGINAL_COMMAND=qm-list ${HOST} >/dev/null 2>&1`,                        // 不带引号的 ${HOST} 也是一个词
		`SSH_ORIGINAL_COMMAND=qm-list timeout 5 "$HOST" >/dev/null 2>&1`,              // 前缀命令的位置操作数（秒数）要跳过
		`SSH_ORIGINAL_COMMAND=qm-list timeout 30s "$HOST" >/dev/null 2>&1`,            // 带单位后缀的时长同样是操作数
		`SSH_ORIGINAL_COMMAND=qm-list timeout 0.5 "$HOST" >/dev/null 2>&1`,            // 小数秒
		`SSH_ORIGINAL_COMMAND=qm-list timeout 1m30s "$HOST" >/dev/null 2>&1`,          // 复合时长同样是操作数
		`SSH_ORIGINAL_COMMAND=qm-list timeout --foreground 5 "$HOST" >/dev/null 2>&1`, // 前缀命令的长选项也要剥
		`SSH_ORIGINAL_COMMAND=qm-list nice -n 5 "$HOST" >/dev/null 2>&1`,
		`SSH_ORIGINAL_COMMAND=qm-list stdbuf -oL "$HOST" >/dev/null 2>&1`,
		`!"$HOST" >/dev/null 2>&1`, // `!` 取反前缀也是执行
		`echo "probe failed: ssh exited $?, empty body"; SSH_ORIGINAL_COMMAND=qm-list "$HOST" >/dev/null 2>&1`, // 前一段是 echo，不影响后一段判定
		`"$HOST" >/dev/null 2>&1 | wc -l`, // wrapper 是生产者时确实没供给 stdin，判红是对的
		// 保守方向的误红，写在这里当边界钉住：重定向落在函数/循环上而不是同一行的同一命令。
		`command -v "$HOST" >/dev/null`, // command 在表里、`-v` 被当选项剥掉 → 把「查路径」读成「执行」
		`check() { SSH_ORIGINAL_COMMAND=qm-list "$HOST" >/dev/null 2>&1; } </dev/null`,
		`for v in qm-list; do SSH_ORIGINAL_COMMAND=$v "$HOST" >/dev/null 2>&1; done </dev/null`,
		// xargs 这条即使把重定向写在同一行也避不开：`{`/`}` 是分隔符，`</dev/null` 落在切出来的另一段。
		`xargs -I{} SSH_ORIGINAL_COMMAND=qm-list "$HOST" {} </dev/null`,
	}
	// stdin 已供给：管道、`</dev/null`。
	supplied := []string{
		`if runuser -u pve-ci -- env SSH_ORIGINAL_COMMAND=qm-list sudo -n "$HOST" >/dev/null 2>&1 </dev/null; then`,
		`run() { local verb=$1 input=$2; printf '%s' "$input" | SSH_ORIGINAL_COMMAND=$verb "$HOST" >/dev/null 2>&1; echo $?; }`,
		`python3 - <<'PY' | SSH_ORIGINAL_COMMAND=mirror-put "$HOST" >/dev/null 2>&1`,
	}
	// 这些都不算执行：注释、把 wrapper 当文件读、以及只提到变量名的提示文本。
	notExec := []string{
		`# 说明：SSH_ORIGINAL_COMMAND 与 "$HOST" 的组合`,
		`HOST=/usr/local/sbin/pve-ci-host`, // 赋值不是执行（字面路径规则必须先让位给赋值判定）
		`grep -c SSH_ORIGINAL_COMMAND "$HOST" >/dev/null`,
		`grep -q SSH_ORIGINAL_COMMAND "$HOST" && echo "verb 表已注入"`,
		`TEMPLATE_VMID=$(sed -n 's/^TEMPLATE_VMID=\([0-9][0-9]*\).*/\1/p' "$HOST" 2>/dev/null)`,
		`WRAPPER_MIRROR_ROOT=$(sed -n 's/^MIRROR_ROOT=\([^ #][^ ]*\).*/\1/p' "$HOST" 2>/dev/null)`,
		`echo "FAIL: sudoers env_keep SSH_ORIGINAL_COMMAND (sudo -n $HOST as pve-ci)"; fail=$((fail + 1))`,
		`  echo "selftest: cannot read TEMPLATE_VMID/ISO_STORAGE from $HOST (wrapper not installed?)" >&2`,
	}
	for _, l := range blind {
		if !wrapperRunsBlind(l) {
			t.Errorf("should be flagged as wrapper execution without stdin: %q", l)
		}
	}
	for _, l := range supplied {
		if wrapperRunsBlind(l) {
			t.Errorf("stdin is supplied, should not be flagged: %q", l)
		}
	}
	for _, l := range notExec {
		if wrapperRunsBlind(l) {
			t.Errorf("should NOT be flagged: %q", l)
		}
	}
	// 明确记录的漏判边界：引号内的间接执行不解析，所以这三条「把命令塞进 `-c`/eval 串」的写法
	// 现在不判——判据只覆盖脚本里直接写的调用。别把它读成安全：selftest 里要新增调用就直接写在
	// 脚本里（blind 组里那些形态都会红），这也是函数注释里列的第一条边界。
	for _, l := range []string{
		`bash -c 'SSH_ORIGINAL_COMMAND=qm-list "$HOST" >/dev/null 2>&1'`,
		`sh -c 'SSH_ORIGINAL_COMMAND=qm-list "$HOST" >/dev/null 2>&1'`,
		`eval 'SSH_ORIGINAL_COMMAND=qm-list "$HOST" >/dev/null 2>&1'`,
		`printf '%s\n' 'SSH_ORIGINAL_COMMAND=qm-list "$HOST" >/dev/null 2>&1' > /tmp/t.sh; bash /tmp/t.sh`,
		`SSH_ORIGINAL_COMMAND=qm-list ${HOST#x} >/dev/null 2>&1`, // 带修饰的参数展开不认
	} {
		if wrapperRunsBlind(l) {
			t.Errorf("documented limit: indirect exec inside quotes should not be flagged: %q", l)
		}
	}
}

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
		// R2-INF-13：失败路径要清理临时对象；python3 缺失要在动手前说清楚。
		"trap cleanup EXIT",
		"command -v python3",
	} {
		if !strings.Contains(selftest, want) {
			t.Errorf("selftest.sh missing %q", want)
		}
	}
	// sudoers 那条检查必须关掉 stdin：wrapper 在执行任何行式动词前都会把 stdin 读进参数块直到
	// EOF，不关就会读走还没执行的脚本（`bash -s` 喂 selftest）或在交互终端上等 Ctrl-D。
	// 这里只钉「该行含 </dev/null」，不钉整串重定向顺序，等价写法（`</dev/null >…`）不会误红。
	sudoersChecks := 0
	for _, line := range strings.Split(selftest, "\n") {
		if !strings.Contains(line, "runuser -u pve-ci -- env SSH_ORIGINAL_COMMAND=qm-list") {
			continue
		}
		sudoersChecks++
		if !strings.Contains(line, "</dev/null") {
			t.Errorf("selftest.sh sudoers check must close stdin: %q", line)
		}
	}
	if sudoersChecks == 0 {
		t.Error("selftest.sh sudoers env_keep check disappeared")
	}
	// 同一类坑的通则：selftest 里凡是「把 wrapper 当命令执行」的行都必须自带 stdin（管道喂进去，
	// 或显式 `</dev/null`），否则 wrapper 会把还没执行的脚本读走（`bash -s` 喂 selftest），
	// 或在无人写入的终端上一直等下去。判据见 wrapperRunsBlind。
	for i, line := range strings.Split(selftest, "\n") {
		if wrapperRunsBlind(line) {
			t.Errorf("selftest.sh:%d executes the wrapper without supplying stdin: %q", i+1, line)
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

// R2-INF-9：被 SIGKILL/掉电打断的备份留下 .tmp-*（含明文 state 与密钥）。retention
// 之前只清 [0-9]*T*Z*，残留永远不被回收；现在兜底清 >1 天的 .tmp-*，1 天内的不动。
func TestBackupPrunesStaleTempDirs(t *testing.T) {
	requireBackupTools(t)
	state, dest := t.TempDir(), t.TempDir()
	seedState(t, state)
	sets := filepath.Join(dest, "sets")
	old := filepath.Join(sets, ".tmp-oldstale")
	fresh := filepath.Join(sets, ".tmp-fresh")
	for _, d := range []string{old, fresh} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "secret.key"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join("..", "..", "deploy", "lxc", "backup.sh")
	if out, err := exec.Command("sh", script, state, dest).CombinedOutput(); err != nil {
		t.Fatalf("backup: %v %s", err, out)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("stale .tmp dir must be pruned, stat err=%v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("fresh .tmp dir must be kept (grace period), err=%v", err)
	}
}

// R2-INF-5：staging/ISO 是可重建的大临时产物，不进备份集（由 Reconcile 扫）。
func TestBackupExcludesRebuildableArtifacts(t *testing.T) {
	requireBackupTools(t)
	state, dest := t.TempDir(), t.TempDir()
	seedState(t, state)
	for _, d := range []string{"staging-run1-abc"} {
		if err := os.MkdirAll(filepath.Join(state, d), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(state, d, "big.bin"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(state, "ci-run1.iso"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join("..", "..", "deploy", "lxc", "backup.sh")
	if out, err := exec.Command("sh", script, state, dest).CombinedOutput(); err != nil {
		t.Fatalf("backup: %v %s", err, out)
	}
	sets := backupSets(t, dest)
	if len(sets) != 1 {
		t.Fatalf("want one set, got %v", sets)
	}
	for _, gone := range []string{"staging-run1-abc", "ci-run1.iso"} {
		if _, err := os.Stat(filepath.Join(sets[0], "state", gone)); !os.IsNotExist(err) {
			t.Errorf("state/%s must be excluded from the backup set (stat err=%v)", gone, err)
		}
	}
}

// R2-INF-18：render-plist.sh 逐轮 sed 替换会被值里的另一个占位符二次替换，值含换行会让 sed 报错
// 或产出坏 plist。改成 awk 单遍替换：插入的值不再被扫描，含换行直接拒绝。
func TestRenderPlistSinglePass(t *testing.T) {
	script, err := filepath.Abs(filepath.Join("..", "..", "deploy", "scheduler", "render-plist.sh"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	tmpl := filepath.Join(dir, "t.plist.tmpl")
	if err := os.WriteFile(tmpl, []byte("<a>__FIRST__</a>\n<b>__SECOND__</b>\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 值里含另一个占位符原文：单遍替换下原样保留，不得被二次展开。
	cmd := exec.Command("sh", script, tmpl)
	cmd.Env = append(os.Environ(), "__FIRST__=x__SECOND__y", "__SECOND__=Z")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("render: %v %s", err, out)
	}
	if got, want := string(out), "<a>x__SECOND__y</a>\n<b>Z</b>\n"; got != want {
		t.Fatalf("render = %q, want %q", got, want)
	}
	// 缺变量必须失败
	cmd = exec.Command("sh", script, tmpl)
	cmd.Env = append(os.Environ(), "__FIRST__=a")
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "missing env __SECOND__") {
		t.Fatalf("missing env: err=%v out=%s", err, out)
	}
	// 值含换行必须拒绝（会把 plist 结构撑坏）
	cmd = exec.Command("sh", script, tmpl)
	cmd.Env = append(os.Environ(), "__FIRST__=a\nb", "__SECOND__=Z")
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "newline") {
		t.Fatalf("newline value: err=%v out=%s", err, out)
	}
}

// R2-INF-14/15：ssh-agent 启动失败不得被当成成功（后续 ssh-add 会报成口令/tty 问题）；
// nightly/reap 的 INT/TERM trap 要停 agent 后退出，不能继续往下跑。
func TestSchedulerAgentFailuresPropagate(t *testing.T) {
	root := filepath.Join("..", "..", "deploy", "scheduler")
	agent, err := os.ReadFile(filepath.Join(root, "ssh-agent.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"could not start ssh-agent", `eval "$(ssh-agent -s)" >/dev/null 2>&1; then`} {
		if !strings.Contains(string(agent), want) {
			t.Errorf("ssh-agent.sh missing %q", want)
		}
	}
	if strings.Contains(string(agent), `eval "$(ssh-agent -s)" >/dev/null 2>&1 || return 0`) {
		t.Error("ssh-agent.sh still swallows ssh-agent startup failure")
	}
	for _, name := range []string{"nightly.sh", "reap.sh"} {
		b, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{
			"trap pve_ci_agent_stop EXIT",
			"trap 'pve_ci_agent_stop; exit 130' INT",
			"trap 'pve_ci_agent_stop; exit 143' TERM",
			"pve_ci_agent_start || exit 1",
		} {
			if !strings.Contains(string(b), want) {
				t.Errorf("%s missing %q", name, want)
			}
		}
	}
}

// R2-INF-7：构建机准备此前没有任何 runbook（install.md 三处指向 deploy/pve-host/ 却只有宿主文件）。
func TestPveHostAndBuildMachineRunbook(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "deploy", "pve-host", "README.md"))
	if err != nil {
		t.Fatalf("deploy/pve-host/README.md: %v", err)
	}
	doc := string(b)
	for _, want := range []string{
		"selftest.sh", "sudoers.pve-ci", "authorized_keys", "TEMPLATE_VMID", "MIRROR_ROOT",
		"CI_GATEWAY", "pve-ci-route.service",
		"svc-ci", "8165", "authorized_keys", "administrators_authorized_keys",
		"C:\\ci\\runs", "gitBashDir", "firewallMode", "SECURITY.md",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("deploy/pve-host/README.md missing %q", want)
		}
	}
}

// R2-INF-3：mirrorRoot 必须等于 storage.iso 的 dir 存储 path（pvesm path 落在它下面），
// 日志直接写 <mirrorRoot>/ci-log-*.jsonl。示例配置与 wrapper 示例常量必须一致且不再出现
// 把它写成「存储下的子目录」或「<mirrorRoot>/logs」的说法。
func TestMirrorRootExampleConsistency(t *testing.T) {
	cfgRaw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "lxc", "config.example.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		MirrorRoot string `json:"mirrorRoot"`
		Storage    struct {
			ISO string `json:"iso"`
		} `json:"storage"`
	}
	if err := json.Unmarshal(cfgRaw, &cfg); err != nil {
		t.Fatal(err)
	}
	wrapper, err := os.ReadFile(filepath.Join("..", "..", "deploy", "pve-host", "pve-ci-host"))
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`(?m)^MIRROR_ROOT=(\S+)`)
	m := re.FindSubmatch(wrapper)
	if m == nil {
		t.Fatal("MIRROR_ROOT line not found in wrapper")
	}
	if cfg.MirrorRoot != string(m[1]) {
		t.Errorf("config example mirrorRoot=%q != wrapper example MIRROR_ROOT=%q", cfg.MirrorRoot, m[1])
	}
	if cfg.MirrorRoot != "/mnt/pve/"+cfg.Storage.ISO {
		t.Errorf("mirrorRoot %q should be the dir storage path /mnt/pve/<storage.iso>=/mnt/pve/%s", cfg.MirrorRoot, cfg.Storage.ISO)
	}
	doc, err := os.ReadFile(filepath.Join("..", "..", "deploy", "lxc", "install.md"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(doc), "ci-mirror") || strings.Contains(string(doc), "<mirrorRoot>/logs") {
		t.Error("install.md still describes mirrorRoot as a subdirectory or logs as <mirrorRoot>/logs")
	}
}

// watch.env 的属主要能被服务用户读到。systemd 的 EnvironmentFile 由 PID 1（root）读取，
// 所以 0600 root:root 也能让单元正常跑起来——但 install.md §4.1 教的
// `sudo -u pve-ci sh -c '. /etc/pve-ci/watch.env; pve-ci watch'` 会直接 Permission denied，
// 手工验收那一步就废了（2026-12-25 在控制器上实测撞到，文件当时是 600 root:root）。
// 这个文件按设计不放凭据（/readyz 不需要认证），所以给组读是安全的；带 PAT 的 nightly.env
// 仍是 0600 且属主是 pve-ci。
func TestWatchEnvInstallGrantsServiceUserRead(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "deploy", "lxc", "install.md"))
	if err != nil {
		t.Fatalf("read install.md: %v", err)
	}
	line := ""
	for _, l := range strings.Split(string(b), "\n") {
		if strings.Contains(l, "watch.env.example") && strings.Contains(l, "install") {
			line = l
			break
		}
	}
	if line == "" {
		t.Fatal("install.md has no watch.env install line")
	}
	for _, want := range []string{"-g pve-ci", "-m 0640"} {
		if !strings.Contains(line, want) {
			t.Errorf("watch.env install line missing %q: %s", want, line)
		}
	}
	// nightly.env 带 PAT，必须更严：0600 且属主是服务用户。
	nline := ""
	for _, l := range strings.Split(string(b), "\n") {
		if strings.Contains(l, "nightly.env.example") && strings.Contains(l, "install") {
			nline = l
			break
		}
	}
	if nline == "" {
		t.Fatal("install.md has no nightly.env install line")
	}
	for _, want := range []string{"-o pve-ci", "-m 0600"} {
		if !strings.Contains(nline, want) {
			t.Errorf("nightly.env install line missing %q: %s", want, nline)
		}
	}

	// 同一条口径要在 watch.env.example 自己的头注释里也成立：它一度写着「权限 0600 /
	// install -m 0600」，而 install.md 与 §4.1 的手工验收要的是组可读的 0640。两处说法不一致
	// 就是那次踩空的形状——照例子文件装的人不会再被 §4.1 挡回来才发现。
	eb, err := os.ReadFile(filepath.Join("..", "..", "deploy", "lxc", "watch.env.example"))
	if err != nil {
		t.Fatalf("read watch.env.example: %v", err)
	}
	eh := string(eb)
	if !strings.Contains(eh, "-g pve-ci -m 0640") {
		t.Error("watch.env.example 头注释没写组可读的 0640 装法，与 install.md 不一致")
	}
	if strings.Contains(eh, "权限 0600") || strings.Contains(eh, "install -m 0600 deploy/lxc/watch.env.example") {
		t.Error("watch.env.example 仍把 watch.env 说成 0600 root:root")
	}
}
