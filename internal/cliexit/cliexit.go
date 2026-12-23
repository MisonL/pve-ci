// Package cliexit 收口退出码语义（v3 附录 A：沿用 v1 D7 退出码映射并新增 build_failed/build_infra_failed/queue_refused）。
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

// CodeForClass 把 failureClass 映射为进程退出码（v3 附录 A / §25.5；与 skill/references/errors.md 同源）。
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
