package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/version"
)

// 一期部署里唯一的生产告警是 systemd 的 OnFailure（单元失败才记一行 journal），
// 服务端自己报的 degraded、以及「今晚的备份到底成没成」都没人看。watch 把这两件事
// 变成一次带退出码的巡检，异常时按 PVE_CI_ALERT_CMD 投递，由 timer 定期跑。

// readyzBody 造 /readyz 响应；contract 为空表示服务端没这个字段（旧版本）。
// 健康用例传 version.ContractVersion：契约号会随发布递增，写死会让这些用例在下一次
// bump 时静默变成「契约不一致」的用例。
func readyzBody(status string, degraded bool, contract string, ver string) string {
	extra := ""
	if contract != "" {
		extra = `,"version":"` + ver + `","contract":"` + contract + `"`
	}
	return `{"status":"` + status + `","degraded":` + boolLit(degraded) + extra + `}`
}

func boolLit(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// freshBackups 建一个 backup.sh 形状的备份目录：sets/<时间戳>/ 若干份。
func freshBackups(t *testing.T, age time.Duration) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "backups")
	set := filepath.Join(dir, "sets", "2026-12-24T033000Z")
	if err := os.MkdirAll(set, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(set, "ci.db"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().Add(-age)
	if err := os.Chtimes(set, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	return dir
}

// touchMarker 返回一条「投递即落文件」的告警命令与那个文件的路径（不引 shell 依赖）。
func touchMarker(t *testing.T) (cmd string, marker string) {
	t.Helper()
	touch, err := exec.LookPath("touch")
	if err != nil {
		t.Skipf("touch not found: %v", err)
	}
	marker = filepath.Join(t.TempDir(), "alerted")
	return touch + " " + marker, marker
}

func TestWatchHealthyExitsZeroAndDoesNotAlert(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, jsonHandler(readyzBody("ready", false, version.ContractVersion, "0.1.0")))
	cmd, marker := touchMarker(t)
	t.Setenv("PVE_CI_ALERT_CMD", cmd)
	var code int
	out := captureStdout(t, func() {
		code = runWatch([]string{"--server", rs.url(), "--backups", freshBackups(t, time.Minute)})
	})
	if code != 0 {
		t.Fatalf("exit = %d, want 0\n%s", code, out)
	}
	if !strings.Contains(out, `"ok": true`) {
		t.Fatalf("stdout = %q, want ok true", out)
	}
	if !strings.Contains(out, `"findings": []`) {
		t.Fatalf("stdout = %q, want an empty findings array", out)
	}
	if _, serr := os.Stat(marker); serr == nil {
		t.Fatal("healthy run must not deliver an alert")
	}
}

// degradedReason 由服务端算好（含脱敏），巡检必须把它带进 finding：
// 告警通道没配时 journal 里那一行就是唯一线索，只写 "degraded=true" 等于让人再去翻审计。
func TestWatchDegradedFindingCarriesReason(t *testing.T) {
	isolateClientEnv(t)
	reason := "QmList: ssh qm-list failed: exit status 255 (stderr: Timeout, server [REDACTED-IP] not responding.)"
	rs := startRec(t, jsonHandler(`{"status":"ready","degraded":true,"degradedReason":"`+reason+
		`","version":"0.1.3","contract":"`+version.ContractVersion+`"}`))
	var code int
	out := captureStdout(t, func() {
		code = runWatch([]string{"--server", rs.url(), "--backups", freshBackups(t, time.Minute)})
	})
	if code != 20 {
		t.Fatalf("exit = %d, want 20\n%s", code, out)
	}
	// 必须落在 degraded 这条 finding 的 detail 里：整段 JSON 本来就带 server.degradedReason，
	// 只断言「输出里含有」会被那份字段蒙过去（变异验证过）。
	var doc struct {
		Findings []struct {
			Code   string `json:"code"`
			Level  string `json:"level"`
			Detail string `json:"detail"`
		} `json:"findings"`
	}
	if jerr := json.Unmarshal([]byte(out), &doc); jerr != nil {
		t.Fatalf("stdout is not the watch JSON: %v\n%s", jerr, out)
	}
	var detail string
	for _, f := range doc.Findings {
		if f.Code == "degraded" {
			detail = f.Detail
		}
	}
	if detail == "" {
		t.Fatalf("stdout = %q, want a degraded finding", out)
	}
	if !strings.Contains(detail, "not responding") {
		t.Fatalf("degraded finding detail = %q, want it to carry the server's reason", detail)
	}
}

func TestWatchReportsDegradedAndAlerts(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, jsonHandler(readyzBody("ready", true, version.ContractVersion, "0.1.0")))
	cmd, marker := touchMarker(t)
	t.Setenv("PVE_CI_ALERT_CMD", cmd)
	var code int
	out := captureStdout(t, func() {
		code = runWatch([]string{"--server", rs.url(), "--backups", freshBackups(t, time.Minute)})
	})
	if code != 20 {
		t.Fatalf("exit = %d, want 20\n%s", code, out)
	}
	if !strings.Contains(out, `"code": "degraded"`) {
		t.Fatalf("stdout = %q, want a degraded finding", out)
	}
	if !strings.Contains(out, `"alerted": true`) {
		t.Fatalf("stdout = %q, want alerted true", out)
	}
	if _, serr := os.Stat(marker); serr != nil {
		t.Fatalf("alert command was not run: %v", serr)
	}
}

