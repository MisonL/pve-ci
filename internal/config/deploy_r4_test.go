package config

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// Round-4：scripts/acceptance/variants/*.json 是验收抛给 server 的 ci.json 变体，
// 此前没有任何测试读取它们，改坏或与网关规则脱节没人发现。这里校验基本结构，
// 并把 egress-blocked 的两个网络断言与 nftables 规则绑在一起。
func TestAcceptanceVariantsContract(t *testing.T) {
	dir := filepath.Join("..", "..", "scripts", "acceptance", "variants")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatal("no acceptance variants found")
	}
	type variantStep struct {
		ID                string          `json:"id"`
		Needs             []string        `json:"needs"`
		Run               json.RawMessage `json:"run"`
		ExpectedExitCodes []int           `json:"expectedExitCodes"`
	}
	type variant struct {
		SchemaVersion int           `json:"schemaVersion"`
		Project       string        `json:"project"`
		Steps         []variantStep `json:"steps"`
	}
	parsed := map[string]variant{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		b, rerr := os.ReadFile(filepath.Join(dir, e.Name()))
		if rerr != nil {
			t.Fatalf("%s: %v", e.Name(), rerr)
		}
		var v variant
		if uerr := json.Unmarshal(b, &v); uerr != nil {
			t.Fatalf("%s: invalid JSON: %v", e.Name(), uerr)
		}
		if v.SchemaVersion != 2 || v.Project == "" || len(v.Steps) == 0 {
			t.Errorf("%s: schemaVersion=%d project=%q steps=%d", e.Name(), v.SchemaVersion, v.Project, len(v.Steps))
		}
		seen := map[string]bool{}
		for _, s := range v.Steps {
			if s.ID == "" || seen[s.ID] {
				t.Errorf("%s: empty or duplicate step id %q", e.Name(), s.ID)
			}
			seen[s.ID] = true
		}
		for _, s := range v.Steps {
			for _, n := range s.Needs {
				if !seen[n] {
					t.Errorf("%s: step %q needs unknown step %q", e.Name(), s.ID, n)
				}
			}
		}
		parsed[e.Name()] = v
	}
	eg, ok := parsed["egress-blocked.json"]
	if !ok {
		t.Fatal("egress-blocked.json missing")
	}
	steps := map[string]variantStep{}
	for _, s := range eg.Steps {
		steps[s.ID] = s
	}
	cmdOf := func(id string) string {
		t.Helper()
		s, ok := steps[id]
		if !ok {
			t.Fatalf("egress-blocked.json missing step %q", id)
		}
		var run struct {
			Shell   string `json:"shell"`
			Command string `json:"command"`
		}
		if err := json.Unmarshal(s.Run, &run); err != nil {
			t.Fatalf("step %q run is not an object: %v", id, err)
		}
		return run.Command
	}
	// net-gateway（期望 0）依赖网关 input 在 eth1 上放行到 198.51.100.1 的 ICMP echo-request。
	if cmd := cmdOf("net-gateway"); !strings.Contains(cmd, "198.51.100.1") || !equalInts(steps["net-gateway"].ExpectedExitCodes, []int{0}) {
		t.Errorf("net-gateway step = %q expected=%v; want ping 198.51.100.1 expecting exit 0", cmd, steps["net-gateway"].ExpectedExitCodes)
	}
	// egress-blocked（期望 1）：探测目标必须是管理网可达的地址（当前 223.5.5.5），
	// 这样 exit 1 才能区分「网关 forward 丢弃」与「目标本身不可达」（Round-4 前用 TEST-NET-3，
	// 不放开 forward 也一样超时 exit 1，断言是假绿）。
	if cmd := cmdOf("egress-blocked"); !strings.Contains(cmd, "223.5.5.5") || !equalInts(steps["egress-blocked"].ExpectedExitCodes, []int{1}) {
		t.Errorf("egress-blocked step = %q expected=%v; want ping 223.5.5.5 expecting exit 1", cmd, steps["egress-blocked"].ExpectedExitCodes)
	}
	nftRaw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "network", "gateway", "nftables.conf"))
	if err != nil {
		t.Fatal(err)
	}
	chains := parseNFTChains(activeLines(nftRaw))
	foundICMP := false
	for _, r := range chains["input"] {
		if strings.Contains(r, `iifname "eth1" ip daddr 198.51.100.1 icmp type echo-request accept`) {
			foundICMP = true
		}
	}
	if !foundICMP {
		t.Error("egress-blocked.json net-gateway expects ping to 198.51.100.1 exit 0, but nftables input lacks the eth1 ICMP echo-request rule")
	}
	if len(chains["forward"]) == 0 || !strings.Contains(chains["forward"][0], "policy drop") {
		t.Error("egress-blocked.json egress step relies on forward policy drop, but nftables forward chain no longer has policy drop")
	}
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Round-4：wrapper 的 CI_GATEWAY/CI_NET 与两侧 pve-ci-route.service 的下一跳、install.md
// 拓扑如果在不同提交里各自改动，exposure-probe 预检与路由会悄悄错位。这里交叉钉住。
func TestWrapperNetworkConstantsConsistency(t *testing.T) {
	wrapPath := filepath.Join("..", "..", "deploy", "pve-host", "pve-ci-host")
	wrapRaw, err := os.ReadFile(wrapPath)
	if err != nil {
		t.Fatal(err)
	}
	wrap := string(wrapRaw)
	constOf := func(name string) string {
		t.Helper()
		re := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(name) + `=([^ #\n]+)`)
		m := re.FindStringSubmatch(wrap)
		if len(m) != 2 {
			t.Fatalf("wrapper missing %s= constant", name)
		}
		return m[1]
	}
	gw := constOf("CI_GATEWAY")
	netCIDR := constOf("CI_NET")
	if netCIDR != "198.51.100.0/24" {
		t.Errorf("wrapper CI_NET = %q, want 198.51.100.0/24 (placeholders are part of the public contract)", netCIDR)
	}
	for _, rel := range []string{"lxc/pve-ci-route.service", "host/pve-ci-route.service"} {
		b, rerr := os.ReadFile(filepath.Join("..", "..", "deploy", "network", rel))
		if rerr != nil {
			t.Fatal(rerr)
		}
		re := regexp.MustCompile(`ExecStart=\S+ route replace ` + regexp.QuoteMeta(netCIDR) + ` via ([0-9.]+)`)
		m := re.FindStringSubmatch(activeLines(b))
		if len(m) != 2 {
			t.Fatalf("%s: ExecStart route not found", rel)
		}
		if m[1] != gw {
			t.Errorf("%s next hop = %q, wrapper CI_GATEWAY = %q", rel, m[1], gw)
		}
	}
	nftRaw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "network", "gateway", "nftables.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(activeLines(nftRaw), "ip daddr "+netCIDR+" accept") {
		t.Errorf("nftables forward rule does not allow daddr %s (wrapper CI_NET)", netCIDR)
	}
	doc, err := os.ReadFile(filepath.Join("..", "..", "deploy", "lxc", "install.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(doc), "192.0.2.11") || !strings.Contains(string(doc), "198.51.100.1") {
		t.Error("install.md §9 topology no longer documents the gateway placeholder addresses")
	}
}

