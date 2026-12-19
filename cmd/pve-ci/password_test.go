package main

import (
	"os"
	"testing"
)

// 读口令只读一行：用户输入密码按 Enter 即完成，不再等 EOF。
// 此前 io.ReadAll(stdin) 在交互终端上会一直阻塞到 Ctrl-D，首装建管理员/登录卡住。
func TestReadPasswordReadsOnlyFirstLine(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	old := os.Stdin
	os.Stdin = r
	defer func() { os.Stdin = old }()
	if _, err := w.WriteString("secret\nsecond-line\n"); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()

	pw, err := readPassword("password: ")
	if err != nil {
		t.Fatal(err)
	}
	if pw != "secret" {
		t.Fatalf("password = %q, want %q", pw, "secret")
	}
}

// 管道里没有换行结尾时也要拿到整段口令（`printf 'pw' | pve-ci ...`）。
func TestReadPasswordAcceptsEOFWithoutNewline(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	old := os.Stdin
	os.Stdin = r
	defer func() { os.Stdin = old }()
	_, _ = w.WriteString("secret")
	_ = w.Close()

	pw, err := readPassword("password: ")
	if err != nil {
		t.Fatal(err)
	}
	if pw != "secret" {
		t.Fatalf("password = %q, want %q", pw, "secret")
	}
}
