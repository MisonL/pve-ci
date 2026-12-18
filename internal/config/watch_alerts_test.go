package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func readDelivered(seen, alertFile string) bool {
	b, err := os.ReadFile(seen)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(b), "\n") {
		if line == alertFile {
			return true
		}
	}
	return false
}

// watch-alerts.sh 只能在投递成功后把文件记入 .delivered：
// 投递命令失败、或根本没有任何通道时必须留着下一轮重试，不能假装投过。
func TestWatchAlertsMarksDeliveredOnlyAfterSuccess(t *testing.T) {
	state := t.TempDir()
	alerts := filepath.Join(state, "alerts")
	if err := os.MkdirAll(alerts, 0o700); err != nil {
		t.Fatal(err)
	}
	alertFile := filepath.Join(alerts, "1765600000-abc123.json")
	if err := os.WriteFile(alertFile, []byte(`{"source":"supervisor"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join("..", "..", "deploy", "scheduler", "watch-alerts.sh")
	seen := filepath.Join(alerts, ".delivered")
	run := func(env ...string) {
		t.Helper()
		cmd := exec.Command("sh", script)
		cmd.Env = append([]string{"PVE_CI_STATE_DIR=" + state}, env...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("watch-alerts: %v\n%s", err, out)
		}
	}

	// 投递失败：不得标记
	run("PATH=" + os.Getenv("PATH"), "PVE_CI_ALERT_CMD=false")
	if readDelivered(seen, alertFile) {
		t.Fatal("failed delivery must not be marked delivered")
	}

	// 无通道（PATH 里没有 osascript、也没设 CMD）：不得标记
	bin := t.TempDir()
	for _, tool := range []string{"mkdir", "touch", "grep", "cat"} {
		p, err := exec.LookPath(tool)
		if err != nil {
			t.Skip(err)
		}
		if err := os.Symlink(p, filepath.Join(bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	run("PATH="+bin, "PVE_CI_ALERT_CMD=")
	if readDelivered(seen, alertFile) {
		t.Fatal("missing delivery channel must not be marked delivered")
	}

	// 投递成功：标记
	run("PATH="+os.Getenv("PATH"), "PVE_CI_ALERT_CMD=cat >/dev/null")
	if !readDelivered(seen, alertFile) {
		t.Fatal("successful delivery must be marked delivered")
	}

	// 已投递的文件下一轮不再重复投递
	run("PATH="+os.Getenv("PATH"), "PVE_CI_ALERT_CMD=false")
}

// 脚本头部的 curl 示例必须带 -f：HTTP 4xx/5xx 时 curl 默认退出 0，会被误记为已投递。
func TestWatchAlertsCurlExampleUsesFailFlag(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "deploy", "scheduler", "watch-alerts.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "curl -f") {
		t.Fatal("watch-alerts.sh curl example must use -f (fail on HTTP errors)")
	}
}
