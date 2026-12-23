// Package qga：guest 执行编排。异步模板 + exec-status 轮询；终态读到即返回（丢失=unknown）；
// 超时先 taskkill /T 进程树并验证终止证据，拿不到证据判 poisoned（spec §5.4/§5.11.2）。
package qga

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/MisonL/pve-ci/internal/pvetransport"
)

var (
	ErrUnknown     = errors.New("exec result unknown")
	ErrPoisoned    = errors.New("vm poisoned: termination evidence missing")
	ErrStepTimeout = errors.New("step timeout")
)

type StepExec struct {
	ID      string
	Args    []string
	Timeout time.Duration
}

type Attestation struct {
	Nonce       string
	MachineGUID string
	BootID      string
	NetMac      string
}

type Runner struct {
	T            pvetransport.Transport
	Now          func() time.Time
	Sleep        func(ctx context.Context, d time.Duration)
	PollInterval time.Duration
}

func (r *Runner) defaults() {
	if r.Now == nil {
		r.Now = time.Now
	}
	if r.Sleep == nil {
		r.Sleep = sleepCtx
	}
	if r.PollInterval == 0 {
		r.PollInterval = 2 * time.Second
	}
}

func isTerminalLost(err error) bool {
	s := err.Error()
	return strings.Contains(s, "does not exist") || strings.Contains(s, "rc=29") || strings.Contains(s, "PID")
}

// RunStep 异步执行 argv，轮询到终态；超时走 taskkill 进程树协议。
func (r *Runner) RunStep(ctx context.Context, vmid int, spec StepExec) (pvetransport.ExecResult, error) {
	r.defaults()
	start := r.Now()
	pid, err := r.T.GuestExecAsync(ctx, vmid, spec.Args)
	if err != nil {
		return pvetransport.ExecResult{}, err
	}
	for iter := 0; ; iter++ {
		if iter >= 100000 {
			return pvetransport.ExecResult{}, fmt.Errorf("%w: step %s poll cap exceeded", ErrUnknown, spec.ID)
		}
		if r.Now().Sub(start) > spec.Timeout {
			return r.killAndVerify(ctx, vmid, pid, spec)
		}
		res, err := r.T.ExecStatus(ctx, vmid, pid)
		if err != nil {
			if isTerminalLost(err) {
				// 终态读不到：不判绿不判失败，交上层 unknown→reconcile
				return pvetransport.ExecResult{}, fmt.Errorf("%w: step %s pid %d: %v", ErrUnknown, spec.ID, pid, err)
			}
			return pvetransport.ExecResult{}, err
		}
		if res.Exited {
			return res, nil
		}
		r.Sleep(ctx, r.PollInterval)
	}
}

// killVerifyPolls 是 taskkill 之后复核终止证据的轮询次数。
//
// 复核窗口太短会误判：真机上 QGA 的 exec-status 可能要几秒才反映进程已退出，
// 窗口一过就报 poisoned，而 poisoned 会被上层归成可重试的 infra_failed，
// 白白重克隆一台 VM。窗口够长则只把「确实还活着」判成 poisoned。
const killVerifyPolls = 8

func (r *Runner) killAndVerify(ctx context.Context, vmid, pid int, spec StepExec) (pvetransport.ExecResult, error) {
	// taskkill /T /F /PID：连进程树一起杀。/PID 不能省——裸位置参数不是 taskkill 的语法，
	// 它会直接报错退出，进程一个都没杀，然后复核窗口只能把一次普通超时误判成 poisoned。
	// 退出码同样不可信（终止证据以 exec-status 复核为准），但必须留在信息里：
	// 无法证明终止按 spec §5.11.2 判 poisoned，事后要能分辨「杀不掉进程」「杀命令参数错了」和「transport 挂了」。
	killRes, killErr := r.T.GuestExecSync(ctx, vmid, 30, []string{"taskkill", "/T", "/F", "/PID", strconv.Itoa(pid)})
	killNote := ""
	if killErr != nil {
		killNote = "; taskkill failed: " + killErr.Error()
	} else if killRes.ExitCode != 0 {
		killNote = fmt.Sprintf("; taskkill exit %d: %s", killRes.ExitCode, killOutput(killRes))
	}
	for attempt := 0; attempt < killVerifyPolls; attempt++ {
		res, err := r.T.ExecStatus(ctx, vmid, pid)
		if err != nil && isTerminalLost(err) {
			return pvetransport.ExecResult{}, fmt.Errorf("%w: step %s after %s (process tree killed)", ErrStepTimeout, spec.ID, spec.Timeout)
		}
		if err != nil {
			return pvetransport.ExecResult{}, fmt.Errorf("%w: step %s pid %d; exec-status failed: %v%s",
				ErrPoisoned, spec.ID, pid, err, killNote)
		}
		if res.Exited {
			return pvetransport.ExecResult{}, fmt.Errorf("%w: step %s after %s (wrapped process exited via taskkill)", ErrStepTimeout, spec.ID, spec.Timeout)
		}
		r.Sleep(ctx, r.PollInterval)
	}
	return pvetransport.ExecResult{}, fmt.Errorf("%w: step %s pid %d still alive after taskkill%s",
		ErrPoisoned, spec.ID, pid, killNote)
}

