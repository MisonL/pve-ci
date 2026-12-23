// Package verdict 定义最终判定 schema（v3 附录 A 状态与事件命名；schemaVersion 2）。
// 两阶段输出协议：Candidate 只进账本；stdout 永远只出现一帧 Final（见 Emitter）。
package verdict

import (
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"time"
)

const SchemaVersion = 2

const (
	StatusPassed   = "passed"
	StatusFailed   = "failed"
	StatusNoChange = "no_change"
)

var AllStatuses = []string{StatusPassed, StatusFailed, StatusNoChange}

const (
	FCTestFailed       = "test_failed"
	FCTestTimeout      = "test_timeout"
	FCInfraFailed      = "infra_failed"
	FCInfraTimeout     = "infra_timeout"
	FCCancelled        = "cancelled"
	FCAborted          = "aborted"
	FCBuildFailed      = "build_failed"
	FCBuildInfraFailed = "build_infra_failed"
	FCQueueRefused     = "queue_refused"
	FCConfigInvalid    = "config_invalid"
	FCInternal         = "internal"
)

var AllFailureClasses = []string{FCTestFailed, FCTestTimeout, FCInfraFailed, FCInfraTimeout, FCCancelled, FCAborted,
	FCBuildFailed, FCBuildInfraFailed, FCQueueRefused, FCConfigInvalid, FCInternal}

// IsInfraClass 报告该类是否可重试的基础设施失败。
func IsInfraClass(class string) bool {
	switch class {
	case FCInfraFailed, FCInfraTimeout, FCBuildInfraFailed, FCAborted, FCCancelled:
		return true
	}
	return false
}

// IsRetryableClass 报告重试预算是否覆盖该类（一期只有 build_infra_failed）。
func IsRetryableClass(class string) bool { return class == FCBuildInfraFailed }

func ValidFailureClass(s string) bool {
	for _, fc := range AllFailureClasses {
		if s == fc {
			return true
		}
	}
	return false
}

var (
	reNextActionFix     = regexp.MustCompile(`^fix-preflight:[a-z0-9-]{1,32}$`)
	reNextActionInspect = regexp.MustCompile(`^human:inspect-vm:[0-9]{1,6}$`)
)

// ValidNextAction 校验 nextAction 闭集；空串表示 null。
func ValidNextAction(s string) error {
	switch {
	case s == "", s == "inspect-logs", s == "run-reap":
		return nil
	case reNextActionFix.MatchString(s), reNextActionInspect.MatchString(s):
		return nil
	}
	return fmt.Errorf("nextAction %q outside closed set", s)
}

type Source struct {
	SHA   string   `json:"sha"`
	Dirty []string `json:"dirty"`
}

type Template struct {
	VMID   int    `json:"vmid"`
	Digest string `json:"digest"`
}

type VMInfo struct {
	VMID  int  `json:"vmid"`
	Spare bool `json:"spare"`
}

type Attestation struct {
	Nonce         string `json:"nonce"`
	MachineGUID   string `json:"machineGuid"`
	BootID        string `json:"bootId"`
	PreChecksSHA  string `json:"preChecksSha"`
	HashReconcile bool   `json:"hashReconcile"`
}

type StepResult struct {
	ID            string `json:"id"`
	State         string `json:"state"` // passed|failed|skipped|timeout
	Attempt       int    `json:"attempt"`
	ExitCode      int    `json:"exitCode"`
	DurationMs    int64  `json:"durationMs"`
	Log           string `json:"log"`
	AssertsPassed int    `json:"assertsPassed"`
}

type Attempt struct {
	VMID   int    `json:"vmid"`
	Class  string `json:"class"`
	Reason string `json:"reason"`
}

type Checks struct {
	HashReconcile   bool `json:"hashReconcile"`
	PreChecks       bool `json:"preChecks"`
	Teardown        bool `json:"teardown"`
	TeardownSkipped bool `json:"teardownSkipped"`
}

type Timings struct {
	Build    int64 `json:"build"`
	Boot     int64 `json:"boot"`
	Steps    int64 `json:"steps"`
	Teardown int64 `json:"teardown"`
}

type Cleanup struct {
	Destroyed   bool       `json:"destroyed"`
	ISODeleted  bool       `json:"isoDeleted"`
	RetainUntil *time.Time `json:"retainUntil"`
}

type Flags struct {
	KeepOnFailure bool `json:"keepOnFailure"`
	NoDestroy     bool `json:"noDestroy"`
	Force         bool `json:"force"`
}

type Verdict struct {
	SchemaVersion   int            `json:"schemaVersion"`
	RunID           string         `json:"runId"`
	Identity        string         `json:"identity"`
	PreKey          string         `json:"preKey"`
	Action          string         `json:"action"`
	Status          string         `json:"status"`
	Evidence        string         `json:"evidence"`
	CachedFromRunID *string        `json:"cachedFromRunId"`
	CachedAgeHours  *int           `json:"cachedAgeHours"`
	FailureClass    *string        `json:"failureClass"`
	ErrorKind       *string        `json:"errorKind"`
	Retryable       bool           `json:"retryable"`
	Source          Source         `json:"source"`
	Template        Template       `json:"template"`
	VM              VMInfo         `json:"vm"`
	Attestation     Attestation    `json:"attestation"`
	Steps           []StepResult   `json:"steps"`
	Attempts        []Attempt      `json:"attempts"`
	Checks          Checks         `json:"checks"`
	Timings         Timings        `json:"timings"`
	Cleanup         Cleanup        `json:"cleanup"`
	NextAction      *string        `json:"nextAction"`
	Archive         string         `json:"archive"`
	Probe           map[string]any `json:"probe,omitempty"`
	Flags           Flags          `json:"flags"`
}

// Candidate 是 verdict 的候选态：只允许写入账本，没有任何到 stdout 的路径。
type Candidate struct {
	RunID   string
	Status  string
	Verdict Verdict
}

func (c *Candidate) Final() *Verdict {
	v := c.Verdict
	v.SchemaVersion = SchemaVersion
	v.Action = "done"
	if v.RunID == "" {
		v.RunID = c.RunID
	}
	if c.Status != "" {
		v.Status = c.Status
	}
	return &v
}

// Emitter 是唯一的输出口：Progress 走 stderr（NDJSON），Final 走 stdout（单帧）。
type Emitter struct {
	out    io.Writer
	errw   io.Writer
	frames int
}

func NewEmitter(stdout, stderr io.Writer) *Emitter { return &Emitter{out: stdout, errw: stderr} }

func (e *Emitter) Progress(p map[string]any) error {
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = e.errw.Write(append(b, '\n'))
	return err
}

func (e *Emitter) Final(v *Verdict) error {
	enc := json.NewEncoder(e.out)
	if err := enc.Encode(v); err != nil {
		return err
	}
	e.frames++
	return nil
}

func (e *Emitter) StdoutFrames() int { return e.frames }
