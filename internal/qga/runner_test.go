package qga

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/pvetransport"
)

func fastRunner(t *testing.T, f *pvetransport.Fake) *Runner {
	t.Helper()
	return &Runner{
		T:     f,
		Now:   func() time.Time { return time.Unix(1765600000, 0) },
		Sleep: func(ctx context.Context, d time.Duration) {},
	}
}

// 终态只能读一次：读到即返回；再读报 rc=29 也不能丢掉已读结果；读不到=unknown。
func TestExecStatusTerminalReadOnce(t *testing.T) {
	f := pvetransport.NewFake().
		On("GuestExecAsync", 4200, nil).
		On("ExecStatus", pvetransport.ExecResult{Pid: 4200, Exited: true, ExitCode: 0, OutData: []byte("ok")}, nil)
	r := fastRunner(t, f)
	res, err := r.RunStep(context.Background(), 912, StepExec{ID: "selftest", Args: []string{"C:\\ci\\x.exe"}, Timeout: time.Minute})
	if err != nil {
		t.Fatalf("RunStep: %v", err)
	}
	if !res.Exited || res.ExitCode != 0 || string(res.OutData) != "ok" {
		t.Fatalf("result = %+v", res)
	}

	// 读不到终态（模拟进程消失/终态已丢）→ ErrUnknown，绝不臆造结果
	f2 := pvetransport.NewFake().
		On("GuestExecAsync", 4201, nil).
		On("ExecStatus", nil, errors.New(`PID 4201 does not exist`))
	r2 := fastRunner(t, f2)
	_, err = r2.RunStep(context.Background(), 912, StepExec{ID: "selftest", Args: []string{"C:\\ci\\x.exe"}, Timeout: time.Minute})
	if !errors.Is(err, ErrUnknown) {
		t.Fatalf("missing terminal err = %v, want ErrUnknown", err)
	}
}

// 超时路径：taskkill 后进程仍活（拿不到终止证据）→ VM poisoned，后继不得调度。
func TestTimeoutTaskkillEvidenceMissingPoisonsVM(t *testing.T) {
	alive := pvetransport.ExecResult{Pid: 4300, Exited: false}
	f := pvetransport.NewFake().
		On("GuestExecAsync", 4300, nil).
		On("ExecStatus", alive, nil).
		On("ExecStatus", alive, nil).
		On("ExecStatus", alive, nil).
		On("GuestExecSync", pvetransport.ExecResult{Pid: 4301, Exited: true, ExitCode: 0}, nil) // taskkill
	for i := 0; i < killVerifyPolls; i++ { // 复核窗口跑满，进程始终活着 → poisoned
		f.On("ExecStatus", alive, nil)
	}
	err := RunStepWithClock(context.Background(), f, 912, StepExec{ID: "gui", Args: []string{"C:\\ci\\g.exe"}, Timeout: 5 * time.Second}, testClock())
	if err == nil {
		t.Fatal("timeout with surviving process must fail")
	}
	if !errors.Is(err, ErrPoisoned) {
		t.Fatalf("err = %v, want ErrPoisoned", err)
	}
	// 窗口必须真的跑满：只 poll 两次就判 poisoned 会误伤（真机 QGA 反映退出可能要几秒）。
	if n := f.CallsOf("ExecStatus"); n != 3+killVerifyPolls {
		t.Fatalf("verify window = %d exec-status calls, want %d", n, 3+killVerifyPolls)
	}
}

