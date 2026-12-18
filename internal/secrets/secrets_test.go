package secrets

import (
	"os"
	"path/filepath"
	"sync"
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

func TestSecretsCreateIsExclusiveAndChecksMode(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "k")
	var wg sync.WaitGroup
	keys := make([]string, 2)
	errs := make([]error, 2)
	for i := range keys {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			k, err := LoadOrCreate(p)
			if err != nil {
				errs[i] = err
				return
			}
			keys[i] = k.Fingerprint()
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("goroutine %d: %v", i, err)
		}
	}
	if keys[0] == "" || keys[0] != keys[1] {
		t.Fatalf("concurrent create must converge: %q %q", keys[0], keys[1])
	}
	if len(keys[0]) != 64 {
		t.Fatalf("fingerprint = %q, want 64 hex chars", keys[0])
	}
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreate(p); err == nil {
		t.Fatal("world-readable key must be rejected")
	}
}

// 状态目录已有历史而 key 缺失：拒绝静默铸造新 key（旧 HMAC 标记会全部失效）。
func TestLoadOrCreateCheckedRefusesMintWithHistory(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ledger.jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(dir, "reap-hmac.key")
	if _, err := LoadOrCreateChecked(keyPath, dir); err == nil {
		t.Fatal("must not mint a new key when the state dir already has history")
	}
	if _, err := os.Stat(keyPath); err == nil {
		t.Fatal("refusal must not create the key file")
	}
	k, err := LoadOrCreate(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	k2, err := LoadOrCreateChecked(keyPath, dir)
	if err != nil || k2.Fingerprint() != k.Fingerprint() {
		t.Fatalf("existing key must load despite history: %v", err)
	}
	dir2 := t.TempDir()
	if _, err := LoadOrCreateChecked(filepath.Join(dir2, "reap-hmac.key"), dir2); err != nil {
		t.Fatalf("fresh state dir must create the key: %v", err)
	}
}

func TestHistoryPresent(t *testing.T) {
	dir := t.TempDir()
	if HistoryPresent(dir) {
		t.Fatal("empty dir must not count as history")
	}
	if err := os.WriteFile(filepath.Join(dir, "ledger.jsonl"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if HistoryPresent(dir) {
		t.Fatal("empty ledger file must not count as history")
	}
	if err := os.WriteFile(filepath.Join(dir, "ci.db"), []byte{1}, 0o600); err != nil {
		t.Fatal(err)
	}
	if !HistoryPresent(dir) {
		t.Fatal("non-empty ci.db must count as history")
	}
}