// Round-4：tls.sh / sudoers.pve-ci / authorized_keys.example 被线上使用但此前完全没有契约。
func TestTLSAndHostAccessContracts(t *testing.T) {
	tlsPath := filepath.Join("..", "..", "deploy", "lxc", "tls.sh")
	tlsRaw, err := os.ReadFile(tlsPath)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("sh", "-n", tlsPath).CombinedOutput(); err != nil {
		t.Fatalf("tls.sh sh -n: %v %s", err, out)
	}
	for _, want := range []string{
		"set -eu", "umask 077", "already exists",
		`chmod 600 "$OUT/server.key"`, `chmod 644 "$OUT/server.crt"`,
		"subjectAltName=DNS:$CN,IP:127.0.0.1", `chown pve-ci:pve-ci "$OUT/server.key"`,
	} {
		if !strings.Contains(string(tlsRaw), want) {
			t.Errorf("tls.sh missing %q", want)
		}
	}
	sudRaw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "pve-host", "sudoers.pve-ci"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`Defaults:pve-ci env_keep += "SSH_ORIGINAL_COMMAND"`,
		"Defaults:pve-ci !use_pty",
		"pve-ci ALL=(root) NOPASSWD: /usr/local/sbin/pve-ci-host",
	} {
		if !strings.Contains(activeLines(sudRaw), want) {
			t.Errorf("sudoers.pve-ci missing %q", want)
		}
	}
	akRaw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "pve-host", "authorized_keys.example"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`command="sudo /usr/local/sbin/pve-ci-host"`, "restrict", `from="192.0.2.10"`, "ssh-ed25519"} {
		if !strings.Contains(string(akRaw), want) {
			t.Errorf("authorized_keys.example missing %q", want)
		}
	}
}

