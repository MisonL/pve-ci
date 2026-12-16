package testutil

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Hex64 returns a deterministic 64-char lowercase hex string for seed.
func Hex64(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:])
}

// ExitErr returns an error that carries a process exit code, for faking exec failures.
func ExitErr(code int) error { return exitErr{code: code} }

type exitErr struct{ code int }

func (e exitErr) Error() string { return fmt.Sprintf("exit status %d", e.code) }
func (e exitErr) ExitCode() int { return e.code }

// Entry describes one tar member for fixtures.
type Entry struct {
	Name string
	Type byte
}

func writeTarFile(t *testing.T, build func(*tar.Writer)) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "a.tar")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	tw := tar.NewWriter(f)
	build(tw)
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// MkTar writes a tar with the given entries (regular files, empty bodies).
func MkTar(t *testing.T, entries []Entry) string {
	return writeTarFile(t, func(tw *tar.Writer) {
		for _, e := range entries {
			if err := tw.WriteHeader(&tar.Header{Name: e.Name, Typeflag: e.Type, Mode: 0o644, Size: 0}); err != nil {
				t.Fatal(err)
			}
		}
	})
}

// MkTarBody writes a tar with one regular file carrying body.
func MkTarBody(t *testing.T, name, body string) string {
	return writeTarFile(t, func(tw *tar.Writer) {
		h := &tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body))}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	})
}

// MkTarMode writes a tar with one regular file carrying mode.
func MkTarMode(t *testing.T, name string, mode int64) string {
	return writeTarFile(t, func(tw *tar.Writer) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: mode, Size: 0}); err != nil {
			t.Fatal(err)
		}
	})
}

// MkTarWithPax writes a tar whose resolved path arrives via a PAX record and
// ends with tail. The long prefix forces PAX encoding; Go refuses to write a
// hand-built x-header.
func MkTarWithPax(t *testing.T, tail string) string {
	long := strings.Repeat("paxdir/", 40) + tail
	return writeTarFile(t, func(tw *tar.Writer) {
		h := &tar.Header{Name: long, Typeflag: tar.TypeReg, Mode: 0o644, Format: tar.FormatPAX}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
	})
}

// MkTarWithGnuLongName writes a tar whose GNU long name resolves to tail.
func MkTarWithGnuLongName(t *testing.T, tail string) string {
	long := strings.Repeat("longdir/", 40) + tail
	return writeTarFile(t, func(tw *tar.Writer) {
		h := &tar.Header{Name: long, Typeflag: tar.TypeReg, Mode: 0o644, Format: tar.FormatGNU}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
	})
}
