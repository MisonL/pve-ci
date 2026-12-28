package pvetransport

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// wrapperScriptPath 指向部署脚本；契约测试保证 Go 动词表与宿主脚本同源。
const wrapperScriptPath = "../../deploy/pve-host/pve-ci-host"

func wrapperVerbsFromScript(t *testing.T) map[string]bool {
	t.Helper()
	b, err := os.ReadFile(wrapperScriptPath)
	if err != nil {
		t.Fatalf("read wrapper: %v", err)
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "VERBS=") {
			continue
		}
		raw := strings.TrimSuffix(strings.TrimPrefix(line, "VERBS="), `"`)
		raw = strings.TrimPrefix(raw, `"`)
		set := map[string]bool{}
		for _, v := range strings.Fields(raw) {
			set[v] = true
		}
		return set
	}
	t.Fatalf("VERBS= line not found in %s", wrapperScriptPath)
	return nil
}

func TestWrapperVerbTablesMatch(t *testing.T) {
	script := wrapperVerbsFromScript(t)
	if len(script) == 0 {
		t.Fatal("empty VERBS table in wrapper")
	}
	for verb := range wrapperVerbs {
		if !script[verb] {
			t.Errorf("Go verb %q missing from wrapper VERBS", verb)
		}
	}
	for verb := range script {
		if _, ok := wrapperVerbs[verb]; !ok {
			t.Errorf("wrapper verb %q missing from Go table", verb)
		}
	}
}

// 参数只能走 stdin：wrapper 里不得出现 shell 求值或内联 sh -c。
func TestWrapperNeverEvaluatesPayload(t *testing.T) {
	b, err := os.ReadFile(wrapperScriptPath)
	if err != nil {
		t.Fatal(err)
	}
	body := string(b)
	for _, bad := range []string{"eval ", `bash -c "`, "$(echo "} {
		if strings.Contains(body, bad) {
			t.Errorf("wrapper must not contain %q", bad)
		}
	}
	if regexp.MustCompile(`(^|[^A-Za-z])sh -c`).MatchString(body) {
		t.Error("wrapper must not contain a bare sh -c")
	}
	for verb := range wrapperVerbs {
		if strings.ContainsAny(verb, " ;&|") {
			t.Errorf("verb %q has forbidden characters", verb)
		}
	}
	// The only permitted bash -c is the exposure probe: a constant script
	// that only reads validated positional parameters.
	if strings.Count(body, "bash -c '") != 1 {
		t.Errorf("exactly one constant bash -c call expected (exposure probe)")
	}
}

// 探针删除的受控白名单：只匹配 ci-log-probe-*.jsonl。
func TestMirrorProbeDeleteGuarded(t *testing.T) {
	b, err := os.ReadFile(filepath.Clean(wrapperScriptPath))
	if err != nil {
		t.Fatal(err)
	}
	body := string(b)
	if !strings.Contains(body, "RE_PROBE_NAME='^ci-log-probe-") || !strings.Contains(body, "$pname =~ $RE_PROBE_NAME") {
		t.Fatal("probe delete must match a strict name regex, not a glob")
	}
	if !strings.Contains(body, "bad probe path") {
		t.Fatal("probe delete must be path-guarded in the wrapper")
	}
}

// wrapper 的正则校验必须真的生效（bash 里 =~ 右侧加引号会被当字面量）。
func TestWrapperRejectsQuotedRegexRHS(t *testing.T) {
	b, err := os.ReadFile(wrapperScriptPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "=~ '") {
		t.Fatal("wrapper must not quote the RHS of =~; use regex variables")
	}
}

