package pipeline

import (
	"context"
	"net"
	"testing"
	"time"
)

func TestProbeReachablePorts(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	open := ln.Addr().(*net.TCPAddr).Port

	// 取一个刚关闭的端口作为“被防火墙挡住”的代表
	ln2, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := ln2.Addr().(*net.TCPAddr).Port
	_ = ln2.Close()

	reach := probeReachablePorts(context.Background(), "127.0.0.1", []int{open, closed}, 500*time.Millisecond)
	if len(reach) != 1 || reach[0] != open {
		t.Fatalf("reachable = %v, want only %d", reach, open)
	}
}

func TestGuestIPv4FromEvidence(t *testing.T) {
	// Set-Content -Encoding UTF8（PS 5.1）会带 BOM；Go 的 json 不接受前导 BOM
	ev := append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{"ok":true,"ip":"192.0.2.177","checks":{"pfro":"ok"}}`)...)
	if ip := guestIPv4(ev); ip != "192.0.2.177" {
		t.Fatalf("ip = %q", ip)
	}
	if ip := guestIPv4([]byte(`{"ok":false}`)); ip != "" {
		t.Fatalf("missing ip must be empty, got %q", ip)
	}
}
