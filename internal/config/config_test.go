package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const fullJSON = `{
  "sshHost": "192.0.2.251",
  "sshUser": "root",
  "sshPort": 8164,
  "node": "pve-node-1",
  "vmid": { "template": 899, "ciStart": 900, "ciEnd": 999 },
  "storage": { "thin": "local-lvm", "iso": "hdd" },
  "thresholds": { "thinWarn": 70, "thinRefuse": 80, "thinStop": 90, "metaRefuse": 50 },
  "reuse": { "resultCache": true, "maxCacheAgeHours": 72, "warmSpare": 1, "spareMaxAgeHours": 24 }
}`

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "default.json")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	return p
}

func TestLoadHappy(t *testing.T) {
	cfg, err := Load(writeConfig(t, fullJSON))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.SSHHost != "192.0.2.251" || cfg.SSHUser != "root" || cfg.SSHPort != 8164 || cfg.Node != "pve-node-1" {
		t.Errorf("ssh/node fields = %+v", *cfg)
	}
	if cfg.VMID.Template != 899 || cfg.VMID.CIStart != 900 || cfg.VMID.CIEnd != 999 {
		t.Errorf("vmid = %+v", cfg.VMID)
	}
	if cfg.Storage.Thin != "local-lvm" || cfg.Storage.ISO != "hdd" {
		t.Errorf("storage = %+v", cfg.Storage)
	}
	if cfg.Thresholds.ThinWarn != 70 || cfg.Thresholds.ThinRefuse != 80 ||
		cfg.Thresholds.ThinStop != 90 || cfg.Thresholds.MetaRefuse != 50 {
		t.Errorf("thresholds = %+v", cfg.Thresholds)
	}
	if !cfg.Reuse.ResultCache || cfg.Reuse.MaxCacheAgeHours != 72 ||
		cfg.Reuse.WarmSpare != 1 || cfg.Reuse.SpareMaxAgeHours != 24 {
		t.Errorf("reuse = %+v", cfg.Reuse)
	}
}

func TestLoadRequiresAllFields(t *testing.T) {
	noPort := strings.Replace(fullJSON, `"sshPort": 8164,`, "", 1)
	_, err := Load(writeConfig(t, noPort))
	if err == nil {
		t.Fatal("expected error for missing sshPort, got nil")
	}
	if !strings.Contains(err.Error(), "sshPort") {
		t.Errorf("error %q must name the missing field sshPort", err)
	}
}

func TestLoadRejectsUnknownKeys(t *testing.T) {
	unknown := strings.Replace(fullJSON, `"node": "pve-node-1",`, `"node": "pve-node-1", "bogus": 1,`, 1)
	if _, err := Load(writeConfig(t, unknown)); err == nil {
		t.Fatal("expected error for unknown key, got nil")
	}
}

func TestLoadRejectsMissingFile(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "absent.json")); err == nil {
		t.Fatal("expected error for missing file, got nil")
	}
}

const buildJSON = `{
  "sshHost": "192.0.2.251",
  "sshUser": "root",
  "sshPort": 8164,
  "node": "pve-node-1",
  "vmid": { "template": 899, "ciStart": 900, "ciEnd": 999 },
  "storage": { "thin": "local-lvm", "iso": "hdd" },
  "thresholds": { "thinWarn": 70, "thinRefuse": 80, "thinStop": 90, "metaRefuse": 50 },
  "reuse": { "resultCache": true, "maxCacheAgeHours": 72, "warmSpare": 1, "spareMaxAgeHours": 24 },
  "build": { "windowsCI": { "host": "192.0.2.19", "port": 8165, "user": "ci",
    "remoteRoot": "C:\\ci\\runs", "identityFile": "/etc/pve-ci/id",
    "knownHosts": "/etc/pve-ci/known_hosts", "networkMode": "lan",
    "firewallMode": "off", "buildTimeout": "20m" } }
}`

func TestLoadBuildBlockOptional(t *testing.T) {
	cfg, err := Load(writeConfig(t, fullJSON))
	if err != nil {
		t.Fatalf("v1 config must still load: %v", err)
	}
	if cfg.Build.WindowsCI.Host != "" {
		t.Fatalf("empty build block, got %+v", cfg.Build)
	}
}

func TestLoadBuildBlock(t *testing.T) {
	cfg, err := Load(writeConfig(t, buildJSON))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	w := cfg.Build.WindowsCI
	if w.Host != "192.0.2.19" || w.Port != 8165 || w.User != "ci" || w.RemoteRoot != `C:\ci\runs` {
		t.Errorf("windowsCI = %+v", w)
	}
	if w.NetworkMode != "lan" || w.FirewallMode != "off" || w.BuildTimeout != 20*time.Minute {
		t.Errorf("windowsCI = %+v", w)
	}
}

