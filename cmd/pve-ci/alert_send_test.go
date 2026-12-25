package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// alert-send 的取向：投递目标只从文件读（--url-file / 环境变量），**不提供 --url**。
// 企微机器人这类通道的 URL 自带 key，走 argv 就会进 `ps` 与 journal；watch.env.example
// 那条 curl 示例正是这个坑。这条守卫防的是以后有人为了「方便」把旗标加回来。
func TestAlertSendHasNoURLFlag(t *testing.T) {
	fs := newAlertSendFlags()
	if fs.Lookup("url") != nil {
		t.Fatal("alert-send 不能提供 --url：凭据会进进程列表与日志，只能走 --url-file")
	}
	if fs.Lookup("url-file") == nil {
		t.Fatal("alert-send 必须有 --url-file")
	}
}

func writeURLFile(t *testing.T, url string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "alert-webhook.url")
	if err := os.WriteFile(p, []byte("# 投递目标（含 key，属凭据）\n"+url+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// alertFakeKey 是投递 URL 上的假 key：按仓库约定运行时拼接（GitGuardian 不认
// .gitleaks.toml 的 allowlist，字面量写假凭据会在公开仓库上再报一轮）。
func alertFakeKey() string { return "Qd8" + "Rf2" + "Xk5" + "Ln9Yt3" }

const watchAlertJSON = `{"checkedAt":"2026-12-25T12:00:00Z","ok":false,` +
	`"findings":[{"code":"backup_missing","level":"fail","detail":"最新备份集已超过 26h"},` +
	`{"code":"degraded","level":"fail","detail":"worker \"degraded\""}],` +
	`"alerted":false,"server":{"status":"degraded","degraded":true,"version":"0.1.1","contract":"3"},` +
	`"summary":"pve-ci watch: backup_missing, degraded","channel":"cmd"}`

// json 形态：原文照投，运维在值班系统那边按 watch 的字段自己取。
func TestAlertSendJSONPassthrough(t *testing.T) {
	var got string
	var ctype string
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = string(b)
		ctype = r.Header.Get("Content-Type")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer sink.Close()

	old := stdinReader
	stdinReader = strings.NewReader(watchAlertJSON)
	defer func() { stdinReader = old }()

	rc := runAlertSend([]string{"--url-file", writeURLFile(t, sink.URL), "--format", "json"})
	if rc != 0 {
		t.Fatalf("exit = %d, want 0", rc)
	}
	if ctype != "application/json" {
		t.Errorf("Content-Type = %q", ctype)
	}
	if got != watchAlertJSON {
		t.Errorf("正文应原样透传，got %s", got)
	}
}

// wecom 形态：必须包成 msgtype/markdown，并把 summary 与每条 finding 带上；
// 企微的 markdown 正文有长度上限，超限要按 rune 截断而不是切坏中文。
func TestAlertSendWecomPayload(t *testing.T) {
	var got map[string]any
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got)
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer sink.Close()

	old := stdinReader
	stdinReader = strings.NewReader(watchAlertJSON)
	defer func() { stdinReader = old }()

	rc := runAlertSend([]string{"--url-file", writeURLFile(t, sink.URL), "--format", "wecom"})
	if rc != 0 {
		t.Fatalf("exit = %d, want 0", rc)
	}
	if got["msgtype"] != "markdown" {
		t.Fatalf("msgtype = %v, want markdown", got["msgtype"])
	}
	md, _ := got["markdown"].(map[string]any)
	content, _ := md["content"].(string)
	for _, want := range []string{"backup_missing", "degraded", "最新备份集", "0.1.1"} {
		if !strings.Contains(content, want) {
			t.Errorf("正文缺少 %q：%s", want, content)
		}
	}
	if len(content) > 4000 {
		t.Errorf("企微 markdown 正文超上限：%d 字节", len(content))
	}
}

// 长正文按 rune 截断：切在半个汉字上会出乱码，值班系统里读成「故陈」这种字比不截更糟。
func TestAlertSendWecomTruncatesOnRune(t *testing.T) {
	var raw string
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		raw = string(b)
		_, _ = w.Write([]byte(`{"errcode":0}`))
	}))
	defer sink.Close()

	long := strings.Repeat("超长故障描述", 3000) // 36000 字节，远超上限
	big, _ := json.Marshal(map[string]any{
		"ok": false, "summary": "pve-ci watch: infra", "channel": "cmd",
		"findings": []map[string]any{{"code": "x", "level": "fail", "detail": long}},
	})
	old := stdinReader
	stdinReader = strings.NewReader(string(big))
	defer func() { stdinReader = old }()

	if rc := runAlertSend([]string{"--url-file", writeURLFile(t, sink.URL), "--format", "wecom"}); rc != 0 {
		t.Fatalf("exit = %d, want 0", rc)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("投递的不是合法 JSON: %v", err)
	}
	content := got["markdown"].(map[string]any)["content"].(string)
	if len(content) > 4000 {
		t.Errorf("未截断：%d 字节", len(content))
	}
	if !utf8.ValidString(content) {
		t.Error("截断切到了 rune 中间")
	}
}

