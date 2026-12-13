package paths

import (
	"path/filepath"
	"testing"
)

func TestStateDirFromHome(t *testing.T) {
	t.Setenv("HOME", "/tmp/fakehome-x")
	t.Setenv("PVE_CI_STATE_DIR", "")
	if got, want := StateDir(), filepath.Join("/tmp/fakehome-x", ".local", "state", "pve-ci"); got != want {
		t.Errorf("StateDir() = %q, want %q", got, want)
	}
	if got, want := LedgerPath(), filepath.Join(StateDir(), "ledger.jsonl"); got != want {
		t.Errorf("LedgerPath() = %q, want %q", got, want)
	}
	if got, want := AlertsDir(), filepath.Join(StateDir(), "alerts"); got != want {
		t.Errorf("AlertsDir() = %q, want %q", got, want)
	}
}

func TestStateDirOverride(t *testing.T) {
	t.Setenv("PVE_CI_STATE_DIR", "/state")
	if got := StateDir(); got != "/state" {
		t.Errorf("StateDir() = %q, want /state", got)
	}
}

func TestConfigDir(t *testing.T) {
	t.Setenv("HOME", "/tmp/fakehome-x")
	if got, want := ConfigDir(), filepath.Join("/tmp/fakehome-x", ".config", "pve-ci"); got != want {
		t.Errorf("ConfigDir() = %q, want %q", got, want)
	}
}

func TestArtifactsDirLayout(t *testing.T) {
	// spec §5.11.3: verdict.archive = "<project>/<date>/<runId>"，相对 artifactsDir
	t.Setenv("PVE_CI_STATE_DIR", "/state")
	runID := "20261213T023000-a1b2c3d4-e5f6"
	got := ArtifactsDir("demoapp-uninstaller", "2026-12-13", runID)
	want := filepath.Join("/state", "demoapp-uninstaller", "2026-12-13", runID)
	if got != want {
		t.Errorf("ArtifactsDir = %q, want %q", got, want)
	}
}
