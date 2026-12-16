package pvetransport

import (
	"context"
	"fmt"
	"io"
	"sync"
)

// Fake 是 Record/Replay 假实现：On() 按方法排队预置响应，未预置的调用直接 panic
// （让"测试忘了造数据"立刻显形）；Calls 记录每次调用的方法名与参数，供后续任务断言调用序列。
type Fake struct {
	mu    sync.Mutex
	Calls []Call
	queue map[string][]fakeResp
}

type Call struct {
	Method string
	Args   any
}

type fakeResp struct {
	val any
	err error
}

func NewFake() *Fake {
	return &Fake{queue: map[string][]fakeResp{}}
}

// On 为指定方法追加一条响应（val 必须与接口返回类型一致；err 非 nil 时优先返回 err）。
func (f *Fake) On(method string, val any, err error) *Fake {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queue[method] = append(f.queue[method], fakeResp{val: val, err: err})
	return f
}

func (f *Fake) next(method string, args any) (any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, Call{Method: method, Args: args})
	q := f.queue[method]
	if len(q) == 0 {
		panic(fmt.Sprintf("FakeTransport: unscripted response for %s (call #%d, args %+v)", method, len(f.Calls), args))
	}
	r := q[0]
	f.queue[method] = q[1:]
	return r.val, r.err
}

// CallsOf 返回某方法被调用的次数。
func (f *Fake) CallsOf(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.Calls {
		if c.Method == method {
			n++
		}
	}
	return n
}

func asUPID(v any) TaskUPID {
	if v == nil {
		return ""
	}
	return v.(TaskUPID)
}

func asBytes(v any) []byte {
	if v == nil {
		return nil
	}
	return v.([]byte)
}

func asInt(v any) int {
	if v == nil {
		return 0
	}
	return v.(int)
}

func asExec(v any) ExecResult {
	if v == nil {
		return ExecResult{}
	}
	return v.(ExecResult)
}

func asFileRead(v any) FileReadResult {
	if v == nil {
		return FileReadResult{}
	}
	return v.(FileReadResult)
}

func asRows(v any) []VMRow {
	if v == nil {
		return nil
	}
	return v.([]VMRow)
}

func (f *Fake) QmClone(_ context.Context, p CloneParams) (TaskUPID, error) {
	v, err := f.next("QmClone", p)
	return asUPID(v), err
}

func (f *Fake) QmSet(_ context.Context, p SetParams) error {
	_, err := f.next("QmSet", p)
	return err
}

func (f *Fake) QmStart(_ context.Context, vmid int) (TaskUPID, error) {
	v, err := f.next("QmStart", vmid)
	return asUPID(v), err
}

func (f *Fake) QmShutdown(_ context.Context, vmid, timeoutSec int, forceStop bool) (TaskUPID, error) {
	v, err := f.next("QmShutdown", []any{vmid, timeoutSec, forceStop})
	return asUPID(v), err
}

func (f *Fake) QmStop(_ context.Context, vmid int) (TaskUPID, error) {
	v, err := f.next("QmStop", vmid)
	return asUPID(v), err
}

func (f *Fake) QmStatus(_ context.Context, vmid int) ([]byte, error) {
	v, err := f.next("QmStatus", vmid)
	return asBytes(v), err
}

func (f *Fake) QmConfig(_ context.Context, vmid int) ([]byte, error) {
	v, err := f.next("QmConfig", vmid)
	return asBytes(v), err
}

func (f *Fake) QmPending(_ context.Context, vmid int) ([]byte, error) {
	v, err := f.next("QmPending", vmid)
	return asBytes(v), err
}

func (f *Fake) QmListSnapshot(_ context.Context, vmid int) ([]byte, error) {
	v, err := f.next("QmListSnapshot", vmid)
	return asBytes(v), err
}

func (f *Fake) QmList(_ context.Context) ([]VMRow, error) {
	v, err := f.next("QmList", nil)
	return asRows(v), err
}

func (f *Fake) QmDestroy(_ context.Context, p QmDestroyParams) (TaskUPID, error) {
	v, err := f.next("QmDestroy", p)
	return asUPID(v), err
}

func (f *Fake) QmUnlock(_ context.Context, vmid int, proof *TaskSettled) error {
	_, err := f.next("QmUnlock", []any{vmid, proof})
	return err
}

