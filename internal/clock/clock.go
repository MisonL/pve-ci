// Package clock 提供可注入时钟。MonoNS 是进程内单调流逝量（不随墙钟校时跳变），
// 用于 runDeadline/vmAgeDeadline 的判定（Review Focus：时钟跳变）。
// 跨进程的 supervisor 复核走墙钟 + 心跳失效规则（见 Task 19），不依赖本单调源。
package clock

import "time"

type Clock interface {
	Now() time.Time
	MonoNS() int64
}

type system struct{ base time.Time }

// System 返回进程级系统时钟；base 携带 Go 运行时的单调读数。
func System() Clock { return &system{base: time.Now()} }

func (s *system) Now() time.Time { return time.Now() }

func (s *system) MonoNS() int64 { return time.Since(s.base).Nanoseconds() }