// 超时路径：taskkill 后确认退出 → 返回超时错误（可判 test_timeout/infra_timeout），不算 poisoned。
func TestTimeoutWithKillEvidence(t *testing.T) {
	alive := pvetransport.ExecResult{Pid: 4400, Exited: false}
	f := pvetransport.NewFake().
		On("GuestExecAsync", 4400, nil).
		On("ExecStatus", alive, nil).
		On("GuestExecSync", pvetransport.ExecResult{Pid: 4401, Exited: true, ExitCode: 0}, nil).
		On("ExecStatus", nil, errors.New(`PID 4400 does not exist`))
	err := RunStepWithClock(context.Background(), f, 912, StepExec{ID: "mi", Args: []string{"C:\\ci\\m.exe"}, Timeout: 1 * time.Second}, testClock())
	if err == nil || errors.Is(err, ErrPoisoned) {
		t.Fatalf("err = %v, want plain timeout", err)
	}
	if !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("err = %v, want timeout", err)
	}
}

// taskkill 本身失败时，仍按 spec 判 poisoned（无法证明终止），但必须带上 taskkill 的失败原因：
// 否则事后只能看到「still alive after taskkill」，分不清是杀不掉还是杀命令本身挂了。
func TestTimeoutTaskkillFailureStillPoisonedButExplainsWhy(t *testing.T) {
	alive := pvetransport.ExecResult{Pid: 4600, Exited: false}
	f := pvetransport.NewFake().
		On("GuestExecAsync", 4600, nil).
		On("ExecStatus", alive, nil).
		On("GuestExecSync", pvetransport.ExecResult{}, errors.New("guest exec transport failure"))
	for i := 0; i < killVerifyPolls; i++ {
		f.On("ExecStatus", alive, nil)
	}
	err := RunStepWithClock(context.Background(), f, 912, StepExec{ID: "s", Args: []string{"C:\\ci\\x.exe"}, Timeout: 1 * time.Second}, testClock())
	if err == nil {
		t.Fatal("expected error")
	}
	if !errors.Is(err, ErrPoisoned) {
		t.Fatalf("unprovable termination must stay poisoned: %v", err)
	}
	if !strings.Contains(err.Error(), "taskkill") {
		t.Fatalf("err = %v, want taskkill failure named", err)
	}
}

// taskkill 成功但进程在复核窗口内退出：应报普通超时（可判 test_timeout），不是 poisoned。
func TestTimeoutKillVerifiedAfterExtraPoll(t *testing.T) {
	alive := pvetransport.ExecResult{Pid: 4700, Exited: false}
	gone := pvetransport.ExecResult{Pid: 4700, Exited: true, ExitCode: 1}
	f := pvetransport.NewFake().
		On("GuestExecAsync", 4700, nil).
		On("ExecStatus", alive, nil).
		On("GuestExecSync", pvetransport.ExecResult{Pid: 4701, Exited: true, ExitCode: 0}, nil)
	// QGA 可能要几秒才反映退出：前 3 次仍报活着，第 4 次才拿到终止证据。
	// 旧的 2 次窗口会在这里误判 poisoned（test_timeout 被降级成可重试的 infra_failed）。
	for i := 0; i < 3; i++ {
		f.On("ExecStatus", alive, nil)
	}
	f.On("ExecStatus", gone, nil)
	err := RunStepWithClock(context.Background(), f, 912, StepExec{ID: "s", Args: []string{"C:\\ci\\x.exe"}, Timeout: 1 * time.Second}, testClock())
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if errors.Is(err, ErrPoisoned) {
		t.Fatalf("verified termination must not be poisoned: %v", err)
	}
	if !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("err = %v, want timeout", err)
	}
}

// 测试用时钟：每次 Now 前进 1s，让 deadline 必然过期但不真实等待。
type stepClock struct{ n int64 }

func (c *stepClock) Now() time.Time {
	return time.Unix(1765600000, 0).Add(time.Duration(c.n) * time.Second)
}
func (c *stepClock) Advance() { c.n += 2 }

func testClock() *stepClock { return &stepClock{} }

func RunStepWithClock(ctx context.Context, t pvetransport.Transport, vmid int, spec StepExec, clk *stepClock) error {
	r := &Runner{T: t, Now: clk.Now, Sleep: func(context.Context, time.Duration) { clk.Advance() }}
	_, err := r.RunStep(ctx, vmid, spec)
	return err
}
