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
		T: f,
		Now: func() time.Time { return time.Unix(1765600000, 0) },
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
		On("GuestExecSync", pvetransport.ExecResult{Pid: 4301, Exited: true, ExitCode: 0}, nil). // taskkill
		On("ExecStatus", alive, nil).                                                             // 验证 1：仍活着
		On("ExecStatus", alive, nil)                                                              // 验证 2：仍活着 → poisoned
	if err := RunStepWithClock(context.Background(), f, 912, StepExec{ID: "gui", Args: []string{"C:\\ci\\g.exe"}, Timeout: 5 * time.Second}, testClock()); err == nil {
		t.Fatal("timeout with surviving process must fail")
	} else if !errors.Is(err, ErrPoisoned) {
		t.Fatalf("err = %v, want ErrPoisoned", err)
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

// 测试用时钟：每次 Now 前进 1s，让 deadline 必然过期但不真实等待。
type stepClock struct{ n int64 }

func (c *stepClock) Now() time.Time { return time.Unix(1765600000, 0).Add(time.Duration(c.n) * time.Second) }
func (c *stepClock) Advance()        { c.n += 2 }

func testClock() *stepClock { return &stepClock{} }

func RunStepWithClock(ctx context.Context, t pvetransport.Transport, vmid int, spec StepExec, clk *stepClock) error {
	r := &Runner{T: t, Now: clk.Now, Sleep: func(context.Context, time.Duration) { clk.Advance() }}
	_, err := r.RunStep(ctx, vmid, spec)
	return err
}
