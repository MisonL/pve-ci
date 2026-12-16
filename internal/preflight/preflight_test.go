package preflight

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/config"
	"github.com/MisonL/pve-ci/internal/ledger"
	"github.com/MisonL/pve-ci/internal/lock"
	"github.com/MisonL/pve-ci/internal/pvetransport"
	"github.com/MisonL/pve-ci/internal/secrets"
)

func testConfig() *config.Config {
	cfg := &config.Config{SSHHost: "h", SSHUser: "root", SSHPort: 8164, Node: "pve-node-1"}
	cfg.VMID.Template = 899
	cfg.VMID.CIStart = 900
	cfg.VMID.CIEnd = 999
	cfg.Storage.Thin = "local-lvm"
	cfg.Storage.ISO = "hdd"
	cfg.Thresholds.ThinWarn = 70
	cfg.Thresholds.ThinRefuse = 80
	cfg.Thresholds.ThinStop = 90
	cfg.Thresholds.MetaRefuse = 50
	cfg.Reuse.WarmSpare = 1
	return cfg
}

func TestBackupWindowFromConfig(t *testing.T) {
	// 窗口由配置给出（默认不配置 = 不拦）；示例：周日 04:30-05:30。
	cfg := testConfig()
	cfg.BackupWindow = "Sun 04:30-05:30"
	sun := func(h, m int) time.Time { return time.Date(2026, 12, 13, h, m, 0, 0, time.Local) } // 2026-12-13 是周日
	cases := []struct {
		at   time.Time
		cfg  *config.Config
		fail bool
	}{
		{sun(4, 45), cfg, true},
		{sun(5, 0), cfg, true},
		{sun(5, 29), cfg, true},
		{sun(5, 31), cfg, false},
		{sun(12, 0), cfg, false},
		{time.Date(2026, 12, 14, 5, 0, 0, 0, time.Local), cfg, false},
		{sun(5, 0), testConfig(), false},
	}
	for _, tc := range cases {
		item := CheckBackupWindow(tc.cfg, tc.at)
		if tc.fail && item.State != "fail" {
			t.Errorf("%v: state=%s, want fail", tc.at, item.State)
		}
		if !tc.fail && item.State == "fail" {
			t.Errorf("%v: state=fail (%s), want pass", tc.at, item.Reason)
		}
	}
}

func TestBuildChainPerPlatform(t *testing.T) {
	have := map[string]bool{"bash": true, "go": true, "ssh": true, "xorriso": true, "hdiutil": true}
	lookup := func(bin string) (string, error) {
		if have[bin] {
			return "/bin/" + bin, nil
		}
		return "", errors.New("missing")
	}
	if it := CheckBuildChain(lookup, "linux"); it.State != "ok" {
		t.Fatalf("linux: %s %s", it.State, it.Reason)
	}
	if it := CheckBuildChain(lookup, "darwin"); it.State != "ok" {
		t.Fatalf("darwin: %s %s", it.State, it.Reason)
	}
	if it := CheckBuildChain(lookup, "linux"); it.State != "ok" || strings.Contains(it.Reason, "hdiutil") {
		t.Fatalf("linux must not require hdiutil: %s", it.Reason)
	}
	noISO := func(bin string) (string, error) {
		if bin == "xorriso" || bin == "genisoimage" || bin == "hdiutil" {
			return "", errors.New("missing")
		}
		return "/bin/" + bin, nil
	}
	if it := CheckBuildChain(noISO, "linux"); it.State != "fail" || !strings.Contains(it.Reason, "xorriso") {
		t.Fatalf("linux without ISO tool must fail: %+v", it)
	}
}

func TestThinWaterGrading(t *testing.T) {
	cfg := testConfig()
	cases := []struct {
		out  string
		want string
	}{
		{"15.08,1.06", "ok"},
		{"71.00,2.00", "ok"},        // 70+ 告警但仍可跑（reason 带 warn）
		{"81.00,2.00", "fail"},      // 80+ 停止新建
		{"91.00,2.00", "fail"},      // 90+ 本轮放弃
		{"  21.40  1.27  ", "ok"},   // PVE 9.3.1 实测：lvs 以空格分列、前后留白
		{"  83.20  1.90  ", "fail"}, // 同上格式，data 超 refuse
		{" 15.08  1.06", "ok"},      // 单空格
	}
	for _, tc := range cases {
		f := pvetransport.NewFake().On("ThinWater", []byte(tc.out+"\n"), nil)
		item := CheckThinWater(context.Background(), f, cfg)
		if item.State != tc.want {
			t.Errorf("thin %q: state=%s(%s), want %s", tc.out, item.State, item.Reason, tc.want)
		}
	}
}

func TestVMIDFreeIntersection(t *testing.T) {
	cfg := testConfig()
	// 仅 100 存活、账本占 912/913 → 富余，通过
	f := pvetransport.NewFake().On("QmList", []pvetransport.VMRow{{VMID: 100, Status: "running"}}, nil)
	view := &ledger.View{VMIDsAllocated: map[int]string{912: "r1", 913: "r2"}}
	if item := CheckVMIDFree(context.Background(), f, cfg, view); item.State != "ok" {
		t.Fatalf("state=%s(%s), want ok", item.State, item.Reason)
	}
	// PVE 上 900-998 全占（且账本没有）→ 富余 1 < 2 → fail
	var rows []pvetransport.VMRow
	for v := 900; v <= 998; v++ {
		rows = append(rows, pvetransport.VMRow{VMID: v, Status: "running"})
	}
	f2 := pvetransport.NewFake().On("QmList", rows, nil)
	view2 := &ledger.View{VMIDsAllocated: map[int]string{}}
	if item := CheckVMIDFree(context.Background(), f2, cfg, view2); item.State != "fail" {
		t.Fatalf("state=%s, want fail", item.State)
	}
	// 账本占的 lost 不计（view 只含非 lost 分配——由 ledger 保证，这里验证交集逻辑不重复扣）
}

