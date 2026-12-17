package templateverify

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MisonL/pve-ci/internal/config"
	"github.com/MisonL/pve-ci/internal/pvetransport"
)

func testConfig() *config.Config {
	cfg := &config.Config{SSHHost: "h", SSHUser: "root", SSHPort: 8164, Node: "pve-node-1"}
	cfg.VMID.Template = 899
	cfg.VMID.CIStart = 900
	cfg.VMID.CIEnd = 999
	cfg.Storage.Thin = "local-lvm"
	cfg.Storage.ISO = "hdd"
	return cfg
}

const goodConfig = `agent: enabled=1
boot: order=sata0
efidisk0: local-lvm:vm-899-disk-1,efitype=4m
net0: e1000=BC:24:11:00:00:01,bridge=vmbr0
protection: 1
sata0: local-lvm:vm-899-disk-0,discard=on,size=64G
tpmstate0: local-lvm:vm-899-disk-2,size=4M
template: 1
`

const goodStorage = `[
 {"volid":"local-lvm:base-899-disk-0","format":"raw"},
 {"volid":"local-lvm:base-899-disk-1","format":"raw"},
 {"volid":"local-lvm:base-899-disk-2","format":"raw"},
 {"volid":"local-lvm:vm-100-disk-0","format":"raw"}
]`

func seedArchive(t *testing.T, content string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "template-build", "2026-12-13")
	t.Setenv("PVE_CI_STATE_DIR", filepath.Dir(filepath.Dir(dir)))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cred-selfcheck.json"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func happyFake(cfgText, storage string) *pvetransport.Fake {
	return pvetransport.NewFake().
		On("QmConfig", []byte(cfgText), nil).
		On("QmStatus", []byte("status: stopped\n"), nil).
		On("PveshGet", []byte(storage), nil)
}

func TestVerifyHappy(t *testing.T) {
	seedArchive(t, `{"ok": true}`)
	res, err := Run(context.Background(), happyFake(goodConfig, goodStorage), testConfig())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.OK() {
		t.Fatalf("expected all checks OK, got %+v", res.Checks)
	}
	if len(res.Checks) != 9 {
		t.Errorf("checks = %d, want 9", len(res.Checks))
	}
}

func TestVerifyRejectsMissingBaseVolumes(t *testing.T) {
	seedArchive(t, `{"ok": true}`)
	storage := `[{"volid":"local-lvm:vm-899-disk-0"}]`
	res, err := Run(context.Background(), happyFake(goodConfig, storage), testConfig())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.OK() {
		t.Fatal("expected failure for missing base volumes")
	}
	if !hasFailed(res, "base-volumes") {
		t.Errorf("base-volumes check should fail, got %+v", res.Checks)
	}
}

func TestVerifyRejectsCdrom(t *testing.T) {
	seedArchive(t, `{"ok": true}`)
	bad := goodConfig + "ide2: none,media=cdrom\n"
	res, err := Run(context.Background(), happyFake(bad, goodStorage), testConfig())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !hasFailed(res, "no-cdrom") {
		t.Errorf("no-cdrom check should fail, got %+v", res.Checks)
	}
}

func TestVerifyRejectsMissingCredSelfcheck(t *testing.T) {
	seedArchive(t, `{"ok": false}`)
	res, err := Run(context.Background(), happyFake(goodConfig, goodStorage), testConfig())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !hasFailed(res, "cred-selfcheck") {
		t.Errorf("cred-selfcheck should fail, got %+v", res.Checks)
	}
}

func TestVerifyRejectsRunningTemplate(t *testing.T) {
	seedArchive(t, `{"ok": true}`)
	f := pvetransport.NewFake().
		On("QmConfig", []byte(goodConfig), nil).
		On("QmStatus", []byte("status: running\n"), nil).
		On("PveshGet", []byte(goodStorage), nil)
	res, err := Run(context.Background(), f, testConfig())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !hasFailed(res, "stopped") {
		t.Errorf("stopped check should fail, got %+v", res.Checks)
	}
}

func hasFailed(res Result, id string) bool {
	for _, c := range res.Checks {
		if c.ID == id {
			return !c.OK
		}
	}
	return false
}

func TestVerifyBridgeFromConfig(t *testing.T) {
	seedArchive(t, `{"ok": true}`)
	cfg := testConfig()
	cfg.Network.Bridge = "  vmbr-ci  "
	res, err := Run(context.Background(), happyFake(strings.Replace(goodConfig, "bridge=vmbr0", "bridge=vmbr-ci", 1), goodStorage), cfg)
	if err != nil || !res.OK() {
		t.Fatalf("configured bridge must pass: %v %+v", err, res.Checks)
	}
	res2, err := Run(context.Background(), happyFake(goodConfig, goodStorage), cfg)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res2.OK() || !hasFailed(res2, "net0") {
		t.Fatalf("vmbr0 must fail when bridge=vmbr-ci is configured: %+v", res2.Checks)
	}
}
