package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// runWatchAlerts 跑一轮 watch-alerts.sh：状态目录固定，PATH 默认继承，
// 调用方可以用额外的 env 覆盖（同名 key 后者生效）。
func runWatchAlerts(t *testing.T, state string, env ...string) {
	t.Helper()
	script := filepath.Join("..", "..", "deploy", "scheduler", "watch-alerts.sh")
	cmd := exec.Command("sh", script)
	cmd.Env = append([]string{
		"PVE_CI_STATE_DIR=" + state,
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.Getenv("HOME"),
	}, env...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("watch-alerts: %v\n%s", err, out)
	}
}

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
	run("PATH="+os.Getenv("PATH"), "PVE_CI_ALERT_CMD=false")
	if readDelivered(seen, alertFile) {
		t.Fatal("failed delivery must not be marked delivered")
	}

	// 无通道（PATH 里没有 osascript、也没设 CMD）：不得标记
	bin := t.TempDir()
	for _, tool := range []string{
		"mkdir", "touch", "grep", "cat", "mv", "rm", "chmod", "mktemp", "stat", "date", "sort",
	} {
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

// RETAIN_* 配错时不能连状态文件一起不收缩：.delivered 里指向已删文件的记录必须清掉。
func TestWatchAlertsCompactsListsWhenRetentionEnvInvalid(t *testing.T) {
	state := t.TempDir()
	alerts := filepath.Join(state, "alerts")
	if err := os.MkdirAll(alerts, 0o700); err != nil {
		t.Fatal(err)
	}
	seen := filepath.Join(alerts, ".delivered")
	live := filepath.Join(alerts, "1765600000-live.json")
	gone := filepath.Join(alerts, "1765600000-gone.json")
	if err := os.WriteFile(live, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(seen, []byte(live+"\n"+gone+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	runWatchAlerts(t, state, "PVE_CI_ALERT_RETAIN_COUNT=abc", "PVE_CI_ALERT_CMD=cat >/dev/null")

	b, err := os.ReadFile(seen)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), gone) {
		t.Fatalf("stale .delivered entry must be compacted even when retention env is invalid: %q", b)
	}
	if !strings.Contains(string(b), live) {
		t.Fatalf("live .delivered entry must survive compaction: %q", b)
	}
}

// RETAIN_COUNT=0 会把已投递告警一次清空，现场全丢：至少保留最新的一条。
func TestWatchAlertsRetainCountZeroKeepsNewestDelivered(t *testing.T) {
	state := t.TempDir()
	alerts := filepath.Join(state, "alerts")
	if err := os.MkdirAll(alerts, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	older := filepath.Join(alerts, "1765600000-older.json")
	newest := filepath.Join(alerts, "1765600001-newest.json")
	for _, f := range []string{older, newest} {
		if err := os.WriteFile(f, []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(older, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(newest, now.Add(-1*time.Hour), now.Add(-1*time.Hour)); err != nil {
		t.Fatal(err)
	}
	seen := filepath.Join(alerts, ".delivered")
	if err := os.WriteFile(seen, []byte(older+"\n"+newest+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	runWatchAlerts(t, state,
		"PVE_CI_ALERT_RETAIN_COUNT=0",
		"PVE_CI_ALERT_RETAIN_DAYS=3650",
		"PVE_CI_ALERT_CMD=cat >/dev/null")

	if _, err := os.Stat(newest); err != nil {
		t.Fatalf("newest delivered alert must be kept when RETAIN_COUNT=0: %v", err)
	}
	if _, err := os.Stat(older); !os.IsNotExist(err) {
		t.Fatalf("older delivered alert must be pruned when RETAIN_COUNT=0, err=%v", err)
	}
}

// 保留上限按“新旧顺序”算：只留最新 N 个已投递告警。
func TestWatchAlertsRetainsNewestDeliveredFiles(t *testing.T) {
	state := t.TempDir()
	alerts := filepath.Join(state, "alerts")
	if err := os.MkdirAll(alerts, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	files := []string{"1765600000-a.json", "1765600001-b.json", "1765600002-c.json"}
	for i, name := range files {
		f := filepath.Join(alerts, name)
		if err := os.WriteFile(f, []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
		ts := now.Add(time.Duration(i-len(files)) * time.Hour)
		if err := os.Chtimes(f, ts, ts); err != nil {
			t.Fatal(err)
		}
	}
	seen := filepath.Join(alerts, ".delivered")
	var lines []string
	for _, name := range files {
		lines = append(lines, filepath.Join(alerts, name))
	}
	if err := os.WriteFile(seen, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	runWatchAlerts(t, state,
		"PVE_CI_ALERT_RETAIN_COUNT=2",
		"PVE_CI_ALERT_RETAIN_DAYS=3650",
		"PVE_CI_ALERT_CMD=cat >/dev/null")

	if _, err := os.Stat(filepath.Join(alerts, "1765600002-c.json")); err != nil {
		t.Fatalf("newest delivered alert must survive: %v", err)
	}
	if _, err := os.Stat(filepath.Join(alerts, "1765600001-b.json")); err != nil {
		t.Fatalf("second newest delivered alert must survive: %v", err)
	}
	if _, err := os.Stat(filepath.Join(alerts, "1765600000-a.json")); !os.IsNotExist(err) {
		t.Fatalf("oldest delivered alert must be pruned, err=%v", err)
	}
}

// 文件名带换行时 .delivered（按行记录）无法表示：不能写进半截记录，也不能每轮重复投递。
func TestWatchAlertsSkipsAlertFilesWithNewlineInName(t *testing.T) {
	state := t.TempDir()
	alerts := filepath.Join(state, "alerts")
	if err := os.MkdirAll(alerts, 0o700); err != nil {
		t.Fatal(err)
	}
	weird := filepath.Join(alerts, "1765600000-we\nird.json")
	if err := os.WriteFile(weird, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(state, "delivered.log")

	runWatchAlerts(t, state, "PVE_CI_ALERT_CMD=cat >> "+log)
	runWatchAlerts(t, state, "PVE_CI_ALERT_CMD=cat >> "+log)

	delivered, err := os.ReadFile(log)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if n := strings.Count(string(delivered), "{}"); n > 1 {
		t.Fatalf("alert with newline in name must not be delivered over and over, deliveries=%d", n)
	}
	seen := filepath.Join(alerts, ".delivered")
	b, err := os.ReadFile(seen)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		if line == "" {
			continue
		}
		if strings.HasSuffix(line, "1765600000-we") || line == "ird.json" {
			t.Fatalf("truncated .delivered record written for newline-named file: %q", b)
		}
	}
	if _, err := os.Stat(weird); err != nil {
		t.Fatalf("alert file with newline in name must be left in place, not deleted: %v", err)
	}
}

// 跑完不能留下中间态临时文件。
func TestWatchAlertsLeavesNoTempFilesBehind(t *testing.T) {
	state := t.TempDir()
	alerts := filepath.Join(state, "alerts")
	if err := os.MkdirAll(alerts, 0o700); err != nil {
		t.Fatal(err)
	}
	alertFile := filepath.Join(alerts, "1765600000-abc123.json")
	if err := os.WriteFile(alertFile, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}

	runWatchAlerts(t, state, "PVE_CI_ALERT_CMD=cat >/dev/null")

	entries, err := os.ReadDir(alerts)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		name := e.Name()
		if strings.Contains(name, ".tmp") || strings.Contains(name, "XXXX") {
			t.Fatalf("watch-alerts left a temp file behind: %s", name)
		}
	}
}
