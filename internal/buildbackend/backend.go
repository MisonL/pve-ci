// Package buildbackend runs project builds outside the controller: phase 1
// ships only the windows-ci backend, which executes builds on a dedicated
// Windows host over SSH.
package buildbackend

import (
	"context"
	"errors"
	"io"
	"time"
)

// Request is one build invocation.
type Request struct {
	RunID     string
	Project   string
	SourceTar string
	CIJSON    []byte
	Timeout   time.Duration
	// EnvFingerprint 是调用方已探到的工具链指纹（身份阶段探过就别再探一次）；留空表示后端自己探。
	EnvFingerprint string
}

// Result points at the downloaded products and their evidence.
type Result struct {
	ProductsDir string
	// RootDir 是本地产物气泡目录的根：ManifestPath/LogPath 在 ProductsDir 之外，
	// 调用方必须按根目录清理，否则每次构建都在临时目录里留下残渣。
	RootDir        string
	ManifestPath   string
	LogPath        string
	EnvFingerprint string
}

// Backend builds project sources on some execution host.
type Backend interface {
	Name() string
	Build(ctx context.Context, req Request) (Result, error)
	EnvFingerprint(ctx context.Context) (string, error)
}

var (
	// ErrBuildFailed marks a project-caused build failure (no retry).
	ErrBuildFailed = errors.New("buildbackend: build failed")
	// ErrConfigInvalid marks a ci.json the backend cannot honour as written
	// (bad build[].timeout): a project problem, never retried as infra.
	ErrConfigInvalid = errors.New("buildbackend: invalid ci.json build settings")
	// ErrBuildInfra marks a host/transport failure (retryable as infra).
	ErrBuildInfra = errors.New("buildbackend: build infrastructure failure")
	// ErrBuildInfraTransient additionally marks SSH/transport/timeout failures
	// that the retry budget covers (spec §25.5: only those may be retried).
	ErrBuildInfraTransient = errors.New("buildbackend: transient infrastructure failure")
)

// ExecFn runs one process. stdout/stderr are captured whole.
type ExecFn func(ctx context.Context, argv []string, stdin io.Reader) (stdout, stderr []byte, err error)

// ExecStreamFn runs one process with stdout streamed into out instead of being
// captured whole: build logs and the product tar have no upper bound, so
// buffering them is how a verbose build turns into an OOM on the controller.
// stderr stays bounded (the diagnostics worth keeping are at the tail).
type ExecStreamFn func(ctx context.Context, argv []string, stdin io.Reader, out io.Writer) (stderr []byte, err error)