func TestLoadRejectsBadNetworkMode(t *testing.T) {
	bad := strings.Replace(buildJSON, `"networkMode": "lan"`, `"networkMode": "wan"`, 1)
	_, err := Load(writeConfig(t, bad))
	if err == nil || !strings.Contains(err.Error(), "networkMode") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadOptionalTransportFields(t *testing.T) {
	extra := strings.Replace(fullJSON, `"spareMaxAgeHours": 24 }
}`,
		`"spareMaxAgeHours": 24 },
  "identityFile": "/etc/pve-ci/id", "knownHosts": "/etc/pve-ci/kh",
  "mirrorRoot": "/srv/pve-data", "minPVEVersion": "9.3",
  "backupWindow": "Sun 04:30-05:30", "addr": "127.0.0.1:8443",
  "tlsCert": "/etc/pve-ci/tls.crt", "tlsKey": "/etc/pve-ci/tls.key"
}`, 1)
	cfg, err := Load(writeConfig(t, extra))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.IdentityFile != "/etc/pve-ci/id" || cfg.KnownHosts != "/etc/pve-ci/kh" ||
		cfg.MirrorRoot != "/srv/pve-data" || cfg.MinPVEVersion != "9.3" ||
		cfg.BackupWindow != "Sun 04:30-05:30" || cfg.Addr != "127.0.0.1:8443" ||
		cfg.TLSCert != "/etc/pve-ci/tls.crt" || cfg.TLSKey != "/etc/pve-ci/tls.key" {
		t.Fatalf("optional fields = %+v", cfg)
	}
}

func TestLoadRejectsBadBackupWindow(t *testing.T) {
	// R2-CLI-3：旧正则 [A-Z][a-z]{2} + [0-2][0-9] 放过了非法星期（Mno）与 24-29 时，
	// 那样的窗口在 preflight 里永远不命中 = 静默失效。
	for _, badSpec := range []string{"Sunday 5-6", "Mno 05:00-06:00", "Sun 24:00-25:00", "Sun 25:00-26:00", "Sun 5:00-6:00", "Sun 04:30"} {
		bad := strings.Replace(fullJSON, `"spareMaxAgeHours": 24 }
}`,
			`"spareMaxAgeHours": 24 }, "backupWindow": "`+badSpec+`"
}`, 1)
		if _, err := Load(writeConfig(t, bad)); err == nil || !strings.Contains(err.Error(), "backupWindow") {
			t.Fatalf("%q: err = %v", badSpec, err)
		}
	}
	// 跨零点窗口是合法的（preflight 现在按环绕区间判定）
	ok := strings.Replace(fullJSON, `"spareMaxAgeHours": 24 }
}`,
		`"spareMaxAgeHours": 24 }, "backupWindow": "Sat 23:00-01:00"
}`, 1)
	if _, err := Load(writeConfig(t, ok)); err != nil {
		t.Fatalf("cross-midnight window must load: %v", err)
	}
}

func TestConfigExampleAndUnknownFields(t *testing.T) {
	p := filepath.Join("..", "..", "deploy", "lxc", "config.example.json")
	if _, err := Load(p); err != nil {
		t.Fatalf("example config: %v", err)
	}
	v1 := filepath.Join("..", "..", "testdata", "v1-default.json")
	if _, err := Load(v1); err != nil {
		t.Fatalf("v1 config: %v", err)
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var base map[string]any
	if err := json.Unmarshal(raw, &base); err != nil {
		t.Fatal(err)
	}
	base["bogus"] = 1
	b, _ := json.Marshal(base)
	if _, err := Load(writeConfig(t, string(b))); err == nil {
		t.Fatal("unknown field must be rejected")
	}
}

func TestLoadNetworkBridgeAndGitBashDir(t *testing.T) {
	extra := strings.Replace(buildJSON, `"firewallMode": "off", "buildTimeout": "20m" }`,
		`"firewallMode": "off", "buildTimeout": "20m", "gitBashDir": "D:\\Tools\\Git" }`, 1)
	extra = strings.Replace(extra, `"sshHost": "192.0.2.251",`,
		`"sshHost": "192.0.2.251",
  "network": { "bridge": "vmbr-ci" },`, 1)
	cfg, err := Load(writeConfig(t, extra))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Network.Bridge != "vmbr-ci" {
		t.Errorf("network.bridge = %q", cfg.Network.Bridge)
	}
	if cfg.Build.WindowsCI.GitBashDir != `D:\Tools\Git` {
		t.Errorf("gitBashDir = %q", cfg.Build.WindowsCI.GitBashDir)
	}
}

// R2-PIPE-16：分配池必须留在 900-999（reap 与宿主 wrapper 都硬编码这一段）。
func TestLoadRejectsVMIDRangeOutsidePool(t *testing.T) {
	for _, bad := range []string{
		`"vmid": { "template": 899, "ciStart": 950, "ciEnd": 1000 }`,
		`"vmid": { "template": 899, "ciStart": 100, "ciEnd": 200 }`,
		`"vmid": { "template": 899, "ciStart": 990, "ciEnd": 950 }`,
	} {
		raw := strings.Replace(fullJSON, `"vmid": { "template": 899, "ciStart": 900, "ciEnd": 999 }`, bad, 1)
		if _, err := Load(writeConfig(t, raw)); err == nil {
			t.Errorf("%s: vmid range must be rejected", bad)
		}
	}
}
