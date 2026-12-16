package pvetransport

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os/exec"
	"path"
	"strconv"
	"strings"
	"sync"

	"github.com/MisonL/pve-ci/internal/config"
)

// execFn 是所有远端命令的唯一执行口；测试注入 capture 实现，生产注入 realExec。
type execFn func(ctx context.Context, name string, argv []string, stdin string) (stdout, stderr []byte, err error)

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

func realExec(ctx context.Context, name string, argv []string, stdin string) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, name, argv...)
	cmd.Stdin = strings.NewReader(stdin)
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

// call 执行一次 ssh：remote 必须是常量模板（变量只在 stdin）。
func (t *SSHTransport) call(ctx context.Context, method, remote, stdin string) ([]byte, error) {
	argv := []string{
		"-p", strconv.Itoa(t.cfg.SSHPort),
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=10",
		"-o", "ServerAliveInterval=30",
		"-o", "ServerAliveCountMax=3",
		t.cfg.SSHUser + "@" + t.cfg.SSHHost,
		remote,
	}
	t.record(method, remote)
	out, stderr, err := t.execFn(ctx, "ssh", argv, stdin)
	if err != nil {
		return nil, fmt.Errorf("%s: ssh failed: %w (stderr: %s)", method, err, truncate(string(stderr), 300))
	}
	return out, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// varPrefix 生成 n 个 IFS= read 的常量前缀。
func varPrefix(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "IFS= read -r V%d; ", i)
	}
	return b.String()
}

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
	ExitCode *int   `json:"exitcode"`
	OutData  string `json:"out-data"`
	ErrData  string `json:"err-data"`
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

func (t *SSHTransport) QmClone(ctx context.Context, p CloneParams) (TaskUPID, error) {
	if p.TemplateID != t.cfg.VMID.Template {
		return "", fmt.Errorf("%w: template id %d", ErrTokenInvalid, p.TemplateID)
	}
	if err := t.checkCI(p.VMID); err != nil {
		return "", fmt.Errorf("%w: clone target %d", ErrTokenInvalid, p.VMID)
	}
	if err := validName(p.Name); err != nil {
		return "", err
	}
	if err := ValidDescriptionAnchor(p.Description); err != nil {
		return "", err
	}
	remote := varPrefix(4) + `exec qm clone "$V0" "$V1" --full 0 --name "$V2" --description "$V3"`
	out, err := t.call(ctx, "QmClone", remote, stdinOf(strconv.Itoa(p.TemplateID), strconv.Itoa(p.VMID), p.Name, p.Description))
	if err != nil {
		return "", err
	}
	// PVE 9 的 qm clone 在前台完成任务时只输出任务日志、不给 UPID；退出码 0 即表示克隆已结束
	return parseUPIDOptional(out)
}

