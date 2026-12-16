// Package cliexit 收口退出码语义（D7）。
package cliexit

import "github.com/MisonL/pve-ci/internal/verdict"

const (
	OK                = 0
	NoChange          = 5
	TestFailed        = 10
	Infra             = 20
	QueueRefused      = 22
	SchemaInvalid     = 30
	PreflightNotReady = 40
	Interrupted       = 130
	EscapeHatch       = 4
)

// Code 把最终 verdict 映射为进程退出码。
func Code(v verdict.Verdict) int {
	switch v.Status {
	case verdict.StatusPassed:
		return OK
	case verdict.StatusNoChange:
		return NoChange
	}
	if v.FailureClass != nil {
		switch *v.FailureClass {
		case verdict.FCTestFailed, verdict.FCTestTimeout:
			return TestFailed
		}
	}
	return Infra
}