// 真跑 wrapper 的参数校验与动词分派（假 id/qm，不依赖 PVE）。
func TestWrapperValidatesArguments(t *testing.T) {
	wrapper, err := filepath.Abs(wrapperScriptPath)
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	for name, body := range map[string]string{
		"qm": "#!/bin/sh\n" +
			"if [ \"$1\" = config ] && [ \"$2\" = 955 ]; then printf 'description: pve-ci run=r1 tok=0 ts=1\\n'; exit 0; fi\n" +
			"printf '%s\\n' \"qm $*\"\n",
		"pvesh": "#!/bin/sh\nprintf '%s\\n' \"pvesh $*\"\n",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	short, _ := os.Hostname()
	if i := strings.IndexByte(short, '.'); i >= 0 {
		short = short[:i]
	}
	cases := []struct {
		name, verb, stdin string
		code              int
		want              string
	}{
		{"qm-list", "qm-list", "", 0, "qm list"},
		{"config-899", "qm-config", "899\n", 0, "qm config 899"},
		{"config-100", "qm-config", "100\n", 65, "vmid outside 900-999"},
		{"extra-line", "qm-config", "950\n950\n", 65, "extra input line"},
		{"bad-verb", "qm;rm", "", 65, "bad verb"},
		{"bad-tags", "qm-set-tags", "950\na b\n", 65, "bad tags"},
		{"tags-ok", "qm-set-tags", "950\npve-ci;ok\n", 0, "qm set 950 --tags pve-ci;ok"},
		{"clone-template", "qm-clone", "899\nci-x\nd\n", 65, "vmid outside 900-999"},
		{"clone-bad-name", "qm-clone", "950\nBAD\nd\n", 65, "bad clone name"},
		{"clone-ok", "qm-clone", "950\nci-abc\ndesc\n", 0, "qm clone 899 950 --full 0 --name ci-abc --description desc"},
		{"iso-ok", "qm-set-scsi-iso", "950\nhdd:iso/ci-abc.iso\n", 0, "qm set 950 --scsi1 hdd:iso/ci-abc.iso"},
		{"iso-uppercase-runid", "qm-set-scsi-iso", "950\nhdd:iso/ci-20261217T031112-hellowin-d9c5.iso\n", 0, "qm set 950 --scsi1 hdd:iso/ci-20261217T031112-hellowin-d9c5.iso"},
		{"iso-media-cdrom", "qm-set-scsi-iso", "950\nhdd:iso/ci-20261217T031629-hellowin-93cf.iso,media=cdrom\n", 0, "qm set 950 --scsi1 hdd:iso/ci-20261217T031629-hellowin-93cf.iso,media=cdrom"},
		{"iso-bad", "qm-set-scsi-iso", "950\nhdd:iso/evil.iso\n", 65, "bad iso volid"},
		{"probe-outside", "exposure-probe", "8.8.8.8\n", 66, "ip outside CI network"},
		{"argc-65", "qm-guest-exec", "950\n0\n0\n65\nx\n", 65, "argc out of range"},
		{"argc-0", "qm-guest-exec", "950\n0\n0\n0\n", 65, "argc out of range"},
		{"guest-arg-bad", "qm-guest-exec", "950\n0\n0\n1\na;b\n", 65, "guest arg rejected"},
		{"guest-exec-ok", "qm-guest-exec", "950\n60\n0\n2\npowershell\n-NoProfile\n", 0, "qm guest exec 950 --synchronous 0 --timeout 60 -- powershell -NoProfile"},
		{"guest-arg-winpath", "qm-guest-exec", "950\n60\n0\n3\npowershell\n-File\nC:\\ci\\run-step.ps1\n", 0, "qm guest exec 950 --synchronous 0 --timeout 60 -- powershell -File C:\\ci\\run-step.ps1"},
		{"guest-pid-bad", "qm-guest-exec-status", "950\nabc\n", 65, "bad pid"},
		// pid 形状之外还要限幅，与 controller slotPid（1..2^31）同范围。
		{"guest-pid-zero-refused", "qm-guest-exec-status", "950\n0\n", 65, "pid out of range"},
		{"guest-pid-too-large-refused", "qm-guest-exec-status", "950\n2147483649\n", 65, "pid out of range"},
		{"protection-bad", "qm-set-protection", "950\n2\n", 65, "bad protection flag"},
		{"pvesh-node-status", "pvesh-get", "/nodes/" + short + "/status\n", 0, "pvesh get /nodes/" + short + "/status"},
		{"pvesh-extra-line", "pvesh-get", "/nodes/" + short + "/status\nextra\n", 65, "extra input line"},
		{"pvesh-bad-path", "pvesh-get", "/nodes/" + short + "/evil\n", 66, "pvesh path not allowed"},
		// 所有权标记在上游验签，但宿主 wrapper 也把 file-read 限制在 C:\ci\ 下（纵深防御）。
		{"file-read-ci-ok", "pvesh-get", "/nodes/" + short + "/qemu/912/agent/file-read\nC:\\ci\\evidence\\prechecks.json\n100\n0\n", 0,
			"pvesh get /nodes/" + short + "/qemu/912/agent/file-read --file C:\\ci\\evidence\\prechecks.json --count 100 --offset 0"},
		// controller 侧已归一化，wrapper 只接受规范形式：前向斜杠/大小写 ci/混用分隔符一律拒绝。
		{"file-read-forward-slash-refused", "pvesh-get", "/nodes/" + short + "/qemu/912/agent/file-read\nC:/ci/logs/s1.out.log\n100\n0\n", 65,
			"guest path outside C:\\ci"},
		{"file-read-uppercase-ci-refused", "pvesh-get", "/nodes/" + short + "/qemu/912/agent/file-read\nC:\\CI\\logs\\s1.out.log\n100\n0\n", 65,
			"guest path outside C:\\ci"},
		{"file-read-mixed-separator-refused", "pvesh-get", "/nodes/" + short + "/qemu/912/agent/file-read\nC:\\ci\\logs/a.txt\n100\n0\n", 65,
			"guest path must use backslashes"},
		{"file-read-inner-dotdot-ok", "pvesh-get", "/nodes/" + short + "/qemu/912/agent/file-read\nC:\\ci\\logs\\a..b.log\n100\n0\n", 0,
			"--file C:\\ci\\logs\\a..b.log"},
		{"file-read-glob-refused", "pvesh-get", "/nodes/" + short + "/qemu/912/agent/file-read\nC:\\ci\\logs\\a*.log\n100\n0\n", 65,
			"forbidden char"},
		{"file-read-question-refused", "pvesh-get", "/nodes/" + short + "/qemu/912/agent/file-read\nC:\\ci\\logs\\a?.log\n100\n0\n", 65,
			"forbidden char"},
		{"file-read-outside-refused", "pvesh-get", "/nodes/" + short + "/qemu/912/agent/file-read\nC:\\Windows\\win.ini\n100\n0\n", 65, "guest path outside C:\\ci"},
		{"file-read-dotdot-refused", "pvesh-get", "/nodes/" + short + "/qemu/912/agent/file-read\nC:\\ci\\..\\Windows\\win.ini\n100\n0\n", 65, "dot-dot not allowed"},
		// 尾随 '.'/空格 的路径段在 Win32 会被剥掉；'['/']' 是 PowerShell 通配符字符类：都拒绝。
		{"file-read-trailing-dot-refused", "pvesh-get", "/nodes/" + short + "/qemu/912/agent/file-read\nC:\\ci\\run-step.ps1.\n100\n0\n", 65, "trailing dot/space"},
		{"file-read-trailing-space-refused", "pvesh-get", "/nodes/" + short + "/qemu/912/agent/file-read\nC:\\ci\\foo \n100\n0\n", 65, "trailing dot/space"},
		{"file-read-wildcard-bracket-refused", "pvesh-get", "/nodes/" + short + "/qemu/912/agent/file-read\nC:\\ci\\app[1].exe\n100\n0\n", 65, "forbidden char"},
		// 严格 ASCII 白名单：空格段、非 ASCII 段、冒号（Win32 ADS）、空段一律拒绝。
		{"file-read-space-refused", "pvesh-get", "/nodes/" + short + "/qemu/912/agent/file-read\nC:\\ci\\logs\\a b.log\n100\n0\n", 65, "forbidden char"},
		{"file-read-nonascii-refused", "pvesh-get", "/nodes/" + short + "/qemu/912/agent/file-read\nC:\\ci\\logs\\中文.txt\n100\n0\n", 65, "forbidden char"},
		{"file-read-ads-colon-refused", "pvesh-get", "/nodes/" + short + "/qemu/912/agent/file-read\nC:\\ci\\logs\\a:b.log\n100\n0\n", 65, "forbidden char"},
		{"file-read-empty-segment-refused", "pvesh-get", "/nodes/" + short + "/qemu/912/agent/file-read\nC:\\ci\\logs\\\\a.log\n100\n0\n", 65, "empty segment"},
		{"file-read-trailing-backslash-refused", "pvesh-get", "/nodes/" + short + "/qemu/912/agent/file-read\nC:\\ci\\logs\\\n100\n0\n", 65, "empty segment"},
		{"file-read-hidden-ok", "pvesh-get", "/nodes/" + short + "/qemu/912/agent/file-read\nC:\\ci\\logs\\.hidden\n100\n0\n", 0,
			"--file C:\\ci\\logs\\.hidden"},
		// NUL 在进入 bash 变量前就被拦住（read 会截断行并可能让截断值通过校验）。
		{"file-read-nul-refused", "pvesh-get", "/nodes/" + short + "/qemu/912/agent/file-read\nC:\\ci\\a\x00\n100\n0\n", 65, "NUL in parameters"},
		{"guest-exec-nul-refused", "qm-guest-exec", "950\n0\n0\n1\nx\x00\n", 65, "NUL in parameters"},
		// 超长 guest 路径与传输层单行上限（4096）同口径拒绝。
		{"file-read-too-long-refused", "pvesh-get", "/nodes/" + short + "/qemu/912/agent/file-read\nC:\\ci\\" + strings.Repeat("a", 4100) + "\n100\n0\n", 65, "guest path too long"},
		// mirror-get / mirror-probe-delete 的路径与名称谓词（bad mirror path / bad probe path）。
		{"mirror-get-glob-refused", "mirror-get", "/mnt/pve/hdd/ci-log-*.jsonl\n", 66, "bad mirror path"},
		{"mirror-get-dotdot-refused", "mirror-get", "/mnt/pve/hdd/ci-log-a..b.jsonl\n", 65, "dot-dot not allowed"},
		{"mirror-get-subdir-refused", "mirror-get", "/mnt/pve/hdd/sub/ci-log-a.jsonl\n", 66, "bad mirror path"},
		{"mirror-probe-glob-refused", "mirror-probe-delete", "/mnt/pve/hdd/ci-log-probe-*.jsonl\n", 66, "bad probe path"},
		{"mirror-probe-dotdot-refused", "mirror-probe-delete", "/mnt/pve/hdd/ci-log-probe-a..b.jsonl\n", 65, "dot-dot not allowed"},
		{"mirror-probe-wrong-prefix-refused", "mirror-probe-delete", "/mnt/pve/hdd/ci-log-1700000000.jsonl\n", 66, "bad probe path"},
		// framed 参数行：多空格/制表符/前导尾随空格与缺字段一律拒绝（Go 侧严格同形）。
		{"iso-put-tab-params-refused", "iso-put", "hdd:iso/ci-abc.iso\t10\n", 65, "bad iso-put params"},
		{"iso-put-extra-params-refused", "iso-put", "hdd:iso/ci-abc.iso 10 extra\n", 65, "bad iso-put params"},
		{"iso-put-double-space-refused", "iso-put", "hdd:iso/ci-abc.iso  10\n", 65, "bad iso-put params"},
		{"mirror-put-tab-params-refused", "mirror-put", "/mnt/pve/hdd/ci-log-a.jsonl\t1\n", 65, "bad mirror-put params"},
		{"mirror-put-extra-params-refused", "mirror-put", "/mnt/pve/hdd/ci-log-a.jsonl 1 extra\n", 65, "bad mirror-put params"},
		{"mirror-put-leading-space-refused", "mirror-put", " /mnt/pve/hdd/ci-log-a.jsonl 1\n", 65, "bad mirror-put params"},
		{"mirror-put-double-space-refused", "mirror-put", "/mnt/pve/hdd/ci-log-a.jsonl  1\n", 65, "bad mirror-put params"},
		// 数值字段：只接受纯数字（最多 13 位，与 controller reSizeDigits 同宽），上限 1TiB 与 maxIsoBytes 一致。
		{"iso-put-non-digit-size-refused", "iso-put", "hdd:iso/ci-abc.iso 1x\n", 65, "bad size"},
		{"iso-put-size-out-of-range", "iso-put", "hdd:iso/ci-abc.iso 1099511627777\n", 65, "size out of range"},
		{"mirror-put-non-digit-length-refused", "mirror-put", "/mnt/pve/hdd/ci-log-a.jsonl -1\n", 65, "bad length"},
		{"mirror-put-length-out-of-range", "mirror-put", "/mnt/pve/hdd/ci-log-a.jsonl 1099511627777\n", 65, "length out of range"},
		// iso-alloc 是 RE_SIZE 的第三个消费者，必须跟 iso-put 一样受 1TiB 上界约束。
		{"iso-alloc-size-out-of-range", "iso-alloc", "hdd:iso/ci-abc.iso\n1099511627777\n", 65, "size out of range"},
		{"iso-alloc-leading-zero-size-refused", "iso-alloc", "hdd:iso/ci-abc.iso\n010\n", 65, "bad size"},
		// 前导零在宿主侧是歧义源头：iso-put 用字符串比对 actual != size，mirror-put 用数值
		// 比对，同一输入两种结论，两侧谓词都只接受规范十进制。
		{"iso-put-leading-zero-size-refused", "iso-put", "hdd:iso/ci-abc.iso 010\n", 65, "bad size"},
		{"mirror-put-leading-zero-length-refused", "mirror-put", "/mnt/pve/hdd/ci-log-a.jsonl 010\n", 65, "bad length"},
		// framed 参数行与传输层单行上限（4096）同口径，超长在读进变量后立刻拒绝。
		{"iso-put-overlong-params-refused", "iso-put", "hdd:iso/" + strings.Repeat("a", 5000) + ".iso 1\n", 65, "framed params too long"},
		{"mirror-put-overlong-params-refused", "mirror-put", "/mnt/pve/hdd/" + strings.Repeat("a", 5000) + ".jsonl 1\n", 65, "framed params too long"},
		// guest argv 与 controller validGuestArg 的 8192 上限同口径。
		{"guest-exec-arg-too-long-refused", "qm-guest-exec", "950\n60\n0\n1\n" + strings.Repeat("a", 9000) + "\n", 65, "guest arg too long"},
		// 描述：qm-set-description 与 qm-clone 都按 ".." 子串拒绝（同一字段同一规则）。
		{"clone-dotdot-desc-refused", "qm-clone", "950\nci-abc\na..b\n", 65, "dot-dot not allowed"},
		// volid 名字里的 ".." 子串同样拒绝，避免建得出却被 iso-delete/sha256 拒掉的残留。
		{"iso-path-dotdot-volid-refused", "iso-path", "hdd:iso/ci-a..b.iso\n", 65, "dot-dot not allowed"},
		{"iso-alloc-dotdot-volid-refused", "iso-alloc", "hdd:iso/ci-a..b.iso\n100\n", 65, "dot-dot not allowed"},
		{"scsi-dotdot-volid-refused", "qm-set-scsi-iso", "950\nhdd:iso/ci-a..b.iso,media=cdrom\n", 65, "dot-dot not allowed"},
		// 行式动词的参数块上限 1MiB：超过就在解析前拒绝（在临时文件上判，不靠 bash 变量）。
		{"param-block-too-large", "qm-config", "950\n" + strings.Repeat("a", 1048577) + "\n", 65, "param block too large"},
		// 不以换行结尾的多余输入也必须算多余（read 在 EOF 时返回 1 但已把字节写进变量）。
		{"config-extra-unterminated-line", "qm-config", "950\ngarbage", 65, "extra input line"},
		// PVE UPID 真实格式带 root@pam：正则漏 @ 会直接挡住 reconcile 的 TaskStatus。
		{"task-status-upid-at", "task-status", "UPID:" + short + ":0000B6B6:01234567:65A30000:qmclone:899:root@pam:\n", 0,
			"pvesh get /nodes/" + short + "/tasks/UPID:" + short + ":0000B6B6:01234567:65A30000:qmclone:899:root@pam:/status"},
		{"pvesh-task-upid-at", "pvesh-get", "/nodes/" + short + "/tasks/UPID:" + short + ":0000B6B6:01234567:65A30000:qmclone:899:root@pam:/status\n", 0,
			"/tasks/UPID:" + short + ":0000B6B6:01234567:65A30000:qmclone:899:root@pam:/status"},
		// skiplock 只对带 pve-ci 标记的 CI VM 放行。
		{"destroy-noskiplock", "qm-destroy", "950\n0\n", 0, "qm destroy 950 --purge"},
		{"destroy-skiplock-unmarked-refused", "qm-destroy", "950\n1\n", 66, "skiplock refused"},
		{"destroy-skiplock-marked-ok", "qm-destroy", "955\n1\n", 0, "qm destroy 955 --purge --skiplock"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			harness := `id() { echo 0; }; export PATH="$1:$PATH"; . "$2"`
			cmd := exec.Command("bash", "-c", harness, "_", bin, wrapper)
			cmd.Stdin = strings.NewReader(tc.stdin)
			cmd.Env = append(os.Environ(), "SSH_ORIGINAL_COMMAND="+tc.verb)
			out, err := cmd.CombinedOutput()
			code := 0
			if err != nil {
				if ee, ok := err.(*exec.ExitError); ok {
					code = ee.ExitCode()
				} else {
					t.Fatalf("run: %v", err)
				}
			}
			if code != tc.code {
				t.Fatalf("exit = %d, want %d; out=%q", code, tc.code, out)
			}
			if !strings.Contains(string(out), tc.want) {
				t.Fatalf("output %q missing %q", out, tc.want)
			}
		})
	}
}

