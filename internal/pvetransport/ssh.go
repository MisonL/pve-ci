package pvetransport

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"sync"

	"github.com/MisonL/pve-ci/internal/config"
)

// execFn 是所有远端命令的唯一执行口；测试注入 capture 实现，生产注入 realExec。
type execFn func(ctx context.Context, name string, argv []string, stdin io.Reader) (stdout, stderr []byte, err error)

type SSHTransport struct {
	cfg    *config.Config
	execFn execFn

	mu    sync.Mutex
	audit []AuditRecord
}

func New(cfg *config.Config) *SSHTransport { return &SSHTransport{cfg: cfg, execFn: realExec} }

func newWithExec(cfg *config.Config, fn execFn) *SSHTransport {
	return &SSHTransport{cfg: cfg, execFn: fn}
}

func realExec(ctx context.Context, name string, argv []string, stdin io.Reader) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, name, argv...)
	cmd.Stdin = stdin
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err := cmd.Run()
	return out.Bytes(), errb.Bytes(), err
}

func (t *SSHTransport) Audit() []AuditRecord {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]AuditRecord, len(t.audit))
	copy(out, t.audit)
	return out
}

func (t *SSHTransport) record(method, remote string) {
	t.mu.Lock()
	t.audit = append(t.audit, AuditRecord{Method: method, Remote: remote})
	t.mu.Unlock()
}

// sshArgv 统一加固：固定 host key、禁用交互与代理转发；裸动词放在
// destination 之后（不能有 `--`，它会并入 SSH_ORIGINAL_COMMAND）。
func (t *SSHTransport) sshArgv(verb string) []string {
	argv := []string{
		"-p", strconv.Itoa(t.cfg.SSHPort),
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=10",
		"-o", "StrictHostKeyChecking=yes",
		"-o", "ServerAliveInterval=30",
		"-o", "ServerAliveCountMax=3",
	}
	if t.cfg.IdentityFile != "" {
		argv = append(argv, "-i", t.cfg.IdentityFile, "-o", "IdentitiesOnly=yes")
	}
	if t.cfg.KnownHosts != "" {
		argv = append(argv, "-o", "UserKnownHostsFile="+t.cfg.KnownHosts)
	}
	argv = append(argv, t.cfg.SSHUser+"@"+t.cfg.SSHHost, verb)
	return argv
}

// call 执行一次 wrapper 动词；verb 是封闭集里的裸动词。
func (t *SSHTransport) call(ctx context.Context, method, verb string, stdin io.Reader) ([]byte, error) {
	if stdin == nil {
		stdin = strings.NewReader("")
	}
	t.record(method, verb)
	out, stderr, err := t.execFn(ctx, "ssh", t.sshArgv(verb), stdin)
	if err != nil {
		return nil, fmt.Errorf("%s: ssh %s failed: %w (stderr: %s)", method, verb, err, truncate(string(stderr), 300))
	}
	return out, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// stdinOf 生成换行分隔的参数元组；参数值本身不得含换行（校验器保证）。
func stdinOf(vals ...string) string {
	return strings.Join(vals, "\n") + "\n"
}

// checkCI 校验 vmid 在全局 900-999 且在本配置的 CI 段内。
func (t *SSHTransport) checkCI(vmid int) error {
	if vmid < 900 || vmid > 999 || vmid < t.cfg.VMID.CIStart || vmid > t.cfg.VMID.CIEnd {
		return ErrForbiddenTarget
	}
	return nil
}

func (t *SSHTransport) checkReadAny(vmid int) error {
	if vmid <= 0 || vmid > 999999 {
		return fmt.Errorf("%w: vmid %d", ErrTokenInvalid, vmid)
	}
	return nil
}

func parseUPID(out []byte) (TaskUPID, error) {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		s := strings.TrimSpace(lines[i])
		if strings.HasPrefix(s, "UPID:") {
			if err := validUPIDToken(s); err != nil {
				return "", err
			}
			return TaskUPID(s), nil
		}
	}
	return "", fmt.Errorf("no UPID in output: %q", truncate(string(out), 200))
}

// parseUPIDOptional：PVE 9 的 qm 子命令常在退出码 0 时只打印提示而不返回 UPID；
// 此时视为任务已在前台完成，返回空 UPID。格式错误的 UPID 仍然报错。
func parseUPIDOptional(out []byte) (TaskUPID, error) {
	upid, err := parseUPID(out)
	if err != nil && strings.HasPrefix(err.Error(), "no UPID in output") {
		return "", nil
	}
	return upid, err
}

type qgaExec struct {
	PID      int      `json:"pid"`
	Exited   flexBool `json:"exited"`
	ExitCode *int     `json:"exitcode"`
	OutData  string   `json:"out-data"`
	ErrData  string   `json:"err-data"`
}

func parseExecResult(out []byte) (ExecResult, error) {
	var q qgaExec
	if err := json.Unmarshal(bytes.TrimSpace(out), &q); err != nil {
		return ExecResult{}, fmt.Errorf("parse guest exec json: %w (raw: %q)", err, truncate(string(out), 200))
	}
	res := ExecResult{Pid: q.PID, Exited: bool(q.Exited)}
	if q.ExitCode != nil {
		res.ExitCode = *q.ExitCode
	}
	// `qm guest exec` 已把 GA 的 base64 输出解码成纯文本（CRLF 以 JSON 转义表示），
	// 不能再解一次 base64——那会把正常输出判成非法字符。
	res.OutData = []byte(q.OutData)
	res.ErrData = []byte(q.ErrData)
	return res, nil
}

