// Package faults gates deliberate fault injection behind two environment
// variables so a stray variable cannot break production runs.
package faults

import "os"

// Enabled reports whether fault name was explicitly armed.
func Enabled(name string) bool {
	return os.Getenv("PVE_CI_FAULT_ALLOW") == "1" && os.Getenv("PVE_CI_FAULT") == name
}