// R2-INF-2：exposure-probe 必须有正向对照。宿主没有到 CI 网的路由（或网关 CT 不可达）时，
// 三次 /dev/tcp 连接全部超时、输出为空——旧实现 exit 0，pipeline 把空输出当「端口全关」放行，
// 安全门空转。现在先核对 `ip route get` 指向网关 CT（或直连 vmbr-ci）、网关 ping 得通、
// 且 guest 应答 ping（forward 路径正向对照，Round-4）。
// Round-4：旧桩忽略 ip/ping 参数、timeout 恒 1，改错 ping 目标或删探测循环都能假绿；
// 现在桩严格校验参数并记录被探测端口，成功路径也断言输出。
func TestWrapperExposureProbeFailsClosed(t *testing.T) {
	wrapper, err := filepath.Abs(wrapperScriptPath)
	if err != nil {
		t.Fatal(err)
	}
	const guestIP, gwIP = "198.51.100.100", "192.0.2.11"
	writeBin := func(route string, pingGW, pingGuest int, openPorts string) (string, string) {
		t.Helper()
		dir := t.TempDir()
		probed := filepath.Join(dir, "probed")
		scripts := map[string]string{
			"ip": "#!/bin/sh\n" +
				"if [ \"$1\" = route ] && [ \"$2\" = get ] && [ \"$3\" = \"" + guestIP + "\" ]; then printf '%s\\n' \"" + route + "\"; exit 0; fi\n" +
				"exit 91\n",
			"ping": "#!/bin/sh\n" +
				"[ \"$1 $2 $3 $4\" = \"-c 1 -W 2\" ] || exit 92\n" +
				"case \"$5\" in\n" +
				"  \"" + gwIP + "\") exit " + strconv.Itoa(pingGW) + ";;\n" +
				"  \"" + guestIP + "\") exit " + strconv.Itoa(pingGuest) + ";;\n" +
				"  *) exit 93;;\n" +
				"esac\n",
			"timeout": "#!/bin/sh\n" +
				"[ \"$1\" = 3 ] && [ \"$2\" = bash ] && [ \"$3\" = -c ] && [ \"$6\" = \"" + guestIP + "\" ] || exit 94\n" +
				"printf '%s\\n' \"$7\" >> \"" + probed + "\"\n" +
				"case \" " + openPorts + " \" in *\" $7 \"*) exit 0;; esac\n" +
				"exit 1\n",
		}
		for name, body := range scripts {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		return dir, probed
	}
	viaGW := "198.51.100.100 via 192.0.2.11 dev vmbr0 src 192.0.2.251"
	cases := []struct {
		name, route       string
		pingGW, pingGuest int
		openPorts         string
		code              int
		want              string
	}{
		{"no-route-fails-closed", "198.51.100.100 via 192.0.2.254 dev vmbr0 src 192.0.2.251", 0, 0, "", 66, "no route to CI network"},
		{"gateway-down-fails-closed", viaGW, 1, 0, "", 66, "unreachable from PVE host"},
		{"guest-unreachable-fails-closed", viaGW, 0, 1, "", 66, "did not answer ping"},
		{"route-via-gateway-ok", viaGW, 0, 0, "", 0, ""},
		{"direct-bridge-ok", "198.51.100.100 dev vmbr-ci src 198.51.100.2", 0, 0, "", 0, ""},
		{"open-port-reported", viaGW, 0, 0, "445", 0, "445 OPEN"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bin, probed := writeBin(tc.route, tc.pingGW, tc.pingGuest, tc.openPorts)
			code, out := runWrapper(t, wrapper, bin, "exposure-probe", guestIP+"\n")
			if code != tc.code {
				t.Fatalf("exit = %d, want %d; out=%q", code, tc.code, out)
			}
			if tc.code != 0 {
				if !strings.Contains(out, tc.want) {
					t.Fatalf("output %q missing %q", out, tc.want)
				}
				return
			}
			if got := strings.TrimSpace(out); got != tc.want {
				t.Fatalf("output = %q, want %q", got, tc.want)
			}
			// 探测循环必须对三个暴露端口各调一次 timeout（删循环或改端口集合都红）。
			b, rerr := os.ReadFile(probed)
			if rerr != nil {
				t.Fatalf("probe loop did not run: %v", rerr)
			}
			if got, want := string(b), "445\n135\n3389\n"; got != want {
				t.Fatalf("probed ports = %q, want %q", got, want)
			}
		})
	}
}

