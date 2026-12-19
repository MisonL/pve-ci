package main

import (
	"bytes"
	"flag"
	"strings"
	"testing"
)

// --token 的默认值此前取自 PVE_CI_TOKEN 环境变量。Go 的 flag 包会把默认值写进
// usage 文本，于是任何 `--help` 或旗标拼错都会把管理员 PAT 打进终端记录、
// CI 日志和工单。旗标默认值必须留空，回落放到用的时候做。
func TestPatFlagDefaultDoesNotLeakTokenIntoUsage(t *testing.T) {
	const secret = "pvepat_live_ABCDEF0123456789"
	t.Setenv("PVE_CI_TOKEN", secret)
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	var buf bytes.Buffer
	fs.SetOutput(&buf)
	p := patFlag(fs)
	if *p != "" {
		t.Fatalf("flag default must be empty, got %q", *p)
	}
	if def := fs.Lookup("token").DefValue; def != "" {
		t.Fatalf("DefValue must be empty, got %q", def)
	}
	fs.PrintDefaults()
	if strings.Contains(buf.String(), secret) {
		t.Fatalf("usage text leaked the PAT: %s", buf.String())
	}
}

// PAT 与 session cookie 不能同时发：服务端收到两者直接 400 dual_credentials。
// 登录之后想改用 --token 的用户必然撞上这个错误。
func TestClientConfigDropsSessionCookieWhenPATPresent(t *testing.T) {
	t.Setenv("PVE_CI_TOKEN", "")
	sess := sessionFile{Token: "cookie-token", CSRF: "csrf-token", CACert: "/ca.pem"}
	cfg, err := clientConfig(sess, "https://server.invalid", "", "pvepat_flag")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Bearer != "pvepat_flag" {
		t.Fatalf("bearer = %q, want pvepat_flag", cfg.Bearer)
	}
	if cfg.Token != "" || cfg.CSRF != "" {
		t.Fatalf("PAT and session cookie must not be sent together: token=%q csrf=%q", cfg.Token, cfg.CSRF)
	}
	if cfg.CACert != "/ca.pem" {
		t.Fatalf("cacert = %q, want /ca.pem", cfg.CACert)
	}
}

// 环境变量里的 PAT 也要压掉 session cookie（此前 loadSession 清了 token 但没清 CSRF）。
func TestClientConfigEnvPATDropsSessionCookie(t *testing.T) {
	t.Setenv("PVE_CI_TOKEN", "pvepat_env")
	cfg, err := clientConfig(sessionFile{Token: "cookie-token", CSRF: "csrf-token"}, "https://server.invalid", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Bearer != "pvepat_env" {
		t.Fatalf("bearer = %q, want pvepat_env", cfg.Bearer)
	}
	if cfg.Token != "" || cfg.CSRF != "" {
		t.Fatalf("PAT and session cookie must not be sent together: token=%q csrf=%q", cfg.Token, cfg.CSRF)
	}
}

// 两者都没有：沿用 session cookie。
func TestClientConfigKeepsSessionWhenNoPAT(t *testing.T) {
	t.Setenv("PVE_CI_TOKEN", "")
	cfg, err := clientConfig(sessionFile{Token: "cookie-token", CSRF: "csrf-token"}, "https://server.invalid", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Bearer != "" {
		t.Fatalf("bearer = %q, want empty", cfg.Bearer)
	}
	if cfg.Token != "cookie-token" || cfg.CSRF != "csrf-token" {
		t.Fatalf("session must be kept: token=%q csrf=%q", cfg.Token, cfg.CSRF)
	}
}