// 没有 PVE_CI_ALERT_CMD 时也要留下可见的痕迹：systemd 会收走 stdout/stderr 进 journal，
// 所以异常必须同时体现在 JSON 与非零退出码上（OnFailure 靠退出码触发）。
// 但 JSON 不能谎称已投递——运维按 alerted 判断通道是否真的把消息送出去了。
func TestWatchWithoutAlertCmdStillFails(t *testing.T) {
	isolateClientEnv(t)
	t.Setenv("PVE_CI_ALERT_CMD", "")
	rs := startRec(t, jsonHandler(readyzBody("ready", true, version.ContractVersion, "0.1.0")))
	var code int
	var stdout string
	stderr := captureStderr(t, func() {
		stdout = captureStdout(t, func() {
			code = runWatch([]string{"--server", rs.url(), "--backups", freshBackups(t, time.Minute)})
		})
	})
	if code != 20 {
		t.Fatalf("exit = %d, want 20", code)
	}
	if !strings.Contains(stderr, "degraded") {
		t.Fatalf("stderr = %q, want the finding named", stderr)
	}
	if !strings.Contains(stdout, `"alerted": false`) {
		t.Fatalf("stdout = %q, want alerted false when no channel is configured", stdout)
	}
	if !strings.Contains(stdout, `"channel": "none"`) {
		t.Fatalf("stdout = %q, want the missing channel stated", stdout)
	}
}

