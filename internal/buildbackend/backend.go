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
}

// Result points at the downloaded products and their evidence.
type Result struct {
	ProductsDir    string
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
	// ErrBuildInfra marks a host/transport failure (retryable as infra).
	ErrBuildInfra = errors.New("buildbackend: build infrastructure failure")
	// ErrBuildInfraTransient additionally marks SSH/transport/timeout failures
	// that the retry budget covers (spec §25.5: only those may be retried).
	ErrBuildInfraTransient = errors.New("buildbackend: transient infrastructure failure")
)

// ExecFn runs one process. stdout/stderr are captured whole.
type ExecFn func(ctx context.Context, argv []string, stdin io.Reader) (stdout, stderr []byte, err error)
