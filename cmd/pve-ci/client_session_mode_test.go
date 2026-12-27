package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeClientSessionFile 在指定 HOME 下造一份 server 会话（等价于跑过 `pve-ci login --server …`）。
func writeClientSessionFile(t *testing.T, home string, s sessionFile) {
	t.Helper()
	dir := filepath.Join(home, ".config", "pve-ci")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "client.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// 工作站上这台机器接入的是 server 部署，可 serverModeDetected() 只看本机 state 目录里
// 有没有 ci.db + logs/server.log，于是这些动词照旧读本机那份陈旧 ledger。
// 实测（2026-12-25，本机 ~/.local/state/pve-ci/ledger.jsonl 残留 12-14 的 v1 run）：
// `pve-ci status --json` 退 0 并打印 5 条早已退休的 run —— agent 会把它当成生产现状。
func TestRetiredVerbsRefusedWhenServerSessionSaved(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PVE_CI_STATE_DIR", t.TempDir())
	t.Setenv("PVE_CI_SERVER", "")
	writeClientSessionFile(t, home, sessionFile{Server: "https://198.51.100.10:8165", Token: "cookie", CSRF: "csrf"})
	// 陈旧本地账本：拒绝路径本来不该读它，但缺这份文件时 status 会走「空账本」分支，
	// 那样没修也只剩 stdout 为空可判；两份都放，断言才只认那条拒绝消息。
	if err := os.WriteFile(filepath.Join(os.Getenv("PVE_CI_STATE_DIR"), "ledger.jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		call func() int
		want string
	}{
		{"status", func() int { return runStatus([]string{"--json"}) }, "pve-ci run list"},
		{"logs", func() int { return runLogs([]string{"--run-id", "20261216T010101-p1-aaaa"}) }, "pve-ci run logs"},
		{"vm destroy", func() int { return runVMDestroy([]string{"--vmid", "950"}) }, "pve-ci reap --server"},
		{"spare provision", func() int { return runSpareProvision(nil) }, "pve-ci run submit"},
		{"reap", func() int { return runReap([]string{"--dry-run", "--config", "/nonexistent-for-test.json"}) }, "pve-ci reap --server"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var code int
			var stdout string
			stderr := captureStderr(t, func() {
				stdout = captureStdout(t, func() { code = tc.call() })
			})
			if code != 30 {
				t.Fatalf("%s exit=%d, want 30 (refused)", tc.name, code)
			}
			if !strings.Contains(stderr, "server 模式") {
				t.Fatalf("%s stderr = %q, want the server-mode refusal", tc.name, stderr)
			}
			if !strings.Contains(stderr, tc.want) {
				t.Fatalf("%s stderr = %q, want it to name %q", tc.name, stderr, tc.want)
			}
			if tc.name == "status" && strings.TrimSpace(stdout) != "" {
				t.Fatalf("status must not emit a JSON frame on refusal, got %q", stdout)
			}
		})
	}
}

// PVE_CI_SERVER 是 agent 侧最常见的接入方式（凭据文件里没有 client.json），它同样说明
// 这台机器对着 server 部署；漏掉这个信号等于给按 env 配好凭据的 agent 留旧路径。
func TestRetiredVerbRefusedWhenServerEnvSet(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PVE_CI_STATE_DIR", t.TempDir())
	t.Setenv("PVE_CI_SERVER", "https://198.51.100.10:8165")
	t.Setenv("PVE_CI_TOKEN", "t_"+"placeholder")

	var code int
	stderr := captureStderr(t, func() { code = runStatus([]string{"--json"}) })
	if code != 30 {
		t.Fatalf("status exit=%d, want 30", code)
	}
	if !strings.Contains(stderr, "server 模式") || !strings.Contains(stderr, "pve-ci run list") {
		t.Fatalf("stderr = %q, want the refusal and the replacement verb", stderr)
	}
}

// 会话文件损坏不能被当成「没登录过」：那样最坏的输入（配置坏掉）反倒回到旧路径。
func TestRetiredVerbRefusedWhenSessionFileCorrupt(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PVE_CI_STATE_DIR", t.TempDir())
	t.Setenv("PVE_CI_SERVER", "")
	if err := os.MkdirAll(filepath.Join(home, ".config", "pve-ci"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".config", "pve-ci", "client.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !clientSessionPresent() {
		t.Fatal("clientSessionPresent() = false with a corrupt session file, want fail-closed true")
	}
	var code int
	stderr := captureStderr(t, func() { code = runStatus([]string{"--json"}) })
	if code != 30 || !strings.Contains(stderr, "server 模式") {
		t.Fatalf("status exit=%d stderr=%q, want 30 with the refusal", code, stderr)
	}
}

// 反例必须守住：纯 v1 单机部署（没登录过 server、本机也没有 server 状态目录）不能被拒，
// 否则这次收口会把唯一还在用 v1 动词的用户一起挡掉。
func TestV1VerbsStillRunWithoutServerSignals(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PVE_CI_STATE_DIR", t.TempDir())
	t.Setenv("PVE_CI_SERVER", "")
	if clientSessionPresent() {
		t.Fatal("clientSessionPresent() = true on a clean workstation")
	}
	if serverDeploymentDetected() {
		t.Fatal("serverDeploymentDetected() = true with no server state dir and no session")
	}

	// server 字段为空（登出后残留、或手工写的空文件）也不算接入过 server。
	writeClientSessionFile(t, home, sessionFile{Server: "   "})
	if clientSessionPresent() {
		t.Fatal("clientSessionPresent() = true with an empty server field")
	}
	if serverDeploymentDetected() {
		t.Fatal("serverDeploymentDetected() = true with a blank server field")
	}
}

// v1 的 `run` 不只是读错账本：它会按本机 config 直连宿主 clone VM，绕开 server 的归属视图与
// 车道记账（控制器本机也可能被这样双占）。所以它必须一起失败关闭，并留 `--local` 这条退路——
// 与 `reap --local` 同一个口径。
func TestRunLocalRefusedInServerDeployment(t *testing.T) {
	home := t.TempDir()
	state := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PVE_CI_STATE_DIR", state)
	t.Setenv("PVE_CI_SERVER", "")
	writeClientSessionFile(t, home, sessionFile{Server: "https://198.51.100.10:8165", Token: "cookie"})

	// 拒绝必须发生在读配置/连宿主之前：用一份不存在的 config，若真往下走会报 config 错误。
	var code int
	var stdout string
	stderr := captureStderr(t, func() {
		stdout = captureStdout(t, func() {
			code = runMain([]string{"--ci-file", "/nonexistent-ci.json", "--config", "/nonexistent-cfg.json"})
		})
	})
	if code != 30 {
		t.Fatalf("run exit=%d, want 30 (refused)", code)
	}
	if !strings.Contains(stderr, "server 模式") || !strings.Contains(stderr, "run submit") {
		t.Fatalf("stderr = %q, want the refusal naming `run submit`", stderr)
	}
	if strings.TrimSpace(stdout) != "" {
		t.Fatalf("run must not emit a verdict frame on refusal, got %q", stdout)
	}

	// --local 是显式退路：加了它就不再走拒绝分支（这里落到 config 打不开，证明没有拒）。
	localErr := captureStderr(t, func() {
		code = runMain([]string{"--local", "--ci-file", "/nonexistent-ci.json", "--config", "/nonexistent-cfg.json"})
	})
	if strings.Contains(localErr, "server 模式下不可用") {
		t.Fatalf("run --local still refused: %q", localErr)
	}
	if code == 0 {
		t.Fatal("run --local exit=0 without any config, want the config-load failure")
	}

	// 纯 v1 单机（没会话、没宿主标记）不受影响。
	if err := os.Remove(filepath.Join(home, ".config", "pve-ci", "client.json")); err != nil {
		t.Fatal(err)
	}
	v1Err := captureStderr(t, func() {
		code = runMain([]string{"--ci-file", "/nonexistent-ci.json", "--config", "/nonexistent-cfg.json"})
	})
	if strings.Contains(v1Err, "server 模式下不可用") {
		t.Fatalf("v1-only machine got refused: %q", v1Err)
	}
}

// 提示类动词（preflight/audit/spare status/template verify）在同一台工作站上也必须提示
// 「这里看的是本机/宿主直连状态」，否则 agent 会把宿主直连结论当成 server 队列。
func TestServerModeLedgerHintFiresOnWorkstationWithSession(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PVE_CI_STATE_DIR", t.TempDir())
	t.Setenv("PVE_CI_SERVER", "")
	writeClientSessionFile(t, home, sessionFile{Server: "https://198.51.100.10:8165", Token: "cookie"})

	got := captureStderr(t, func() { printServerModeLedgerHint("preflight") })
	if !strings.Contains(got, "v3 server 模式") || !strings.Contains(got, "pve-ci run list") {
		t.Fatalf("hint on workstation with session = %q, want server-mode guidance", got)
	}
}

// 拒绝提示给的 v1 逃生门必须包含 server 不可达时也能走的那条路：在线 `pve-ci logout`
// 在 server 挂掉时退 20 且按设计保留会话文件（实测 2026-12-27 控制器宿主失联），
// 只提它等于在最需要逃生的时候指了一条死路。
func TestRetiredVerbRefusalMentionsOfflineLogout(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PVE_CI_STATE_DIR", t.TempDir())
	t.Setenv("PVE_CI_SERVER", "")
	writeClientSessionFile(t, home, sessionFile{Server: "https://198.51.100.10:8165", Token: "cookie"})

	stderr := captureStderr(t, func() { _ = runVMDestroy([]string{"--vmid", "950"}) })
	if !strings.Contains(stderr, "logout --offline") {
		t.Fatalf("refusal = %q, want it to point at logout --offline", stderr)
	}
}
