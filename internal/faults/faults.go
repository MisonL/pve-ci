// Package faults gates deliberate fault injection behind two environment
// variables so a stray variable cannot break production runs. This is an
// acceptance-test hook (see deploy/lxc/acceptance-phase1.md), not a remote
// control: it requires local control of the service environment, and the
// server logs a WARNING on startup whenever it is armed.
package faults

import "os"

// Enabled reports whether fault name was explicitly armed.
func Enabled(name string) bool {
	return os.Getenv("PVE_CI_FAULT_ALLOW") == "1" && os.Getenv("PVE_CI_FAULT") == name
}