// 大 payload 经管道传输时 dd 会先读到短块；缺少 fullblock 会在 64 KiB 处截断。
func TestWrapperDDUsesFullblock(t *testing.T) {
	b, err := os.ReadFile(wrapperScriptPath)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "dd of=") {
			continue
		}
		n++
		if !strings.Contains(line, "iflag=count_bytes,fullblock") {
			t.Errorf("dd line missing fullblock: %s", line)
		}
	}
	if n == 0 {
		t.Fatal("no dd lines found in wrapper")
	}
}

// patchedWrapper 把 wrapper 的 MIRROR_ROOT 指到 root（Linux-only 的 GNU coreutils 用例用）。
func patchedWrapper(t *testing.T, root string) string {
	t.Helper()
	wrapper, err := filepath.Abs(wrapperScriptPath)
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(wrapper)
	if err != nil {
		t.Fatal(err)
	}
	patched := strings.Replace(string(src), "MIRROR_ROOT=/mnt/pve/hdd", "MIRROR_ROOT="+root, 1)
	if patched == string(src) {
		t.Fatal("MIRROR_ROOT line not found in wrapper")
	}
	w := filepath.Join(root, "pve-ci-host")
	if err := os.WriteFile(w, []byte(patched), 0o755); err != nil {
		t.Fatal(err)
	}
	return w
}

