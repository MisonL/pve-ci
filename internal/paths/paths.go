// Package paths 收口所有本机状态路径（spec §5.5 artifactsDir、§5.4 ledger 位置）。
// PVE_CI_STATE_DIR 仅供测试与开发期隔离使用。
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
