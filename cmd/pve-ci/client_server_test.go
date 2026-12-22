package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 会话凭据是「在某台 server 上登录」的结果。--server 或 PVE_CI_SERVER 指向另一台时
// 继续发同一枚 cookie，等于把 12 小时内的写权限交给拼错的地址、被回收的旧地址，或任何
// 有合法证书的第三方端点。PAT 与 cookie 互斥已有测试，server 换主机也必须丢 cookie。
func TestClientConfigDropsSessionCookieForOtherServer(t *testing.T) {
	t.Setenv("PVE_CI_SERVER", "")
	t.Setenv("PVE_CI_TOKEN", "")
	sess := sessionFile{Server: "https://a.example.test:8165", Token: "cookie", CSRF: "csrf", CACert: "/ca/a.pem"}
	cfg, err := clientConfig(sess, "https://evil.example.test:8165", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Token != "" || cfg.CSRF != "" {
		t.Fatalf("session credentials must not be sent to another server: token=%q csrf=%q", cfg.Token, cfg.CSRF)
	}
	// 登录 A 时记下的 CA 属于 A：套到 B 上只会把「未登录」报成证书错误。
	if cfg.CACert != "" {
		t.Fatalf("cacert must not be reused for another server, got %q", cfg.CACert)
	}
}

// 同一个 server 只是写法不同（尾斜杠、大小写、默认端口）时不能误丢会话，
// 否则每次 `--server` 都要重新 login。
func TestClientConfigKeepsSessionForSameServerWrittenDifferently(t *testing.T) {
	t.Setenv("PVE_CI_SERVER", "")
	t.Setenv("PVE_CI_TOKEN", "")
	cases := [][2]string{
		{"https://a.example.test:8165", "https://a.example.test:8165/"},
		{"https://a.example.test:8165", "HTTPS://A.Example.Test:8165"},
		{"https://a.example.test", "https://a.example.test:443"},
		{"http://127.0.0.1:8165", "http://127.0.0.1:8165/"},
	}
	for _, tc := range cases {
		sess := sessionFile{Server: tc[0], Token: "cookie", CSRF: "csrf", CACert: "/ca/a.pem"}
		cfg, err := clientConfig(sess, tc[1], "", "")
		if err != nil {
			t.Fatalf("%s vs %s: %v", tc[0], tc[1], err)
		}
		if cfg.Token != "cookie" || cfg.CSRF != "csrf" || cfg.CACert != "/ca/a.pem" {
			t.Fatalf("%s vs %s: session dropped: %+v", tc[0], tc[1], cfg)
		}
	}
}

// PVE_CI_SERVER 覆盖同样要丢 cookie：登录在 A，环境变量指到 B 时凭据不能跟过去。
func TestClientConfigEnvServerOverrideDropsSession(t *testing.T) {
	t.Setenv("PVE_CI_TOKEN", "")
	t.Setenv("PVE_CI_SERVER", "https://b.example.test:8165")
	sess := sessionFile{Server: "https://a.example.test:8165", Token: "cookie", CSRF: "csrf", CACert: "/ca/a.pem"}
	cfg, err := clientConfig(sess, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.BaseURL != "https://b.example.test:8165" {
		t.Fatalf("base = %q, want the env override", cfg.BaseURL)
	}
	if cfg.Token != "" || cfg.CSRF != "" {
		t.Fatalf("env server override must not reuse session: token=%q csrf=%q", cfg.Token, cfg.CSRF)
	}
}

// 丢了会话凭据必须说清楚，否则用户只看到一串 401，会往账号权限上排查。
// 输出走 eprintf（统一脱敏），所以这里用不会被 host 规则命中的域名断言原文。
func TestClientConfigWarnsWhenServerDiffers(t *testing.T) {
	t.Setenv("PVE_CI_SERVER", "")
	t.Setenv("PVE_CI_TOKEN", "")
	sess := sessionFile{Server: "https://a.example.com:8165", Token: "cookie", CSRF: "csrf"}
	got := captureStderr(t, func() {
		if _, err := clientConfig(sess, "https://b.example.com:8165", "", ""); err != nil {
			t.Error(err)
		}
	})
	for _, want := range []string{"https://a.example.com:8165", "https://b.example.com:8165", "pve-ci login"} {
		if !strings.Contains(got, want) {
			t.Fatalf("warning %q missing %q", got, want)
		}
	}
}

// 没有记录的 server（旧会话文件或手写）时保持旧行为，不误伤已有测试与老用户。
func TestClientConfigKeepsSessionWhenServerUnrecorded(t *testing.T) {
	t.Setenv("PVE_CI_SERVER", "")
	t.Setenv("PVE_CI_TOKEN", "")
	sess := sessionFile{Token: "cookie", CSRF: "csrf"}
	cfg, err := clientConfig(sess, "https://a.example.test:8165", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Token != "cookie" || cfg.CSRF != "csrf" {
		t.Fatalf("session without recorded server must be kept: token=%q csrf=%q", cfg.Token, cfg.CSRF)
	}
}

// 会话文件坏了不能当成「没登录过」：报「未登录」会把排障方向带到账号上。
func TestLoadSessionReportsCorruptFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PVE_CI_SERVER", "")
	t.Setenv("PVE_CI_TOKEN", "")
	dir := filepath.Join(home, ".config", "pve-ci")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "client.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := loadSessionChecked()
	if err == nil || !strings.Contains(err.Error(), "corrupt") {
		t.Fatalf("err = %v, want corrupt-session error", err)
	}
}

func TestLoadSessionMissingFileIsNotAnError(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if _, err := loadSessionChecked(); err != nil {
		t.Fatalf("missing session file must not be an error: %v", err)
	}
}

// 已存在的会话文件权限不会被 WriteFile 收紧（0644 时被别的用户可读）；
// 写入也必须原子，写一半掉电留下截断 JSON 会让所有命令报「未登录」。
func TestSaveSessionTightensExistingPermissions(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".config", "pve-ci")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "client.json")
	if err := os.WriteFile(path, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := saveSession(sessionFile{Server: "https://a.example.test", Token: "t"}); err != nil {
		t.Fatal(err)
	}
	di, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if di.Mode().Perm() != 0o700 {
		t.Fatalf("config dir mode = %v, want 0700", di.Mode().Perm())
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("session file mode = %v, want 0600", fi.Mode().Perm())
	}
	left, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range left {
		if n := e.Name(); n != "client.json" {
			t.Fatalf("non-atomic write left %q next to the session file", n)
		}
	}
}