// runWrapper 以 id=0 + 指定 PATH 前缀 source wrapper，返回退出码与合并输出。
func runWrapper(t *testing.T, w, bin, verb, stdin string) (int, string) {
	t.Helper()
	cmd := exec.Command("bash", "-c", `id() { echo 0; }; export PATH="$1:$PATH"; . "$2"`, "_", bin, w)
	cmd.Env = append(os.Environ(), "SSH_ORIGINAL_COMMAND="+verb)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return 0, string(out)
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode(), string(out)
	}
	t.Fatalf("run wrapper %s: %v (%s)", verb, err, out)
	return -1, ""
}

// 以下 framed 用例依赖 GNU dd/stat/cat（PVE 宿主与 CI 都是 Debian/Ubuntu）；
// macOS 默认工具不兼容时跳过。

// mirror-put 短帧：参数说 len=10 但 stdin 只给 3 字节，wrapper 必须失败退出、不打印 OK，
// 且目标日志保持原样（正文先写临时文件，失败只影响临时文件，重试不会重复追加）。
func TestWrapperMirrorPutShortFrameFails(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("wrapper targets Debian GNU coreutils (dd iflag/stat -c)")
	}
	root := t.TempDir()
	w := patchedWrapper(t, root)
	target := filepath.Join(root, "ci-log-short.jsonl")
	if err := os.WriteFile(target, []byte("seed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out := runWrapper(t, w, t.TempDir(), "mirror-put", target+" 10\nabc")
	if code != 66 || !strings.Contains(out, "short frame") {
		t.Fatalf("short frame: code=%d out=%q, want 66 + short frame", code, out)
	}
	if strings.Contains(out, "OK") {
		t.Fatalf("short frame must not print OK: %q", out)
	}
	got, gerr := os.ReadFile(target)
	if gerr != nil || string(got) != "seed\n" {
		t.Fatalf("short frame must leave target untouched, got %q %v", got, gerr)
	}
}

// mirror-put 超帧：声明 3 字节却给了 8 字节，必须 65 且目标日志保持原样。
func TestWrapperMirrorPutOverrunLeavesTargetUntouched(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("wrapper targets Debian GNU coreutils (dd iflag/stat -c)")
	}
	root := t.TempDir()
	w := patchedWrapper(t, root)
	target := filepath.Join(root, "ci-log-over.jsonl")
	if err := os.WriteFile(target, []byte("seed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out := runWrapper(t, w, t.TempDir(), "mirror-put", target+" 3\nabcdefgh")
	if code != 65 || !strings.Contains(out, "framed payload overrun") {
		t.Fatalf("overrun: code=%d out=%q, want 65 + framed payload overrun", code, out)
	}
	got, _ := os.ReadFile(target)
	if string(got) != "seed\n" {
		t.Fatalf("overrun must leave target untouched, got %q", got)
	}
	left, _ := filepath.Glob(filepath.Join(root, ".ci-mirror-put.*"))
	if len(left) != 0 {
		t.Fatalf("temp file leaked: %v", left)
	}
}

// mirror-put 追加失败（ENOSPC/I/O 错误/中断）：目标必须回滚到追加前的内容。
// 用一个只写一半就失败的假 cat 触发——真机上等价于磁盘满或写错误。
func TestWrapperMirrorPutAppendFailureRollsBack(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("wrapper targets Debian GNU coreutils (dd iflag/stat -c)")
	}
	root := t.TempDir()
	w := patchedWrapper(t, root)
	target := filepath.Join(root, "ci-log-fail.jsonl")
	if err := os.WriteFile(target, []byte("seed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "cat"), []byte("#!/bin/sh\nprintf 'PARTIAL'\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	code, out := runWrapper(t, w, bin, "mirror-put", target+" 3\nxyz")
	if code != 66 || !strings.Contains(out, "append failed") {
		t.Fatalf("append failure: code=%d out=%q, want 66 + append failed", code, out)
	}
	got, gerr := os.ReadFile(target)
	if gerr != nil || string(got) != "seed\n" {
		t.Fatalf("append failure must roll target back, got %q %v", got, gerr)
	}
	left, _ := filepath.Glob(filepath.Join(root, ".ci-mirror-put.*"))
	if len(left) != 0 {
		t.Fatalf("temp file leaked: %v", left)
	}
}

// mirror-put 追加途中收到 SIGTERM：显式捕获信号后 exit（不依赖「致命信号是否触发 EXIT trap」这一
// 版本相关行为），所以目标要回滚到追加前、临时文件要清掉、退出码要能看出是被信号打断。
func TestWrapperMirrorPutSignalRollsBack(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("wrapper targets Debian GNU coreutils (dd iflag/stat -c)")
	}
	root := t.TempDir()
	w := patchedWrapper(t, root)
	target := filepath.Join(root, "ci-log-sig.jsonl")
	if err := os.WriteFile(target, []byte("seed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	// 假 cat：写半截 -> 给父进程（wrapper shell）发 SIGTERM。
	if err := os.WriteFile(filepath.Join(bin, "cat"), []byte("#!/bin/sh\nprintf 'PARTIAL'\nkill -TERM $PPID\nsleep 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	code, out := runWrapper(t, w, bin, "mirror-put", target+" 3\nxyz")
	if code != 143 {
		t.Fatalf("signal: code=%d out=%q, want 143", code, out)
	}
	got, gerr := os.ReadFile(target)
	if gerr != nil || string(got) != "seed\n" {
		t.Fatalf("signal must roll target back, got %q %v", got, gerr)
	}
	left, _ := filepath.Glob(filepath.Join(root, ".ci-mirror-put.*"))
	if len(left) != 0 {
		t.Fatalf("temp file leaked: %v", left)
	}
}

// mirror-put 精确帧：成功追加且临时文件清理干净。
func TestWrapperMirrorPutExactFrameAppends(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("wrapper targets Debian GNU coreutils (dd iflag/stat -c)")
	}
	root := t.TempDir()
	w := patchedWrapper(t, root)
	target := filepath.Join(root, "ci-log-exact.jsonl")
	if err := os.WriteFile(target, []byte("seed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out := runWrapper(t, w, t.TempDir(), "mirror-put", target+" 3\nxyz")
	if code != 0 || !strings.Contains(out, "OK") {
		t.Fatalf("exact frame: code=%d out=%q, want 0 + OK", code, out)
	}
	got, _ := os.ReadFile(target)
	if string(got) != "seed\nxyz" {
		t.Fatalf("exact frame append = %q, want seed+xyz", got)
	}
	left, _ := filepath.Glob(filepath.Join(root, ".ci-mirror-put.*"))
	if len(left) != 0 {
		t.Fatalf("temp file leaked: %v", left)
	}
}

// iso-put 超帧：声明 5 字节给了 10 字节，必须 65 且目标文件被删除。
func TestWrapperIsoPutOverrunRollsBack(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("wrapper targets Debian GNU coreutils (dd iflag/stat -c)")
	}
	root := t.TempDir()
	w := patchedWrapper(t, root)
	isoDir := filepath.Join(root, "template", "iso")
	if err := os.MkdirAll(isoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	target := filepath.Join(isoDir, "ci-test.iso")
	if err := os.WriteFile(filepath.Join(bin, "pvesm"), []byte("#!/bin/sh\necho "+target+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	code, out := runWrapper(t, w, bin, "iso-put", "hdd:iso/ci-test.iso 5\nABCDEFGHIJ")
	if code != 65 || !strings.Contains(out, "framed payload overrun") {
		t.Fatalf("iso-put overrun: code=%d out=%q, want 65 + framed payload overrun", code, out)
	}
	if _, serr := os.Stat(target); serr == nil {
		t.Fatal("iso-put overrun must remove the target file")
	}
}

// iso-put 精确帧：成功写出声明长度。
func TestWrapperIsoPutExactFrameOK(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("wrapper targets Debian GNU coreutils (dd iflag/stat -c)")
	}
	root := t.TempDir()
	w := patchedWrapper(t, root)
	isoDir := filepath.Join(root, "template", "iso")
	if err := os.MkdirAll(isoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	target := filepath.Join(isoDir, "ci-test.iso")
	if err := os.WriteFile(filepath.Join(bin, "pvesm"), []byte("#!/bin/sh\necho "+target+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	code, out := runWrapper(t, w, bin, "iso-put", "hdd:iso/ci-test.iso 5\nABCDE")
	if code != 0 {
		t.Fatalf("iso-put exact: code=%d out=%q, want 0", code, out)
	}
	got, gerr := os.ReadFile(target)
	if gerr != nil || string(got) != "ABCDE" {
		t.Fatalf("iso-put exact content = %q %v, want ABCDE", got, gerr)
	}
}

// mirror-put 的参数不得做路径展开：通配符路径必须按字面拒绝，且不能改动既有日志。
// 依赖 GNU stat（PVE 宿主与 CI 都是 Debian/Ubuntu）；macOS 默认 stat 不支持 -c，
// wrapper 会在 stat 处先失败，测不到路径展开回归——非 Linux 跳过。
func TestWrapperMirrorPutRejectsGlob(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("wrapper targets Debian GNU coreutils (stat -c)")
	}
	wrapper, err := filepath.Abs(wrapperScriptPath)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	src, err := os.ReadFile(wrapper)
	if err != nil {
		t.Fatal(err)
	}
	patched := strings.Replace(string(src), "MIRROR_ROOT=/mnt/pve/hdd", "MIRROR_ROOT="+root, 1)
	if patched == string(src) {
		t.Fatal("MIRROR_ROOT line not found in wrapper")
	}
	w := filepath.Join(root, "pve-ci-host")
	if err := os.WriteFile(w, []byte(patched), 0o755); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(root, "ci-log-real.jsonl")
	if err := os.WriteFile(victim, []byte("keepme\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	glob := filepath.Join(root, "ci-log-*.jsonl")
	cmd := exec.Command("bash", "-c", `id() { echo 0; }; export PATH="$1:$PATH"; . "$2"`, "_", t.TempDir(), w)
	// CWD 必须落在有匹配文件的临时目录里：否则即使实现退化回 set -- 的路径展开，
	// 通配符也因 CWD 无匹配而保持字面量，测试照样绿、抓不到回归。
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "SSH_ORIGINAL_COMMAND=mirror-put")
	cmd.Stdin = strings.NewReader(glob + " 3\nabc")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("glob mirror path must fail, output=%q", out)
	}
	if !strings.Contains(string(out), "bad mirror path") {
		t.Fatalf("glob must be rejected by the mirror path predicate, got %q", out)
	}
	kept, rerr := os.ReadFile(victim)
	if rerr != nil || string(kept) != "keepme\n" {
		t.Fatalf("glob path must not append into an existing log: %q %v", kept, rerr)
	}
	if fi, serr := os.Stat(filepath.Join(root, "ci-log-*.jsonl")); serr == nil && fi.Size() > 0 {
		t.Fatal("wildcard-named file written")
	}
}

// scanSelftestNewlineEscapes 找出 selftest.sh 里不在引号安全区内的 `\n`：
// bash 只在 ANSI-C 引用 $'...' 里解释 `\n`；写进普通双引号或裸写会变成字面反斜杠+n，
// stdin 元组静默错位。单引号 '...' 是字面量（printf '%s\n' 等合法用法），视作安全区；
// heredoc（<<TAG / <<'TAG' / <<-TAG ... TAG）正文按被嵌套语言处理，整段跳过；
// 行内注释（# 前为行首或空白）不扫描。
func scanSelftestNewlineEscapes(src string) []string {
	var bad []string
	heredocTag := ""
	heredocStrip := false
	reHeredoc := regexp.MustCompile(`<<(-?)\s*(['"]?)([A-Za-z_][A-Za-z0-9_]*)(['"]?)`)
	for i, line := range strings.Split(src, "\n") {
		if heredocTag != "" {
			cand := line
			if heredocStrip {
				cand = strings.TrimLeft(cand, "\t")
			}
			if cand == heredocTag {
				heredocTag = ""
			}
			continue
		}
		if m := reHeredoc.FindStringSubmatch(line); m != nil && m[2] == m[4] {
			heredocTag = m[3]
			heredocStrip = m[1] == "-"
		}
		// 计算本行安全区间（$'...' 与 '...'），同时找行内注释起点。
		var safe [][2]int
		commentAt := len(line)
		for j := 0; j < len(line); j++ {
			c := line[j]
			if c == '#' && (j == 0 || line[j-1] == ' ' || line[j-1] == '\t') {
				commentAt = j
				break
			}
			if c == '$' && j+1 < len(line) && line[j+1] == '\'' {
				k := j + 2
				for k < len(line) && line[k] != '\'' {
					if line[k] == '\\' {
						k++
					}
					k++
				}
				if k < len(line) {
					safe = append(safe, [2]int{j, k + 1})
					j = k
				}
				continue
			}
			if c == '\'' {
				k := strings.IndexByte(line[j+1:], '\'')
				if k >= 0 {
					safe = append(safe, [2]int{j, j + 2 + k})
					j = j + 1 + k
				}
				continue
			}
		}
		code := line[:commentAt]
		inSafe := func(pos int) bool {
			for _, sp := range safe {
				if pos >= sp[0] && pos < sp[1] {
					return true
				}
			}
			return false
		}
		for j := 0; j+1 < len(code); j++ {
			if code[j] != '\\' || code[j+1] != 'n' {
				continue
			}
			if !inSafe(j) {
				bad = append(bad, fmt.Sprintf("line %d: \\n outside $'...' (use ANSI-C quoting): %s", i+1, strings.TrimSpace(line)))
			}
			j++
		}
	}
	return bad
}

// selftest.sh 的 stdin 元组必须用 $'...\n' 写换行：wrapper 按行读参数，双引号里的
// "\n" 会拼成一个含字面反斜杠的行，负向用例可能靠前缀命中而假绿。
func TestSelftestNewlinesUseAnsiCQuoting(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "deploy", "pve-host", "selftest.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if bad := scanSelftestNewlineEscapes(string(src)); len(bad) > 0 {
		for _, b := range bad {
			t.Errorf("selftest.sh %s", b)
		}
	}
	// 扫描器自身要对坏样本敏感：普通双引号里的真正换行转义必须被抓出来。
	sample := "set -u\nok \"$(run qm-config \"899\\n\")\" \"x\"\n"
	if bad := scanSelftestNewlineEscapes(sample); len(bad) != 1 {
		t.Fatalf("scanner missed double-quoted \\n: %v", bad)
	}
	good := "ok \"$(run qm-config $'899\\n')\" \"x\"\n" +
		"printf '%s\\n' \"$x\"\necho hi # trailing \\n comment\n" +
		"hd <<-'PY'\nprint(f\"{x}\\n\")\n\tPY\n"
	if bad := scanSelftestNewlineEscapes(good); len(bad) != 0 {
		t.Fatalf("scanner false positive on $'...' / single quotes / heredoc / comment: %v", bad)
	}
	badHeredoc := "hd <<EOF\nline \\n inside\nEOF\nok \"$(run x \"899\\n\")\" \"y\"\n"
	if bad := scanSelftestNewlineEscapes(badHeredoc); len(bad) != 1 {
		t.Fatalf("scanner must skip unquoted heredoc body and still catch code \\n: %v", bad)
	}
}

// sha256 动词只算 template/iso 下的 ci-*.iso：镜像根下存在的其他文件（日志、探针）
// 必须被 check_iso_path 拒掉，不能被算出摘要。
func TestWrapperSha256OnlyHashesCIISO(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("wrapper targets Debian GNU coreutils (sha256sum/realpath)")
	}
	if _, err := exec.LookPath("sha256sum"); err != nil {
		t.Skip("sha256sum not installed")
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "template", "iso"), 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(root, "ci-log-x.jsonl")
	if err := os.WriteFile(logPath, []byte("log\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	isoPath := filepath.Join(root, "template", "iso", "ci-x.iso")
	if err := os.WriteFile(isoPath, []byte("iso\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w := patchedWrapper(t, root)
	code, out := runWrapper(t, w, "", "sha256", logPath+"\n")
	if code != 66 || !strings.Contains(out, "not a ci iso path") {
		t.Fatalf("non-ISO sha256: code=%d out=%q, want 66 + not a ci iso path", code, out)
	}
	code, out = runWrapper(t, w, "", "sha256", isoPath+"\n")
	if code != 0 || !strings.Contains(out, "template/iso/ci-x.iso") {
		t.Fatalf("CI ISO sha256: code=%d out=%q, want 0 + hash line", code, out)
	}
}