// readLines 读取行式参数元组（小载荷），并截断尾随空行。
func readLines(r io.Reader, max int64) ([]string, error) {
	data, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("%w: stdin payload too large", ErrTokenInvalid)
	}
	s := strings.TrimSuffix(string(data), "\n")
	if s == "" {
		return nil, nil
	}
	return strings.Split(s, "\n"), nil
}

// readParamLine 读取 framed 动词的参数行。
func readParamLine(r io.Reader) (string, io.Reader, error) {
	br := bufio.NewReader(r)
	line, err := br.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", nil, err
	}
	if len(line) > maxPayloadLine {
		return "", nil, fmt.Errorf("%w: params line too long", ErrTokenInvalid)
	}
	return strings.TrimSuffix(line, "\n"), br, nil
}

// readFileRead 只在这一处解析 agent/file-read 响应。
func readFileReadResponse(out []byte) (FileReadResult, error) {
	// truncated 在 QGA 侧是 bool，部分 PVE 版本串成 0/1，统一用 flexBool 兼容。
	// PVE 的 file-read 直接返回 {"bytes-read":N,"content":"<base64>"}（GA 原始字段叫 buffer，
	// 经 pvesh 展开后是 content）；两个都认，优先 content。
	var resp struct {
		Content   string   `json:"content"`
		BytesRead int64    `json:"bytes-read"`
		Truncated flexBool `json:"truncated"`
		Result    struct {
			Buffer    string   `json:"buffer"`
			Truncated flexBool `json:"truncated"`
			BytesRead int64    `json:"bytes-read"`
		} `json:"result"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out), &resp); err != nil {
		return FileReadResult{}, fmt.Errorf("parse file-read json: %w (raw: %q)", err, truncate(string(out), 200))
	}
	raw := resp.Content
	bytesRead := resp.BytesRead
	truncated := bool(resp.Truncated)
	if raw == "" && resp.Result.Buffer != "" {
		raw = resp.Result.Buffer
		bytesRead = resp.Result.BytesRead
		truncated = bool(resp.Result.Truncated)
	}
	data, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return FileReadResult{}, fmt.Errorf("decode file-read buffer: %w", err)
	}
	return FileReadResult{Data: data, Truncated: truncated, BytesRead: bytesRead}, nil
}

type flexBool bool

func (b *flexBool) UnmarshalJSON(data []byte) error {
	switch strings.TrimSpace(string(data)) {
	case "true", "1":
		*b = true
	case "false", "0":
		*b = false
	default:
		return fmt.Errorf("flexBool: invalid %s", data)
	}
	return nil
}

// render 把枚举路径渲染成 pvesh GET 路径。template 是配置里的模板 VMID：
// 宿主 wrapper 的 check_vmid_read 只放行"模板 VMID 或 9xx"，渲染端必须同口径。
func (p PveshPath) render(node string, template int) (string, error) {
	switch p.Kind {
	case PNodeStatus:
		return "/nodes/" + node + "/status", nil
	case PStorageContent, PStorageStatus:
		if err := validStorageName(p.Storage); err != nil {
			return "", err
		}
		leaf := "content"
		if p.Kind == PStorageStatus {
			leaf = "status"
		}
		return "/nodes/" + node + "/storage/" + p.Storage + "/" + leaf, nil
	case PTasksList:
		return "/nodes/" + node + "/tasks", nil
	case PTasksStatus, PTasksLog:
		if err := validUPIDToken(p.UPID); err != nil {
			return "", err
		}
		leaf := "status"
		if p.Kind == PTasksLog {
			leaf = "log"
		}
		return "/nodes/" + node + "/tasks/" + p.UPID + "/" + leaf, nil
	case PQemuPending, PQemuStatusCurrent, PQemuConfig:
		if err := tcheckReadVmid(p.VMID, template); err != nil {
			return "", err
		}
		leaf := "pending"
		switch p.Kind {
		case PQemuStatusCurrent:
			leaf = "status/current"
		case PQemuConfig:
			// PVE 9 的 status/current 不含 digest，配置 digest 只在 /config
			leaf = "config"
		}
		return fmt.Sprintf("/nodes/%s/qemu/%d/%s", node, p.VMID, leaf), nil
	}
	return "", fmt.Errorf("%w: pvesh kind %d", ErrTokenInvalid, p.Kind)
}

// tcheckReadVmid 与宿主 check_vmid_read 同口径：模板 VMID 或 9xx（控制器不得放宽到
// 任意正整数，否则运行期才被宿主拒）。
func tcheckReadVmid(vmid, template int) error {
	s := strconv.Itoa(vmid)
	if s == strconv.Itoa(template) || reVmidDigits.MatchString(s) {
		return nil
	}
	return fmt.Errorf("%w: vmid %d", ErrTokenInvalid, vmid)
}