func TestWatchNotReadyIsFailure(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"code":"not_ready","message":"store unavailable"}`))
	})
	var code int
	out := captureStdout(t, func() {
		code = runWatch([]string{"--server", rs.url(), "--backups", freshBackups(t, time.Minute)})
	})
	if code != 20 {
		t.Fatalf("exit = %d, want 20\n%s", code, out)
	}
	if !strings.Contains(out, `"code": "not_ready"`) {
		t.Fatalf("stdout = %q, want not_ready finding", out)
	}
}

func TestWatchServerUnreachableIsFailure(t *testing.T) {
	isolateClientEnv(t)
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := dead.URL
	dead.Close()
	var code int
	out := captureStdout(t, func() {
		code = runWatch([]string{"--server", url, "--backups", freshBackups(t, time.Minute)})
	})
	if code != 20 {
		t.Fatalf("exit = %d, want 20\n%s", code, out)
	}
	if !strings.Contains(out, `"code": "server_unreachable"`) {
		t.Fatalf("stdout = %q, want server_unreachable finding", out)
	}
}

// 备份集过期是「静默失去恢复能力」，必须比 run 失败更早被发现。
func TestWatchStaleBackupIsFailure(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, jsonHandler(readyzBody("ready", false, version.ContractVersion, "0.1.0")))
	var code int
	out := captureStdout(t, func() {
		code = runWatch([]string{"--server", rs.url(), "--backups", freshBackups(t, 48*time.Hour), "--max-age", "26h"})
	})
	if code != 20 {
		t.Fatalf("exit = %d, want 20\n%s", code, out)
	}
	if !strings.Contains(out, `"code": "backup_stale"`) {
		t.Fatalf("stdout = %q, want backup_stale finding", out)
	}
	if !strings.Contains(out, `"backupAgeSeconds"`) {
		t.Fatalf("stdout = %q, want the age reported", out)
	}
}

func TestWatchMissingBackupDirIsFailure(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, jsonHandler(readyzBody("ready", false, version.ContractVersion, "0.1.0")))
	var code int
	out := captureStdout(t, func() {
		code = runWatch([]string{"--server", rs.url(), "--backups", filepath.Join(t.TempDir(), "nope")})
	})
	if code != 20 {
		t.Fatalf("exit = %d, want 20\n%s", code, out)
	}
	if !strings.Contains(out, `"code": "backup_missing"`) {
		t.Fatalf("stdout = %q, want backup_missing finding", out)
	}
}

// 契约号不一致只在输出里记一条 warn：工作站用新 CLI 打旧 server 是升级期的正常状态，
// 不该变成告警风暴；但它必须可见。
func TestWatchContractMismatchIsWarningOnly(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, jsonHandler(readyzBody("ready", false, "9", "0.9.0")))
	var code int
	out := captureStdout(t, func() {
		code = runWatch([]string{"--server", rs.url(), "--backups", freshBackups(t, time.Minute)})
	})
	if code != 0 {
		t.Fatalf("exit = %d, want 0\n%s", code, out)
	}
	if !strings.Contains(out, `"code": "contract_mismatch"`) || !strings.Contains(out, `"level": "warn"`) {
		t.Fatalf("stdout = %q, want a warn-level contract_mismatch", out)
	}
}

// 旧 server 的 /readyz 没有 version/contract 字段：不能因此判故障。
func TestWatchOldServerWithoutContractFieldIsHealthy(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, jsonHandler(`{"status":"ready","degraded":false}`))
	var code int
	out := captureStdout(t, func() {
		code = runWatch([]string{"--server", rs.url(), "--backups", freshBackups(t, time.Minute)})
	})
	if code != 0 {
		t.Fatalf("exit = %d, want 0\n%s", code, out)
	}
	if strings.Contains(out, "contract_mismatch") {
		t.Fatalf("stdout = %q, want no contract finding when the server does not report one", out)
	}
}

// 告警要去重：同一故障每 5 分钟跑一次，不能投递几十次。--repeat 0 用于排障时强制每次投递。
func TestWatchAlertIsDedupedThenRepeated(t *testing.T) {
	isolateClientEnv(t)
	cmd, _ := touchMarker(t)
	t.Setenv("PVE_CI_ALERT_CMD", cmd)
	rs := startRec(t, jsonHandler(readyzBody("ready", true, version.ContractVersion, "0.1.0")))
	backups := freshBackups(t, time.Minute)
	var first, second, third int
	firstOut := captureStdout(t, func() {
		first = runWatch([]string{"--server", rs.url(), "--backups", backups})
	})
	secondOut := captureStdout(t, func() {
		second = runWatch([]string{"--server", rs.url(), "--backups", backups})
	})
	thirdOut := captureStdout(t, func() {
		third = runWatch([]string{"--server", rs.url(), "--backups", backups, "--repeat", "0"})
	})
	if first != 20 || second != 20 || third != 20 {
		t.Fatalf("exits = %d/%d/%d, want 20 each\n%s\n%s\n%s", first, second, third, firstOut, secondOut, thirdOut)
	}
	if !strings.Contains(firstOut, `"alerted": true`) {
		t.Fatalf("first run = %q, want alerted true", firstOut)
	}
	if !strings.Contains(secondOut, `"alerted": false`) {
		t.Fatalf("second run = %q, want alerted false (deduped)", secondOut)
	}
	if !strings.Contains(thirdOut, `"alerted": true`) {
		t.Fatalf("--repeat 0 run = %q, want alerted true", thirdOut)
	}
}

// 恢复健康后状态要翻回 ok：否则下一次故障会被当成「已经在告警中」而静音。
func TestWatchResetsStateWhenHealthyAgain(t *testing.T) {
	isolateClientEnv(t)
	backups := freshBackups(t, time.Minute)
	bad := startRec(t, jsonHandler(readyzBody("ready", true, version.ContractVersion, "0.1.0")))
	good := startRec(t, jsonHandler(readyzBody("ready", false, version.ContractVersion, "0.1.0")))
	t.Setenv("PVE_CI_ALERT_CMD", "")
	captureStdout(t, func() { _ = runWatch([]string{"--server", bad.url(), "--backups", backups}) })
	var code int
	out := captureStdout(t, func() {
		code = runWatch([]string{"--server", good.url(), "--backups", backups})
	})
	if code != 0 {
		t.Fatalf("exit = %d, want 0\n%s", code, out)
	}
	statePath := defaultWatchStatePath()
	b, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("state file: %v", err)
	}
	if !strings.Contains(string(b), `"lastStatus": "ok"`) {
		t.Fatalf("state = %q, want lastStatus ok", strings.ReplaceAll(string(b), "\n", " "))
	}
}

func TestWatchRejectsNegativeMaxAge(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, nil)
	var code int
	captureStderr(t, func() {
		code = runWatch([]string{"--server", rs.url(), "--backups", filepath.Join(t.TempDir(), "nope"), "--max-age", "-1h"})
	})
	if code != 30 {
		t.Fatalf("exit = %d, want 30", code)
	}
	if len(rs.requests()) != 0 {
		t.Fatalf("requests = %v, want none", rs.requests())
	}
}

// 单元里跑 watch 时以 pve-ci 系统用户身份执行，没有登录会话。此时 PVE_CI_SERVER 是唯一
// 地址来源；两个都没有就要报「该配什么」，不能退化成「先 pve-ci login」——运维照着提示
// 去交互登录，等于把凭据塞进定时任务，而 /readyz 本来不需要任何凭据。
func TestWatchWithoutServerNamesTheConfigKnob(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	t.Setenv("PVE_CI_SERVER", "")
	t.Setenv("PVE_CI_TOKEN", "")
	t.Setenv("PVE_CI_ALERT_CMD", "")
	t.Setenv("PVE_CI_CACERT", "")
	code, stdout := 0, ""
	captureStderr(t, func() {
		stdout = captureStdout(t, func() {
			code = runWatch([]string{"--backups", filepath.Join(home, "no-backups"), "--max-age", "0"})
		})
	})
	if code != 20 {
		t.Fatalf("退出码 %d，期望 20（没有地址来源不是「巡检通过」）\n%s", code, stdout)
	}
	if !strings.Contains(stdout, "PVE_CI_SERVER") {
		t.Errorf("findings 没点名 PVE_CI_SERVER，journal 里看不出该配什么：%s", stdout)
	}
	if strings.Contains(stdout, "pve-ci login") {
		t.Errorf("提示让人去交互登录，定时任务里既做不到也不该做：%s", stdout)
	}
}

// 没有投递通道时，健康巡检看起来一切正常，而真出事那天什么都出不了这台机器。
// 默认不加 findings（否则「findings 为空即健康」这个读法被破坏、去重逻辑也会被牵动），
// 但部署时必须能一句话把它变成硬失败：--require-channel。
func TestWatchRequireChannelFailsWhenNoDelivery(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, jsonHandler(readyzBody("ready", false, version.ContractVersion, "0.1.0")))
	t.Setenv("PVE_CI_ALERT_CMD", "")
	var code int
	out := captureStdout(t, func() {
		code = runWatch([]string{"--server", rs.url(), "--backups", freshBackups(t, time.Minute),
			"--require-channel"})
	})
	if code != 20 {
		t.Fatalf("退出码 %d，期望 20（部署期要求通道就必须失败关闭）\n%s", code, out)
	}
	if !strings.Contains(out, "alert_channel_missing") {
		t.Errorf("findings 缺少 alert_channel_missing：%s", out)
	}
}

func TestWatchRequireChannelPassesWhenDeliverySet(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, jsonHandler(readyzBody("ready", false, version.ContractVersion, "0.1.0")))
	cmd, _ := touchMarker(t)
	t.Setenv("PVE_CI_ALERT_CMD", cmd)
	var code int
	out := captureStdout(t, func() {
		code = runWatch([]string{"--server", rs.url(), "--backups", freshBackups(t, time.Minute),
			"--require-channel"})
	})
	if code != 0 {
		t.Fatalf("退出码 %d，期望 0\n%s", code, out)
	}
	if strings.Contains(out, "alert_channel_missing") {
		t.Errorf("已配通道却报了缺通道：%s", out)
	}
}

// 不带旗标时行为不变：健康仍是 findings 空数组、退出 0。
func TestWatchWithoutRequireChannelStaysQuiet(t *testing.T) {
	isolateClientEnv(t)
	rs := startRec(t, jsonHandler(readyzBody("ready", false, version.ContractVersion, "0.1.0")))
	t.Setenv("PVE_CI_ALERT_CMD", "")
	var code int
	out := captureStdout(t, func() {
		code = runWatch([]string{"--server", rs.url(), "--backups", freshBackups(t, time.Minute)})
	})
	if code != 0 {
		t.Fatalf("退出码 %d，期望 0（默认不因缺通道判故障）\n%s", code, out)
	}
	if !strings.Contains(out, `"findings": []`) {
		t.Errorf("默认行为变了，findings 不再为空：%s", out)
	}
}