func (f *Fake) GuestExecSync(_ context.Context, vmid, timeoutSec int, argv []string) (ExecResult, error) {
	v, err := f.next("GuestExecSync", []any{vmid, timeoutSec, argv})
	return asExec(v), err
}

func (f *Fake) GuestExecAsync(_ context.Context, vmid int, argv []string) (int, error) {
	v, err := f.next("GuestExecAsync", []any{vmid, argv})
	return asInt(v), err
}

func (f *Fake) ExecStatus(_ context.Context, vmid, pid int) (ExecResult, error) {
	v, err := f.next("ExecStatus", []any{vmid, pid})
	return asExec(v), err
}

func (f *Fake) GuestCmd(_ context.Context, vmid int, cmd string) ([]byte, error) {
	v, err := f.next("GuestCmd", []any{vmid, cmd})
	return asBytes(v), err
}

func (f *Fake) FileRead(_ context.Context, vmid int, path string, offset, count int64) (FileReadResult, error) {
	v, err := f.next("FileRead", []any{vmid, path, offset, count})
	return asFileRead(v), err
}

func (f *Fake) FileReadAll(_ context.Context, vmid int, path string) ([]byte, error) {
	v, err := f.next("FileReadAll", []any{vmid, path})
	return asBytes(v), err
}

func (f *Fake) PveshGet(_ context.Context, p PveshPath) ([]byte, error) {
	v, err := f.next("PveshGet", p)
	return asBytes(v), err
}

func (f *Fake) HostVerb(_ context.Context, verb string, stdin io.Reader) ([]byte, error) {
	var payload []byte
	if stdin != nil {
		payload, _ = io.ReadAll(stdin)
	}
	v, err := f.next("HostVerb", []any{verb, string(payload)})
	return asBytes(v), err
}

func (f *Fake) ThinWater(_ context.Context) ([]byte, error) {
	v, err := f.next("ThinWater", nil)
	return asBytes(v), err
}

func (f *Fake) Vgs(_ context.Context) ([]byte, error) {
	v, err := f.next("Vgs", nil)
	return asBytes(v), err
}

func (f *Fake) Sha256(_ context.Context, path string) ([]byte, error) {
	v, err := f.next("Sha256", path)
	return asBytes(v), err
}

func (f *Fake) ISOPath(_ context.Context, volid string) ([]byte, error) {
	v, err := f.next("ISOPath", volid)
	return asBytes(v), err
}

func (f *Fake) ISODelete(_ context.Context, path string) ([]byte, error) {
	v, err := f.next("ISODelete", path)
	return asBytes(v), err
}

func (f *Fake) SSHAudit(_ context.Context, since string) ([]byte, error) {
	v, err := f.next("SSHAudit", since)
	return asBytes(v), err
}

func (f *Fake) TaskStatus(_ context.Context, upid string) ([]byte, error) {
	v, err := f.next("TaskStatus", upid)
	return asBytes(v), err
}

func (f *Fake) TaskLog(_ context.Context, upid string) ([]byte, error) {
	v, err := f.next("TaskLog", upid)
	return asBytes(v), err
}

func (f *Fake) ExposureProbe(_ context.Context, ip string) ([]byte, error) {
	v, err := f.next("ExposureProbe", ip)
	return asBytes(v), err
}

func (f *Fake) IsoAlloc(_ context.Context, volid string, size int64) ([]byte, error) {
	v, err := f.next("IsoAlloc", []any{volid, size})
	return asBytes(v), err
}

func (f *Fake) IsoPut(_ context.Context, localPath, volid string) error {
	_, err := f.next("IsoPut", []any{localPath, volid})
	return err
}

func (f *Fake) LogMirrorProbeDelete(_ context.Context, path string) ([]byte, error) {
	v, err := f.next("LogMirrorProbeDelete", path)
	return asBytes(v), err
}

func (f *Fake) LogMirrorPut(_ context.Context, path string, content []byte) error {
	_, err := f.next("LogMirrorPut", []any{path, content})
	return err
}

func (f *Fake) LogMirrorGet(_ context.Context, path string) ([]byte, error) {
	v, err := f.next("LogMirrorGet", path)
	return asBytes(v), err
}

func (f *Fake) Audit() []AuditRecord { return nil }

var _ Transport = (*Fake)(nil)
var _ Transport = (*SSHTransport)(nil)