// killOutput 取 taskkill 自己的话（stderr 优先），尾部截断；空输出时给占位符，
// 保证消息始终能看出「taskkill 退出码非零，但没有可读输出」。
func killOutput(res pvetransport.ExecResult) string {
	s := strings.TrimSpace(string(res.ErrData))
	if s == "" {
		s = strings.TrimSpace(string(res.OutData))
	}
	if s == "" {
		return "(no output)"
	}
	if len(s) > 200 {
		s = "..." + s[len(s)-200:]
	}
	return s
}

// guidScript 用 -EncodedCommand（UTF-16LE base64）拿到 MachineGuid 与 boot 时间；
// 命令表达式是常量，不进任何 shell 拼接。
const guidScript = `$g=(Get-ItemProperty 'HKLM:\SOFTWARE\Microsoft\Cryptography').MachineGuid;` +
	`$b=(Get-CimInstance Win32_OperatingSystem).LastBootUpTime.ToUniversalTime().ToString('yyyyMMddHHmmss');` +
	`Write-Output ("GUID=$g BOOT=$b")`

func encodePS(s string) string {
	u := utf16.Encode([]rune(s))
	b := make([]byte, len(u)*2)
	for i, v := range u {
		b[i*2] = byte(v)
		b[i*2+1] = byte(v >> 8)
	}
	return base64Std(b)
}

var b64Enc = base64.StdEncoding

func base64Std(b []byte) string { return b64Enc.EncodeToString(b) }

// Bootstrap：QGA ping 就绪 + 稳定性复核后取指纹（MachineGuid / bootId / 首块网卡 MAC）。
func (r *Runner) Bootstrap(ctx context.Context, vmid int, deadline time.Time) (Attestation, error) {
	r.defaults()
	for attempt := 0; ; attempt++ {
		// 取消/租约丢失时立刻收口：否则 ping 循环会一直跑到 60s 的启动窗口。
		if cerr := ctx.Err(); cerr != nil {
			return Attestation{}, fmt.Errorf("qga bootstrap: %w", cerr)
		}
		if _, err := r.T.GuestCmd(ctx, vmid, "ping"); err == nil {
			break
		}
		if r.Now().After(deadline) || attempt >= 500 {
			return Attestation{}, fmt.Errorf("qga bootstrap: ping deadline exceeded")
		}
		r.Sleep(ctx, r.PollInterval)
	}
	// 稳定性窗：连续 3 次 ping 成功（真实环境配合 PollInterval=2s 约 6s，外层另有 60s 长窗）
	for i := 0; i < 3; i++ {
		if cerr := ctx.Err(); cerr != nil {
			return Attestation{}, fmt.Errorf("qga bootstrap: %w", cerr)
		}
		r.Sleep(ctx, r.PollInterval)
		if _, err := r.T.GuestCmd(ctx, vmid, "ping"); err != nil {
			return Attestation{}, fmt.Errorf("qga bootstrap: flaky ping: %w", err)
		}
	}

	res, err := r.T.GuestExecSync(ctx, vmid, 60, []string{"powershell", "-NoProfile", "-EncodedCommand", encodePS(guidScript)})
	if err != nil {
		return Attestation{}, fmt.Errorf("qga bootstrap: fingerprint: %w", err)
	}
	out := strings.TrimSpace(string(res.OutData))
	var att Attestation
	for _, part := range strings.Fields(out) {
		if v, ok := strings.CutPrefix(part, "GUID="); ok {
			att.MachineGUID = v
		}
		if v, ok := strings.CutPrefix(part, "BOOT="); ok {
			att.BootID = v
		}
	}
	if att.MachineGUID == "" || att.BootID == "" {
		return Attestation{}, fmt.Errorf("qga bootstrap: fingerprint unparsable: %q", out)
	}
	if raw, err := r.T.GuestCmd(ctx, vmid, "network-get-interfaces"); err == nil {
		att.NetMac = firstMac(raw)
	}
	return att, nil
}

// firstMac 从 network-get-interfaces 输出里取首个非全零 MAC（best-effort）。
func firstMac(raw []byte) string {
	s := string(raw)
	for _, tok := range strings.Split(s, `"`) {
		t := strings.ToLower(strings.TrimSpace(tok))
		if len(t) == 17 && t[2] == ':' && t[5] == ':' && t != "00:00:00:00:00:00" {
			ok := true
			for _, r := range t {
				if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r == ':') {
					ok = false
					break
				}
			}
			if ok {
				return t
			}
		}
	}
	return ""
}

// sleepCtx 是可被取消打断的等待：取消后不睡满，启动轮询能立刻返回。
func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
