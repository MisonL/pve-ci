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

// CodeForClass 把 failureClass 映射为进程退出码（spec §5.11.3）。
func CodeForClass(class string) int {
	switch class {
	case verdict.FCTestFailed, verdict.FCTestTimeout, verdict.FCBuildFailed:
		return TestFailed
	case verdict.FCInfraFailed, verdict.FCInfraTimeout, verdict.FCCancelled, verdict.FCAborted, verdict.FCBuildInfraFailed:
		return Infra
	case verdict.FCQueueRefused:
		return QueueRefused
	case verdict.FCConfigInvalid:
		return SchemaInvalid
	case verdict.FCInternal:
		return 50
	}
	return Infra
}

// Code 把最终 verdict 映射为进程退出码。
func Code(v verdict.Verdict) int {
	switch v.Status {
	case verdict.StatusPassed:
		return OK
	case verdict.StatusNoChange:
		return NoChange
	}
	if v.FailureClass != nil {
		return CodeForClass(*v.FailureClass)
	}
	return Infra
}
