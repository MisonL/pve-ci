// Package secrets 管理 reaper HMAC 签名（k=~/.config/pve-ci/reap-hmac.key, 0600）。
// 标记串格式 pve-ci <run|spare>=<id> tok=<hex> ts=<unix>，HMAC 覆盖 "<kind>=<id>:<ts>"，
// 伪造 ts 或 purpose 都会破坏签名（spec §5.11.4 所有权证据）。
package secrets

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
)

type Key struct{ k []byte }

func LoadOrCreate(path string) (*Key, error) {
	b, err := os.ReadFile(path)
	if err == nil {
		if len(b) != 32 {
			return nil, fmt.Errorf("secrets: key file %s has %d bytes, want 32", path, len(b))
		}
		return &Key{k: b}, nil
	}
	if !os.IsNotExist(err) {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, k, 0o600); err != nil {
		return nil, err
	}
	return &Key{k: k}, nil
}

func (k *Key) Sign(purpose string) string {
	m := hmac.New(sha256.New, k.k)
	m.Write([]byte(purpose))
	return hex.EncodeToString(m.Sum(nil))
}

func (k *Key) Verify(purpose, tok string) bool {
	want := k.Sign(purpose)
	got, err := hex.DecodeString(tok)
	if err != nil {
		return false
	}
	wantB, _ := hex.DecodeString(want)
	return hmac.Equal(got, wantB)
}
