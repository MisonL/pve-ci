// Package secrets 管理 reaper HMAC 签名（k=<stateDir>/reap-hmac.key, 0600）。
// 标记串格式 pve-ci <run|spare>=<id> tok=<hex> ts=<unix>，HMAC 覆盖 "<kind>=<id>:<ts>"，
// 伪造 ts 或 purpose 都会破坏签名（spec §5.11.4 所有权证据）。
package secrets

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

type Key struct{ k []byte }

// LoadOrCreate 读取（或原子创建）32 字节 HMAC 密钥。文件必须 0600 且属主是当前用户。
// 并发创建靠"临时文件 + os.Link"保证只有一个赢家，其余读到同一把密钥。
func LoadOrCreate(path string) (*Key, error) {
	if k, err := readKey(path); err == nil {
		return k, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".key-*")
	if err != nil {
		return nil, err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(k); err != nil {
		_ = tmp.Close()
		return nil, err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	if err := os.Link(tmpName, path); err != nil {
		if os.IsExist(err) {
			// 另一个进程抢先落地：读它写的那把。
			return readKey(path)
		}
		return nil, err
	}
	return &Key{k: k}, nil
}

func readKey(path string) (*Key, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if fi.Mode().Perm() != 0o600 {
		return nil, fmt.Errorf("secrets: key file %s mode %04o, want 0600", path, fi.Mode().Perm())
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		if int(st.Uid) != os.Getuid() {
			return nil, fmt.Errorf("secrets: key file %s owned by uid %d, want %d", path, st.Uid, os.Getuid())
		}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(b) != 32 {
		return nil, fmt.Errorf("secrets: key file %s has %d bytes, want 32", path, len(b))
	}
	return &Key{k: b}, nil
}

// Fingerprint 返回密钥的 sha256 指纹（用于日志/备份对账，不泄露密钥本身）。
func (k *Key) Fingerprint() string {
	sum := sha256.Sum256(k.k)
	return hex.EncodeToString(sum[:])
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
