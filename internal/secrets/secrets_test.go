package secrets

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSignVerifyRoundtrip(t *testing.T) {
	k, err := LoadOrCreate(filepath.Join(t.TempDir(), "k.key"))
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}
	tok := k.Sign("run=20261213T023000-demoapp-e5f6:1765600000")
	if len(tok) != 64 {
		t.Fatalf("token length = %d, want 64 hex", len(tok))
	}
	if !k.Verify("run=20261213T023000-demoapp-e5f6:1765600000", tok) {
		t.Fatal("verify roundtrip failed")
	}
	if k.Verify("run=other:1765600000", tok) {
		t.Fatal("tampered purpose must fail")
	}
	flip := byte('0')
	if tok[0] == flip {
		flip = '1'
	}
	if k.Verify("run=20261213T023000-demoapp-e5f6:1765600000", string(flip)+tok[1:]) {
		t.Fatal("tampered tok must fail")
	}
}

func TestPersistedKeyStable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "k.key")
	k1, err := LoadOrCreate(path)
	if err != nil {
		t.Fatal(err)
	}
	tok := k1.Sign("spare=s1:1")
	k2, err := LoadOrCreate(path)
	if err != nil {
		t.Fatal(err)
	}
	if !k2.Verify("spare=s1:1", tok) {
		t.Fatal("reloaded key must verify old token")
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("key file must be 0600, got %v %v", fi, err)
	}
}