// 企微的机器人被删掉/URL 里的 key 失效时，HTTP 仍是 200，靠 body 里的 errcode 判失败。
// 只看状态码会把「没人收得到」记成已投递——watch 随即更新去重时间，这条故障从此静音。
func TestAlertSendTreatsWecomErrcodeAsFailure(t *testing.T) {
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"errcode":93000,"errmsg":"invalid webhook url"}`))
	}))
	defer sink.Close()

	old := stdinReader
	stdinReader = strings.NewReader(watchAlertJSON)
	defer func() { stdinReader = old }()

	out := captureStderr(t, func() {
		rc := runAlertSend([]string{"--url-file", writeURLFile(t, sink.URL), "--format", "wecom"})
		if rc != 20 {
			t.Errorf("exit = %d, want 20（infra 类失败，不能算投成功）", rc)
		}
	})
	if !strings.Contains(out, "93000") {
		t.Errorf("报错要带通道返回的 errcode，got %s", out)
	}
}

// 失败信息里不能出现投递 URL：企微那类通道的 key 就在 URL 上，
// 而 watch 会把投递错误原样写进 journal。两条失败路径都要管：
// 通道返回非 2xx，以及 Go 的 http 客户端把**完整请求 URL（含 query）**写进错误串的连接失败。
func TestAlertSendFailureOmitsURL(t *testing.T) {
	key := alertFakeKey()

	old := stdinReader
	defer func() { stdinReader = old }()

	// 1) 非 2xx
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	u := sink.URL + "/services/send?access_token=" + key
	stdinReader = strings.NewReader(watchAlertJSON)
	out := captureStderr(t, func() {
		if rc := runAlertSend([]string{"--url-file", writeURLFile(t, u)}); rc == 0 {
			t.Error("5xx 必须失败")
		}
	})
	sink.Close()
	if strings.Contains(out, key) {
		t.Errorf("非 2xx 分支泄露了 URL 上的凭据：%s", out)
	}

	// 2) 连不上：Go 会把**完整请求 URL** 写进错误串（`Post "http://host/send?access_token=KEY": …`）。
	// 这里必须用主机名而不是 IP：CLI 的统一脱敏只盖得住 IP，真通道（qyapi.weixin.qq.com 之类）
	// 的 key 就靠 alertScrub 这一层挡。
	stdinReader = strings.NewReader(watchAlertJSON)
	out = captureStderr(t, func() {
		if rc := runAlertSend([]string{"--url-file", writeURLFile(t, "http://alert-send.invalid/send?access_token="+key), "--timeout", "5s"}); rc == 0 {
			t.Error("连不上必须失败")
		}
	})
	if strings.Contains(out, key) {
		t.Errorf("连接失败分支泄露了 URL 上的凭据：%s", out)
	}
	// 本 CLI 的统一出口会把主机名/路径整段脱敏成 [REDACTED-HOST]，所以这里只能断言
	// 「既没漏 key、也说明了是哪一步失败」，主机名不由这条命令负责回显。
	if !strings.Contains(out, "投递失败") {
		t.Errorf("要说明是投递环节失败：%s", out)
	}
}

func TestAlertSendConfigErrors(t *testing.T) {
	old := stdinReader
	stdinReader = strings.NewReader(watchAlertJSON)
	defer func() { stdinReader = old }()

	missing := filepath.Join(t.TempDir(), "nope.url")
	out := captureStderr(t, func() {
		if rc := runAlertSend([]string{"--url-file", missing}); rc != 30 {
			t.Errorf("缺 URL 文件 exit = %d, want 30", rc)
		}
	})
	if !strings.Contains(out, "nope.url") {
		t.Errorf("要点名缺的是哪个文件：%s", out)
	}

	// 空 stdin：命令没读 stdin 就等于投了个空正文还报成功，这正是 watch.env.example 警告的用法。
	empty := filepath.Join(t.TempDir(), "empty.url")
	if err := os.WriteFile(empty, []byte("https://example.test/hook\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdinReader = strings.NewReader("   \n")
	out = captureStderr(t, func() {
		if rc := runAlertSend([]string{"--url-file", empty}); rc != 30 {
			t.Errorf("空输入 exit = %d, want 30", rc)
		}
	})
	if !strings.Contains(out, "stdin") {
		t.Errorf("要说清「投递命令必须读 stdin」：%s", out)
	}

	// 不是 JSON 的输入别往通道上扔：值班系统会收到一坨没法解析的正文。
	stdinReader = strings.NewReader("server is down, please check")
	out = captureStderr(t, func() {
		if rc := runAlertSend([]string{"--url-file", empty}); rc != 30 {
			t.Errorf("非 JSON 输入 exit = %d, want 30", rc)
		}
	})
	if !strings.Contains(out, "JSON") {
		t.Errorf("要说明输入不是 JSON：%s", out)
	}

	stdinReader = strings.NewReader(watchAlertJSON)
	if rc := runAlertSend([]string{"--url-file", empty, "--format", "wechat"}); rc == 0 {
		t.Error("未知 --format 必须失败")
	} else if rc != 30 {
		t.Errorf("exit = %d, want 30", rc)
	}
}

// 非 http(s) 的目标（file:// 之类）直接拒：投递命令是 root 装的服务在跑。
func TestAlertSendRejectsNonHTTPScheme(t *testing.T) {
	old := stdinReader
	stdinReader = strings.NewReader(watchAlertJSON)
	defer func() { stdinReader = old }()

	p := filepath.Join(t.TempDir(), "bad.url")
	if err := os.WriteFile(p, []byte("file:///etc/passwd\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := captureStderr(t, func() {
		if rc := runAlertSend([]string{"--url-file", p}); rc != 30 {
			t.Errorf("exit = %d, want 30", rc)
		}
	})
	if !strings.Contains(out, "http") {
		t.Errorf("要说明只接受 http/https：%s", out)
	}
}

// alertScrub 自己得能擦掉 query 上的凭据，同时保留 scheme://host 供定位——
// 这层是「输出出口脱敏」之外的第二道：单测直接钉它，否则将来接了不回显主机的
// 出口就没人挡得住 key 进 journal。
func TestAlertScrubKeepsHostHidesQuery(t *testing.T) {
	key := alertFakeKey()
	u := "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=" + key
	msg := `Post "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=` + key + `": dial tcp: i/o timeout`
	got := alertScrub(msg, u)
	if strings.Contains(got, key) {
		t.Errorf("没擦掉 URL 上的凭据：%s", got)
	}
	if !strings.Contains(got, "https://qyapi.weixin.qq.com") {
		t.Errorf("要保留 scheme://host 才知道投到哪个通道：%s", got)
	}
	if strings.Contains(got, "/cgi-bin/webhook/send") {
		t.Errorf("path 也可能含标识，一并收掉：%s", got)
	}
}

// 投递出去的正文字段必须过与本 CLI 出口同一套脱敏：仓库政策是「主机地址、MAC、SID、token、
// 口令不会原样落盘或回显」，而 watch 的 finding detail 里就带着内网地址（`server_unreachable`
// 会写控制器的内网地址）。把它原样投给云上 IM 等于开了第二条外泄通道。
func TestAlertSendRedactsOutboundBody(t *testing.T) {
	var raw string
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		raw = string(b)
		_, _ = w.Write([]byte(`{"errcode":0}`))
	}))
	defer sink.Close()

	payload := `{"ok":false,"summary":"pve-ci watch: server_unreachable","findings":[` +
		`{"code":"server_unreachable","level":"fail","detail":"Get \"https://198.51.100.7:8165/readyz\" 失败 on pve-node-1.internal"}]}`
	old := stdinReader
	stdinReader = strings.NewReader(payload)
	defer func() { stdinReader = old }()

	for _, format := range []string{"json", "wecom"} {
		raw = ""
		stdinReader = strings.NewReader(payload) // 每轮都要新 reader：上一轮已经把流读空了
		if rc := runAlertSend([]string{"--url-file", writeURLFile(t, sink.URL), "--format", format}); rc != 0 {
			t.Fatalf("%s: exit = %d, want 0", format, rc)
		}
		for _, leak := range []string{"198.51.100.7", "pve-node-1.internal"} {
			if strings.Contains(raw, leak) {
				t.Errorf("%s 形态把 %q 原样投出去了：%s", format, leak, raw)
			}
		}
		if !strings.Contains(raw, "REDACTED") {
			t.Errorf("%s 形态没有脱敏痕迹：%s", format, raw)
		}
		if !strings.Contains(raw, "server_unreachable") {
			t.Errorf("%s 形态把结论本身也擦了，运维没法判断：%s", format, raw)
		}
	}
}