// Round-4：其余被线上使用的构建/调度资产（guestbuild 应答与收尾脚本、hostbuild 应答文件、
// cron 示例）此前没有契约断言，补「存在 + 关键指令」级钉住。
func TestBuildAndSchedulerAssetContracts(t *testing.T) {
	root := filepath.Join("..", "..")
	musts := map[string][]string{
		"scripts/guestbuild/ci-unattend.xml.tmpl": {
			`<Name>ciadmin</Name>`, `<Value>__PASS__</Value>`, `<HideEULAPage>true</HideEULAPage>`,
			`<TimeZone>China Standard Time</TimeZone>`,
		},
		"scripts/guestbuild/SetupComplete.cmd": {
			"pve-ci-watchdog", `C:\ci\watchdog.ps1`, "setupcomplete.ok", "setupcomplete.bad", "schtasks /Create",
		},
		"scripts/hostbuild/ci-answer.xml": {
			`<WillWipeDisk>true</WillWipeDisk>`, `<Type>EFI</Type>`, `<Type>MSR</Type>`, `pass="windowsPE"`,
		},
		"deploy/scheduler/crontab.example": {
			"deploy/scheduler/nightly.sh", "deploy/scheduler/reap.sh", "deploy/scheduler/watch-alerts.sh",
			"PVE_CI_SCHEDULER_ROLE=scheduler", "*/15 * * * *", "30 2 * * 0-4",
		},
	}
	for rel, needles := range musts {
		b, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("%s: %v", rel, err)
		}
		active := activeLines(b)
		for _, n := range needles {
			if !strings.Contains(active, n) {
				t.Errorf("%s missing %q", rel, n)
			}
		}
	}
}

// Round-4：nightly/reap 两份真实 launchd 模板从未被渲染测试覆盖（改坏占位符测试仍绿）。
func TestSchedulerPlistTemplatesRender(t *testing.T) {
	dir := filepath.Join("..", "..", "deploy", "scheduler")
	readmeRaw, err := os.ReadFile(filepath.Join(dir, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	readme := string(readmeRaw)
	script, err := filepath.Abs(filepath.Join(dir, "render-plist.sh"))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"dev.pve-ci-nightly.plist.tmpl": {"__NIGHTLY_SH__", "__PVE_CI_BIN__", "__CI_FILE__", "__PROJECT_DIR__",
			"__PATH__", "__HOME__", "__SSH_KEY__", "__SSH_PASSPHRASE_FILE__"},
		"dev.pve-ci-reap.plist.tmpl": {"__REAP_SH__", "__PVE_CI_BIN__", "__PATH__", "__HOME__",
			"__SSH_KEY__", "__SSH_PASSPHRASE_FILE__"},
	}
	placeholderRe := regexp.MustCompile(`__[A-Z][A-Z0-9_]*__`)
	for file, names := range want {
		raw, rerr := os.ReadFile(filepath.Join(dir, file))
		if rerr != nil {
			t.Fatal(rerr)
		}
		got := placeholderRe.FindAllString(string(raw), -1)
		uniq := map[string]bool{}
		for _, n := range got {
			uniq[n] = true
		}
		var gotNames []string
		for n := range uniq {
			gotNames = append(gotNames, n)
		}
		sort.Strings(gotNames)
		wantNames := append([]string(nil), names...)
		sort.Strings(wantNames)
		if strings.Join(gotNames, ",") != strings.Join(wantNames, ",") {
			t.Errorf("%s placeholders = %v, want %v", file, gotNames, wantNames)
		}
		env := os.Environ()
		for _, n := range names {
			if !strings.Contains(readme, n) {
				t.Errorf("deploy/scheduler/README.md does not document placeholder %s", n)
			}
			env = append(env, n+"=/test/"+strings.Trim(n, "_"))
		}
		cmd := exec.Command("sh", script, filepath.Join(dir, file))
		cmd.Env = env
		out, cerr := cmd.CombinedOutput()
		if cerr != nil {
			t.Fatalf("render %s: %v %s", file, cerr, out)
		}
		if strings.Contains(string(out), "__") {
			t.Errorf("rendered %s still contains a placeholder:\n%s", file, out)
		}
		if !strings.Contains(string(out), "/test/") {
			t.Errorf("rendered %s missing substituted values", file)
		}
	}
}