func TestOfflineSafeSkipsWriteProbe(t *testing.T) {
	f := pvetransport.NewFake() // 不需要任何响应：offline-safe 不允许触达
	item := CheckStorageISO(context.Background(), f, testConfig(), true, t.TempDir())
	if item.State != "skipped" {
		t.Fatalf("state=%s, want skipped", item.State)
	}
	if len(f.Calls) != 0 {
		t.Fatalf("offline-safe must not call transport, got %d calls", len(f.Calls))
	}
}

func TestLeaseHolderReturnsAttachInfo(t *testing.T) {
	dir := t.TempDir()
	tok, err := lock.Acquire(dir, lock.LeaseSpec{PID: os.Getpid(), TTL: 60 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer tok.Release()
	item := CheckLockLease(dir)
	if item.State != "ok" {
		t.Fatalf("held lease must be ok+attach, got %s(%s)", item.State, item.Reason)
	}
}

func TestRunHappyBootstrap(t *testing.T) {
	dir := t.TempDir()
	ciPath := filepath.Join(dir, "ci.json")
	keyFile := filepath.Join(dir, "reap-hmac.key")
	if _, kerr := secrets.LoadOrCreate(keyFile); kerr != nil {
		t.Fatal(kerr)
	}
	if err := os.WriteFile(ciPath, []byte(`{"schemaVersion":2}`), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.Local)
	nodeJSON := fmt.Sprintf(`{"pveversion":"pve-manager/9.3.1/abc","time":%d}`, now.Unix()) // audit:allow
	f := pvetransport.NewFake().
		On("PveshGet", []byte(nodeJSON), nil).       // PNodeStatus
		On("PveshGet", []byte(`{"active":1}`), nil). // PStorageStatus
		On("PveshGet", []byte(`[]`), nil).           // PTasksList
		On("QmList", []pvetransport.VMRow{{VMID: 100, Status: "running"}}, nil).
		On("ThinWater", []byte("15.08,1.06\n"), nil) // thin water
	opts := Options{
		Phase: "bootstrap", OfflineSafe: true,
		Now:      now,
		StateDir: dir, LedgerFile: filepath.Join(dir, "ledger.jsonl"), CIJSONPath: ciPath, KeyFile: keyFile,
		Lookup: func(string) (string, error) { return "/usr/bin/x", nil },
	}
	res, err := Run(context.Background(), f, testConfig(), opts)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.Ready {
		t.Fatalf("bootstrap+happy must be ready, items=%+v", res.Items)
	}
	// bootstrap 阶段模板/身份项必须 skipped 而非假装检查过
	for _, it := range res.Items {
		if (it.ID == "template" || it.ID == "identity") && it.State != "skipped" {
			t.Errorf("item %s state=%s, want skipped in bootstrap", it.ID, it.State)
		}
	}
}

func TestHMACKeyItem(t *testing.T) {
	key := filepath.Join(t.TempDir(), "reap-hmac.key")
	if it := CheckHMACKey(key, true); it.State != "fail" {
		t.Fatalf("offline-safe missing key must fail, got %+v", it)
	}
	if it := CheckHMACKey(key, false); it.State != "ok" {
		t.Fatalf("online first-run must create key, got %+v", it)
	}
	if it := CheckHMACKey(key, true); it.State != "ok" {
		t.Fatalf("present key must pass, got %+v", it)
	}
}

func TestLogMirrorProbe(t *testing.T) {
	f := pvetransport.NewFake().
		On("LogMirrorPut", nil, nil).
		On("LogMirrorGet", []byte("pve-ci mirror probe\n"), nil).
		On("LogMirrorProbeDelete", []byte("GONE\n"), nil)
	if it := CheckLogMirror(context.Background(), f, testConfig(), false); it.State != "ok" {
		t.Fatalf("mirror probe: %+v", it)
	}
	if f.CallsOf("LogMirrorProbeDelete") != 1 {
		t.Fatalf("probe cleanup must be invoked exactly once, got %d", f.CallsOf("LogMirrorProbeDelete"))
	}
	f2 := pvetransport.NewFake().On("LogMirrorPut", nil, errors.New("mount missing"))
	if it := CheckLogMirror(context.Background(), f2, testConfig(), false); it.State != "fail" {
		t.Fatalf("mirror mount failure must be visible: %+v", it)
	}
	// 清理失败必须体现在 Reason（不再静默残留）
	f3 := pvetransport.NewFake().
		On("LogMirrorPut", nil, nil).
		On("LogMirrorGet", []byte("pve-ci mirror probe\n"), nil).
		On("LogMirrorProbeDelete", nil, errors.New("rm failed"))
	if it := CheckLogMirror(context.Background(), f3, testConfig(), false); it.State != "ok" || !strings.Contains(it.Reason, "cleanup") {
		t.Fatalf("cleanup failure must be visible in Reason: %+v", it)
	}
	if it := CheckLogMirror(context.Background(), pvetransport.NewFake(), testConfig(), true); it.State != "skipped" {
		t.Fatalf("offline-safe must skip: %+v", it)
	}
}