func (t *SSHTransport) QmSet(ctx context.Context, p SetParams) error {
	if err := t.checkCI(p.VMID); err != nil {
		return err
	}
	type flagVal struct{ flag, val string }
	var opts []flagVal
	if p.Protection != nil {
		if *p.Protection != 0 && *p.Protection != 1 {
			return fmt.Errorf("%w: protection %d", ErrTokenInvalid, *p.Protection)
		}
		opts = append(opts, flagVal{"--protection", strconv.Itoa(*p.Protection)})
	}
	if p.Tags != nil {
		if !reTags.MatchString(*p.Tags) {
			return fmt.Errorf("%w: tags %q", ErrTokenInvalid, *p.Tags)
		}
		opts = append(opts, flagVal{"--tags", *p.Tags})
	}
	if p.Digest != nil {
		if !reDigest.MatchString(*p.Digest) {
			return fmt.Errorf("%w: digest %q", ErrTokenInvalid, *p.Digest)
		}
		opts = append(opts, flagVal{"--digest", *p.Digest})
	}
	if p.Description != nil {
		if err := ValidDescriptionAnchor(*p.Description); err != nil {
			return err
		}
		opts = append(opts, flagVal{"--description", *p.Description})
	}
	if p.SCSIISO != nil {
		if !reSCSIVolid.MatchString(*p.SCSIISO) {
			return fmt.Errorf("%w: scsi volid %q", ErrTokenInvalid, *p.SCSIISO)
		}
		opts = append(opts, flagVal{"--scsi1", *p.SCSIISO})
	}
	if p.DeleteDrive != nil {
		switch *p.DeleteDrive {
		case "scsi1", "ide2", "sata1", "scsi0":
		default:
			return fmt.Errorf("%w: delete drive %q", ErrTokenInvalid, *p.DeleteDrive)
		}
		opts = append(opts, flagVal{"--delete", *p.DeleteDrive})
	}
	if len(opts) == 0 {
		return fmt.Errorf("%w: QmSet without options", ErrTokenInvalid)
	}
	var b strings.Builder
	b.WriteString(varPrefix(len(opts) + 1))
	b.WriteString(`exec qm set "$V0"`)
	vals := []string{strconv.Itoa(p.VMID)}
	for i, o := range opts {
		fmt.Fprintf(&b, ` %s "$V%d"`, o.flag, i+1)
		vals = append(vals, o.val)
	}
	_, err := t.call(ctx, "QmSet", b.String(), stdinOf(vals...))
	return err
}

func (t *SSHTransport) QmStart(ctx context.Context, vmid int) (TaskUPID, error) {
	if err := t.checkCI(vmid); err != nil {
		return "", err
	}
	out, err := t.call(ctx, "QmStart", varPrefix(1)+`exec qm start "$V0"`, stdinOf(strconv.Itoa(vmid)))
	if err != nil {
		return "", err
	}
	return parseUPIDOptional(out)
}

func (t *SSHTransport) QmShutdown(ctx context.Context, vmid, timeoutSec int, forceStop bool) (TaskUPID, error) {
	if err := t.checkCI(vmid); err != nil {
		return "", err
	}
	if timeoutSec < 1 || timeoutSec > 600 {
		return "", fmt.Errorf("%w: shutdown timeout %d", ErrTokenInvalid, timeoutSec)
	}
	remote := varPrefix(2) + `exec qm shutdown "$V0" --timeout "$V1" --forceStop ` + boolFlag(forceStop)
	out, err := t.call(ctx, "QmShutdown", remote, stdinOf(strconv.Itoa(vmid), strconv.Itoa(timeoutSec)))
	if err != nil {
		return "", err
	}
	return parseUPIDOptional(out)
}

func (t *SSHTransport) QmStop(ctx context.Context, vmid int) (TaskUPID, error) {
	if err := t.checkCI(vmid); err != nil {
		return "", err
	}
	out, err := t.call(ctx, "QmStop", varPrefix(1)+`exec qm stop "$V0" --overrule-shutdown 1`, stdinOf(strconv.Itoa(vmid)))
	if err != nil {
		return "", err
	}
	return parseUPIDOptional(out)
}

func (t *SSHTransport) simpleQm(ctx context.Context, method, verb string, vmid int) ([]byte, error) {
	if err := t.checkReadAny(vmid); err != nil {
		return nil, err
	}
	return t.call(ctx, method, varPrefix(1)+`exec qm `+verb+` "$V0"`, stdinOf(strconv.Itoa(vmid)))
}

func (t *SSHTransport) QmStatus(ctx context.Context, vmid int) ([]byte, error) {
	return t.simpleQm(ctx, "QmStatus", "status", vmid)
}

func (t *SSHTransport) QmConfig(ctx context.Context, vmid int) ([]byte, error) {
	return t.simpleQm(ctx, "QmConfig", "config", vmid)
}

func (t *SSHTransport) QmPending(ctx context.Context, vmid int) ([]byte, error) {
	return t.simpleQm(ctx, "QmPending", "pending", vmid)
}

