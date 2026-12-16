package testutil

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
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
