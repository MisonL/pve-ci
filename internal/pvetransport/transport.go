// Package pvetransport 是 pve-ci 与 PVE 之间唯一的命令出口。
// 设计要点（v3 §16.2 wrapper 动词表）：每个远端命令都是常量模板，业务变量只经 stdin
// 以行传递；token 一律先过 schema 校验，失败返回 ErrTokenInvalid（上层 exit 30）；
// 任何方法都不提供自由字符串拼接入口。
package pvetransport

import (
	"context"
	"errors"
	"io"
)

var (
	ErrTokenInvalid    = errors.New("token invalid")
	ErrForbiddenTarget = errors.New("forbidden target")
)

type TaskUPID string

// VMRow 是 qm list 的一行。
type VMRow struct {
	VMID   int
	Name   string
	Status string
	Lock   string
}

// ExecResult 是 qm guest exec / exec-status 的终态。
type ExecResult struct {
	Pid      int
	Exited   bool
	ExitCode int
	OutData  []byte
	ErrData  []byte
}

// FileReadResult 是 agent file-read 单段结果（Data 已按段完成 base64 解码）。
type FileReadResult struct {
	Data      []byte
	Truncated bool
	BytesRead int64
}

// TaskSettled 是「相关 PVE 任务已收敛」的证据，构造它的唯一途径是
// 读到 tasks/<upid>/status 的非运行终态。QmDestroy 只在拿到它时才允许 skiplock。
type TaskSettled struct {
	UPID   string
	Status string
}

type CloneParams struct {
	TemplateID  int
	VMID        int
	Name        string
	Description string
}

type SetParams struct {
	VMID        int
	Protection  *int
	Tags        *string
	Digest      *string
	Description *string
	SCSIISO     *string
	DeleteDrive *string
}

type QmDestroyParams struct {
	VMID          int
	SkiplockProof *TaskSettled
}

type PveshKind int

const (
	PNodeStatus PveshKind = iota
	PStorageContent
	PStorageStatus
	PTasksList
	PTasksStatus
	PTasksLog
	PQemuPending
	PQemuStatusCurrent
	PQemuConfig
)

// PveshPath 是 pvesh GET 路径枚举。槽位只能来自常量集或通过 schema 校验的值。
type PveshPath struct {
	Kind    PveshKind
	Storage string
	UPID    string
	VMID    int
}

// AuditRecord 记录一次远端调用（供 manifest/audit 使用；不含业务变量值）。
type AuditRecord struct {
	Method string
	Remote string
}

type Transport interface {
	QmClone(ctx context.Context, p CloneParams) (TaskUPID, error)
	QmSet(ctx context.Context, p SetParams) error
	QmStart(ctx context.Context, vmid int) (TaskUPID, error)
	QmShutdown(ctx context.Context, vmid, timeoutSec int, forceStop bool) (TaskUPID, error)
	QmStop(ctx context.Context, vmid int) (TaskUPID, error)
	QmStatus(ctx context.Context, vmid int) ([]byte, error)
	QmConfig(ctx context.Context, vmid int) ([]byte, error)
	QmPending(ctx context.Context, vmid int) ([]byte, error)
	QmListSnapshot(ctx context.Context, vmid int) ([]byte, error)
	QmList(ctx context.Context) ([]VMRow, error)
	QmDestroy(ctx context.Context, p QmDestroyParams) (TaskUPID, error)
	QmUnlock(ctx context.Context, vmid int, proof *TaskSettled) error

	GuestExecSync(ctx context.Context, vmid, timeoutSec int, argv []string) (ExecResult, error)
	GuestExecAsync(ctx context.Context, vmid int, argv []string) (int, error)
	ExecStatus(ctx context.Context, vmid, pid int) (ExecResult, error)
	GuestCmd(ctx context.Context, vmid int, cmd string) ([]byte, error)

	FileRead(ctx context.Context, vmid int, path string, offset, count int64) (FileReadResult, error)
	FileReadAll(ctx context.Context, vmid int, path string) ([]byte, error)

	PveshGet(ctx context.Context, p PveshPath) ([]byte, error)

	// HostVerb 是通用出口：裸动词 + stdin 参数元组（封闭集校验）。
	HostVerb(ctx context.Context, verb string, stdin io.Reader) ([]byte, error)
	ThinWater(ctx context.Context) ([]byte, error)
	Vgs(ctx context.Context) ([]byte, error)
	Sha256(ctx context.Context, path string) ([]byte, error)
	ISOPath(ctx context.Context, volid string) ([]byte, error)
	ISODelete(ctx context.Context, path string) ([]byte, error)
	SSHAudit(ctx context.Context, since string) ([]byte, error)
	TaskStatus(ctx context.Context, upid string) ([]byte, error)
	TaskLog(ctx context.Context, upid string) ([]byte, error)
	ExposureProbe(ctx context.Context, ip string) ([]byte, error)
	IsoAlloc(ctx context.Context, volid string, size int64) ([]byte, error)
	IsoPut(ctx context.Context, localPath, volid string) error
	LogMirrorPut(ctx context.Context, path string, content []byte) error
	LogMirrorGet(ctx context.Context, path string) ([]byte, error)
	LogMirrorProbeDelete(ctx context.Context, path string) ([]byte, error)

	Audit() []AuditRecord
}