func (t *SSHTransport) QmListSnapshot(ctx context.Context, vmid int) ([]byte, error) {
	return t.simpleQm(ctx, "QmListSnapshot", "listsnapshot", vmid)
}

func (t *SSHTransport) QmList(ctx context.Context) ([]VMRow, error) {
	out, err := t.call(ctx, "QmList", `exec qm list`, "")
	if err != nil {
		return nil, err
	}
	var rows []VMRow
	for i, line := range strings.Split(string(out), "\n") {
		if i == 0 || strings.TrimSpace(line) == "" {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 3 {
			return nil, fmt.Errorf("QmList: unexpected line %q", line)
		}
		vmid, err := strconv.Atoi(f[0])
		if err != nil {
			return nil, fmt.Errorf("QmList: bad vmid in %q", line)
		}
		rows = append(rows, VMRow{VMID: vmid, Name: f[1], Status: f[2]})
	}
	return rows, nil
}

func (t *SSHTransport) QmDestroy(ctx context.Context, p QmDestroyParams) (TaskUPID, error) {
	if err := t.checkCI(p.VMID); err != nil {
		return "", err
	}
	remote := varPrefix(1) + `exec qm destroy "$V0" --purge`
	if p.SkiplockProof != nil {
		if err := validUPIDToken(p.SkiplockProof.UPID); err != nil {
			return "", err
		}
		remote += ` --skiplock`
	}
	out, err := t.call(ctx, "QmDestroy", remote, stdinOf(strconv.Itoa(p.VMID)))
	if err != nil {
		return "", err
	}
	return parseUPIDOptional(out)
}

// QmUnlock 清残留锁；没有「任务已收敛」证明（TaskSettled）一律拒绝——spec §5.11.4。
func (t *SSHTransport) QmUnlock(ctx context.Context, vmid int, proof *TaskSettled) error {
	if err := t.checkCI(vmid); err != nil {
		return err
	}
	if proof == nil {
		return fmt.Errorf("%w: unlock without settled-task proof", ErrTokenInvalid)
	}
	if !strings.HasPrefix(proof.Status, "settled") && !strings.HasPrefix(proof.Status, "stopped") {
		return fmt.Errorf("%w: unlock proof status %q not settled", ErrTokenInvalid, proof.Status)
	}
	if proof.UPID != "" {
		if err := validUPIDToken(proof.UPID); err != nil {
			return err
		}
	}
	_, err := t.call(ctx, "QmUnlock", varPrefix(1)+`exec qm unlock "$V0"`, stdinOf(strconv.Itoa(vmid)))
	return err
}

func boolFlag(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func (t *SSHTransport) checkArgv(argv []string) error {
	if len(argv) == 0 || len(argv) > 64 {
		return fmt.Errorf("%w: argv size %d", ErrTokenInvalid, len(argv))
	}
	for _, a := range argv {
		if err := validGuestArg(a); err != nil {
			return err
		}
	}
	return nil
}

func (t *SSHTransport) GuestExecSync(ctx context.Context, vmid, timeoutSec int, argv []string) (ExecResult, error) {
	if err := t.checkCI(vmid); err != nil {
		return ExecResult{}, err
	}
	if timeoutSec < 1 || timeoutSec > 7200 {
		return ExecResult{}, fmt.Errorf("%w: timeout %d", ErrTokenInvalid, timeoutSec)
	}
	if err := t.checkArgv(argv); err != nil {
		return ExecResult{}, err
	}
	var b strings.Builder
	b.WriteString(varPrefix(2 + len(argv)))
	b.WriteString(`exec qm guest exec "$V0" --synchronous 1 --timeout "$V1" --`)
	for i := range argv {
		fmt.Fprintf(&b, ` "$V%d"`, 2+i)
	}
	vals := []string{strconv.Itoa(vmid), strconv.Itoa(timeoutSec)}
	vals = append(vals, argv...)
	out, err := t.call(ctx, "GuestExecSync", b.String(), stdinOf(vals...))
	if err != nil {
		return ExecResult{}, err
	}
	return parseExecResult(out)
}

func (t *SSHTransport) GuestExecAsync(ctx context.Context, vmid int, argv []string) (int, error) {
	if err := t.checkCI(vmid); err != nil {
		return 0, err
	}
	if err := t.checkArgv(argv); err != nil {
		return 0, err
	}
	var b strings.Builder
	b.WriteString(varPrefix(1 + len(argv)))
	b.WriteString(`exec qm guest exec "$V0" --synchronous 0 --`)
	for i := range argv {
		fmt.Fprintf(&b, ` "$V%d"`, 1+i)
	}
	vals := []string{strconv.Itoa(vmid)}
	vals = append(vals, argv...)
	out, err := t.call(ctx, "GuestExecAsync", b.String(), stdinOf(vals...))
	if err != nil {
		return 0, err
	}
	res, err := parseExecResult(out)
	if err != nil {
		return 0, err
	}
	if res.Pid == 0 {
		return 0, fmt.Errorf("GuestExecAsync: no pid in response")
	}
	return res.Pid, nil
}

func (t *SSHTransport) ExecStatus(ctx context.Context, vmid, pid int) (ExecResult, error) {
	if err := t.checkCI(vmid); err != nil {
		return ExecResult{}, err
	}
	if pid <= 0 {
		return ExecResult{}, fmt.Errorf("%w: pid %d", ErrTokenInvalid, pid)
	}
	out, err := t.call(ctx, "ExecStatus", varPrefix(2)+`exec qm guest exec-status "$V0" "$V1"`,
		stdinOf(strconv.Itoa(vmid), strconv.Itoa(pid)))
	if err != nil {
		return ExecResult{}, err
	}
	return parseExecResult(out)
}

var guestCmds = map[string]bool{"ping": true, "info": true, "network-get-interfaces": true, "get-time": true}

func (t *SSHTransport) GuestCmd(ctx context.Context, vmid int, cmd string) ([]byte, error) {
	if err := t.checkCI(vmid); err != nil {
		return nil, err
	}
	if !guestCmds[cmd] {
		return nil, fmt.Errorf("%w: guest cmd %q", ErrTokenInvalid, cmd)
	}
	return t.call(ctx, "GuestCmd", varPrefix(2)+`exec qm guest cmd "$V0" "$V1"`, stdinOf(strconv.Itoa(vmid), cmd))
}

const fileReadChunkMax = 1 << 20 // 1 MiB（spec §2：file-read 单次上限 16MiB，但按 1MiB 分段解码）

func (t *SSHTransport) FileRead(ctx context.Context, vmid int, guestPath string, offset, count int64) (FileReadResult, error) {
	if err := t.checkCI(vmid); err != nil {
		return FileReadResult{}, err
	}
	if err := ValidGuestPath(guestPath); err != nil {
		return FileReadResult{}, err
	}
	if offset < 0 || count < 1 || count > fileReadChunkMax {
		return FileReadResult{}, fmt.Errorf("%w: offset %d count %d", ErrTokenInvalid, offset, count)
	}
	pveshPath := fmt.Sprintf("/nodes/%s/qemu/%d/agent/file-read", t.cfg.Node, vmid)
	remote := varPrefix(4) + `exec pvesh get "$V0" --file "$V1" --count "$V2" --offset "$V3" --decode 0 --output-format json`
	out, err := t.call(ctx, "FileRead", remote,
		stdinOf(pveshPath, guestPath, strconv.FormatInt(count, 10), strconv.FormatInt(offset, 10)))
	if err != nil {
		return FileReadResult{}, err
	}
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

// FileReadAll 按 1MiB 分段循环，段间独立 base64 解码后拼接（spec §2）。
func (t *SSHTransport) FileReadAll(ctx context.Context, vmid int, guestPath string) ([]byte, error) {
	var all []byte
	var offset int64
	for {
		res, err := t.FileRead(ctx, vmid, guestPath, offset, fileReadChunkMax)
		if err != nil {
			return nil, err
		}
		all = append(all, res.Data...)
		if !res.Truncated {
			return all, nil
		}
		if res.BytesRead <= 0 {
			return nil, fmt.Errorf("FileReadAll: truncated with zero bytes-read at offset %d", offset)
		}
		offset += res.BytesRead
	}
}

func (p PveshPath) render(node string) (string, error) {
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
		if err := tcheckReadVmid(p.VMID); err != nil {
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

func tcheckReadVmid(vmid int) error {
	if vmid <= 0 || vmid > 999999 {
		return fmt.Errorf("%w: vmid %d", ErrTokenInvalid, vmid)
	}
	return nil
}

func (t *SSHTransport) PveshGet(ctx context.Context, p PveshPath) ([]byte, error) {
	pathStr, err := p.render(t.cfg.Node)
	if err != nil {
		return nil, err
	}
	return t.call(ctx, "PveshGet", varPrefix(1)+`exec pvesh get "$V0" --output-format json`, stdinOf(pathStr))
}

type scriptDef struct {
	body string
	keys []string
}

// 常量脚本：不得包含单引号（外层以 sh -c '...' 包裹）；变量一律经 stdin。
var scriptDefs = map[ScriptID]scriptDef{
	SProbeThinWater:       {body: `exec lvs --noheadings --nosuffix --units b -o data_percent,metadata_percent pve/data`},
	SProbeVgs:             {body: `exec vgs --noheadings --nosuffix --units b`},
	SSha256:               {keys: []string{"path"}, body: `IFS= read -r P; exec sha256sum -- "$P"`},
	SISOPathResolve:       {keys: []string{"volid"}, body: `IFS= read -r V; exec pvesm path "$V"`},
	SISOVerifyDelete:      {keys: []string{"path"}, body: `IFS= read -r P; case "$P" in */template/iso/ci-*.iso) ;; *) exit 66 ;; esac; rm -- "$P"; if [ -e "$P" ]; then echo STILL_THERE; exit 1; fi; echo GONE`},
	SLogMirrorPut:         {keys: []string{"path"}, body: `IFS= read -r P; case "$P" in /mnt/pve-data/ci-log-*.jsonl) ;; *) exit 66 ;; esac; cat >> "$P"`},
	SLogMirrorGet:         {keys: []string{"path"}, body: `IFS= read -r P; case "$P" in /mnt/pve-data/ci-log-*.jsonl) ;; *) exit 66 ;; esac; exec cat -- "$P"`},
	SSHSessionAudit:       {keys: []string{"since"}, body: `IFS= read -r S; exec journalctl -u ssh --since "$S" --no-pager -o short-iso`},
	STaskStatus:           {keys: []string{"node", "upid"}, body: `IFS= read -r N; IFS= read -r U; exec pvesh get "/nodes/$N/tasks/$U/status" --output-format json`},
	STaskLog:              {keys: []string{"node", "upid"}, body: `IFS= read -r N; IFS= read -r U; exec pvesh get "/nodes/$N/tasks/$U/log" --output-format json`},
	SLogMirrorProbeDelete: {keys: []string{"path"}, body: `IFS= read -r P; case "$P" in /mnt/pve-data/ci-log-probe-*.jsonl) ;; *) exit 66 ;; esac; rm -- "$P"; if [ -e "$P" ]; then echo STILL_THERE; exit 1; fi; echo GONE`},
	// 在 PVE 宿主上探测 guest 的对外端口：宿主与 guest 同网段，是唯一可信的观察点
	//（controller 所在网段常有 SYN 代理，任何端口看起来都“通”）。stdin 只接受 IPv4 字面量。
	SExposureProbe: {keys: []string{"ip"}, body: `IFS= read -r IP; case "$IP" in ""|*[!0-9.]*) exit 65;; esac; for p in 445 135 3389; do if timeout 3 bash -c "exec 3<>/dev/tcp/$IP/$p" 2>/dev/null; then printf "%s OPEN\n" "$p"; fi; done; exit 0`},
}

// LogMirrorPut：stdin = 路径行 + 原始内容；远端 cat >> 追加（受控前缀）。
func (t *SSHTransport) LogMirrorPut(ctx context.Context, path string, content []byte) error {
	if err := validSafeLine(path); err != nil {
		return err
	}
	if !strings.HasPrefix(path, "/mnt/pve-data/ci-log-") || !strings.HasSuffix(path, ".jsonl") {
		return fmt.Errorf("%w: mirror path %q", ErrTokenInvalid, path)
	}
	_, err := t.call(ctx, "LogMirrorPut", `exec sh -c 'IFS= read -r P; case "$P" in /mnt/pve-data/ci-log-*.jsonl) ;; *) exit 66 ;; esac; cat >> "$P"'`, path+"\n"+string(content))
	return err
}

func (t *SSHTransport) LogMirrorGet(ctx context.Context, path string) ([]byte, error) {
	if err := validSafeLine(path); err != nil {
		return nil, err
	}
	if !strings.HasPrefix(path, "/mnt/pve-data/ci-log-") || !strings.HasSuffix(path, ".jsonl") {
		return nil, fmt.Errorf("%w: mirror path %q", ErrTokenInvalid, path)
	}
	return t.call(ctx, "LogMirrorGet", `exec sh -c 'IFS= read -r P; case "$P" in /mnt/pve-data/ci-log-*.jsonl) ;; *) exit 66 ;; esac; exec cat -- "$P"'`, path+"\n")
}

func (t *SSHTransport) HostSh(ctx context.Context, id ScriptID, vars map[string]string) ([]byte, error) {
	def, ok := scriptDefs[id]
	if !ok {
		return nil, fmt.Errorf("%w: script id %d", ErrTokenInvalid, id)
	}
	vals := make([]string, 0, len(def.keys))
	for _, k := range def.keys {
		v, ok := vars[k]
		if !ok {
			return nil, fmt.Errorf("%w: script %d missing var %s", ErrTokenInvalid, id, k)
		}
		if err := validSafeLine(v); err != nil {
			return nil, err
		}
		vals = append(vals, v)
	}
	return t.call(ctx, "HostSh", `exec sh -c '`+def.body+`'`, stdinOf(vals...))
}

// ScpUpload 唯一上传形态；volid 必须是 ci-*.iso，解析结果必须落在 /template/iso。
func (t *SSHTransport) ScpUpload(ctx context.Context, localPath, volid string) error {
	if err := validVolid(volid); err != nil {
		return err
	}
	out, err := t.HostSh(ctx, SISOPathResolve, map[string]string{"volid": volid})
	if err != nil {
		return fmt.Errorf("ScpUpload resolve: %w", err)
	}
	resolved := strings.TrimSpace(string(out))
	dir := path.Dir(resolved)
	base := path.Base(resolved)
	if !strings.HasSuffix(strings.TrimSuffix(dir, "/"), "/template/iso") || !strings.HasPrefix(base, "ci-") || !strings.HasSuffix(base, ".iso") {
		return fmt.Errorf("%w: resolved ISO path %q not under <mount>/template/iso", ErrTokenInvalid, resolved)
	}
	argv := []string{"-O", "-P", strconv.Itoa(t.cfg.SSHPort), "--", localPath,
		t.cfg.SSHUser + "@" + t.cfg.SSHHost + ":" + resolved}
	t.record("ScpUpload", "scp "+strings.Join(argv, " "))
	_, stderr, err := t.execFn(ctx, "scp", argv, "")
	if err != nil {
		return fmt.Errorf("scp upload: %w (stderr: %s)", err, truncate(string(stderr), 300))
	}
	return nil
}
