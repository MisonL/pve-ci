// Package paths 收口所有本机状态路径（spec §5.5 artifactsDir、§5.4 ledger 位置）。
// PVE_CI_STATE_DIR 覆盖状态根目录：生产 systemd 单元用它指向 /var/lib/pve-ci，
// 测试与开发用它做隔离；未设置时回落到 ~/.local/state/pve-ci。
package paths

import (
	"os"
	"path/filepath"
)

func home() string {
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		return h
	}
	return os.Getenv("HOME")
}

func StateDir() string {
	if v := os.Getenv("PVE_CI_STATE_DIR"); v != "" {
		return v
	}
	return filepath.Join(home(), ".local", "state", "pve-ci")
}

func LedgerPath() string { return filepath.Join(StateDir(), "ledger.jsonl") }

func AlertsDir() string { return filepath.Join(StateDir(), "alerts") }

func ConfigDir() string { return filepath.Join(home(), ".config", "pve-ci") }

// ArtifactsDir 对应 verdict.archive 布局 "<project>/<date>/<runId>"（spec §5.11.3）。
func ArtifactsDir(project, date, runID string) string {
	return filepath.Join(StateDir(), project, date, runID)
}
