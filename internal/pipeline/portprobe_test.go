package pipeline

import (
	"reflect"
	"testing"
)

func TestOpenPortsFromProbe(t *testing.T) {
	out := []byte("135 OPEN\n3389 OPEN\n")
	if got := openPortsFromProbe(out); !reflect.DeepEqual(got, []int{135, 3389}) {
		t.Fatalf("open = %v", got)
	}
	if got := openPortsFromProbe([]byte("445 CLOSED\n8080 OPEN\n")); len(got) != 0 {
		t.Fatalf("open = %v, want none (445 closed, 8080 out of scope)", got)
	}
	if got := openPortsFromProbe(nil); len(got) != 0 {
		t.Fatalf("open = %v, want none", got)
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
