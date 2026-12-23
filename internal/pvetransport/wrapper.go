package pvetransport

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/MisonL/pve-ci/internal/config"
	"github.com/MisonL/pve-ci/internal/guestpath"
)

// 行式载荷与 framed 载荷的上限。
const (
	maxPayloadLine = 4096
	maxPayload     = 1 << 20
	maxIsoBytes    = 1 << 40
)

var reVerb = regexp.MustCompile(`^[a-z0-9-]+$`)

// slot 是参数元组里一行的类型；顺序即行序。
type slot int

const (
	slotVmid slot = iota
	slotVmidRead
	slotName
	slotAnchor
	slotTags
	slotDigest
	slotVolid
	slotSCSIVolid
	slotDrive
	slotBool
	slotShutdownTimeout
	slotTimeout
	slotPid
	slotSize
	slotLength
	slotMirrorPath
	slotProbePath
	slotNode
	slotUPID
	slotSince
	slotIPv4
	slotPath
	slotStorage
	slotSubcmd
)

// verbSpec：slots 为逐行校验；framed 表示“参数行 + 原始字节流”；
// guestExec 为动态元组（vmid, timeout, sync, N, argv×N）。
type verbSpec struct {
	slots     []slot
	framed    bool
	guestExec bool
}

// wrapperVerbs 与 deploy/pve-host/pve-ci-host 的 VERBS 表同源（封闭集）。
var wrapperVerbs = map[string]verbSpec{
	"qm-clone":                  {slots: []slot{slotVmid, slotName, slotAnchor}},
	"qm-set-tags":               {slots: []slot{slotVmid, slotTags}},
	"qm-set-digest":             {slots: []slot{slotVmid, slotDigest}},
	"qm-set-description":        {slots: []slot{slotVmid, slotAnchor}},
	"qm-set-digest-description": {slots: []slot{slotVmid, slotDigest, slotAnchor}},
	"qm-set-scsi-iso":           {slots: []slot{slotVmid, slotSCSIVolid}},
	"qm-set-protection":         {slots: []slot{slotVmid, slotBool}},
	"qm-set-delete":             {slots: []slot{slotVmid, slotDrive}},
	"qm-start":                  {slots: []slot{slotVmid}},
	"qm-stop":                   {slots: []slot{slotVmid}},
	"qm-shutdown":               {slots: []slot{slotVmid, slotShutdownTimeout, slotBool}},
	"qm-destroy":                {slots: []slot{slotVmid, slotBool}},
	"qm-unlock":                 {slots: []slot{slotVmid}},
	"qm-config":                 {slots: []slot{slotVmidRead}},
	"qm-status":                 {slots: []slot{slotVmidRead}},
	"qm-pending":                {slots: []slot{slotVmidRead}},
	"qm-listsnapshot":           {slots: []slot{slotVmidRead}},
	"qm-list":                   {},
	"qm-agent":                  {slots: []slot{slotVmid, slotSubcmd}},
	"qm-guest-exec":             {guestExec: true},
	"qm-guest-exec-status":      {slots: []slot{slotVmid, slotPid}},
	"qm-guest-cmd":              {slots: []slot{slotVmid, slotSubcmd}},
	"pvesh-get":                 {slots: []slot{slotPath}},
	"pvesm-list":                {slots: []slot{slotStorage}},
	"pvesm-path":                {slots: []slot{slotVolid}},
	"storage-status":            {slots: []slot{slotStorage}},
	"lvs":                       {},
	"vgs":                       {},
	"thin-water":                {},
	"iso-alloc":                 {slots: []slot{slotVolid, slotSize}},
	"iso-put":                   {framed: true},
	"iso-path":                  {slots: []slot{slotVolid}},
	"iso-delete":                {slots: []slot{slotPath}},
	"mirror-put":                {framed: true},
	"mirror-get":                {slots: []slot{slotMirrorPath}},
	"mirror-probe-delete":       {slots: []slot{slotProbePath}},
	"sha256":                    {slots: []slot{slotPath}},
	"task-status":               {slots: []slot{slotNode, slotUPID}},
	"task-log":                  {slots: []slot{slotNode, slotUPID}},
	"ssh-audit":                 {slots: []slot{slotSince}},
	"exposure-probe":            {slots: []slot{slotIPv4}},
}

var (
	// 规范十进制：无符号、无前导零、最多 13 位（maxIsoBytes=1TiB 是 13 位），与 wrapper 的
	// RE_SIZE/RE_LEN 同语法。前导零必须拒掉：宿主 iso-put 用字符串比对 actual != size，
	// mirror-put 用数值比对 -eq，同一输入（010）在两个动词上给出两种结论。
	reSizeDigits = regexp.MustCompile(`^(0|[1-9][0-9]{0,12})$`)
	// 数字槽位与 wrapper 的 RE_TIMEOUT_3/4、RE_ARGC、RE_PID 同宽：
	// 都是纯数字（无符号），vmid 是恰好三位 9xx（wrapper check_vmid）。Atoi 会把 "+5"、
	// "0950" 也解析成数字，必须先过这里的形状。file-read 的 count/offset 不走 slot
	// （经 pvesh-get 路径传入），边界在 FileRead 里直接同 RE_COUNT/RE_OFFSET 对齐。
	reVmidDigits = regexp.MustCompile(`^9[0-9]{2}$`)
	reDigits2    = regexp.MustCompile(`^[0-9]{1,2}$`)
	reDigits3    = regexp.MustCompile(`^[0-9]{1,3}$`)
	reDigits4    = regexp.MustCompile(`^[0-9]{1,4}$`)
	reDigits10   = regexp.MustCompile(`^[0-9]{1,10}$`)
	reSince      = regexp.MustCompile(`^[0-9A-Za-z: -]{1,64}$`)
	reIP         = regexp.MustCompile(`^[0-9]{1,3}(\.[0-9]{1,3}){3}$`)
	reHost       = regexp.MustCompile(`^/[A-Za-z0-9._/@%+:-]{1,512}$`)
)

// validateSlot 校验某行；t 提供配置常量上下文。
func (t *SSHTransport) validateSlot(k slot, line string) error {
	switch k {
	case slotVmid:
		if !reVmidDigits.MatchString(line) {
			return fmt.Errorf("%w: vmid %q", ErrTokenInvalid, line)
		}
		n, _ := strconv.Atoi(line)
		if n < t.cfg.VMID.CIStart || n > t.cfg.VMID.CIEnd {
			return fmt.Errorf("%w: vmid %q", ErrTokenInvalid, line)
		}
	case slotVmidRead:
		// wrapper check_vmid_read 先按字符串等于模板 VMID 放行，否则必须 9xx：
		// 模板号写 "0899" 之类的数字变体在宿主会被拒，Go 也必须按字符串比。
		if line == strconv.Itoa(t.cfg.VMID.Template) {
			return nil
		}
		if !reVmidDigits.MatchString(line) {
			return fmt.Errorf("%w: vmid %q", ErrTokenInvalid, line)
		}
	case slotName:
		return validName(line)
	case slotAnchor:
		return ValidDescriptionAnchor(line)
	case slotTags:
		if !reTags.MatchString(line) {
			return fmt.Errorf("%w: tags %q", ErrTokenInvalid, line)
		}
	case slotDigest:
		if !reDigest.MatchString(line) {
			return fmt.Errorf("%w: digest %q", ErrTokenInvalid, line)
		}
	case slotVolid:
		return validVolid(line)
	case slotSCSIVolid:
		if !reSCSIVolid.MatchString(line) || strings.Contains(line, "..") {
			return fmt.Errorf("%w: scsi volid %q", ErrTokenInvalid, line)
		}
	case slotDrive:
		switch line {
		case "scsi0", "scsi1", "ide2", "sata1":
		default:
			return fmt.Errorf("%w: drive %q", ErrTokenInvalid, line)
		}
	case slotBool:
		if line != "0" && line != "1" {
			return fmt.Errorf("%w: flag %q", ErrTokenInvalid, line)
		}
	case slotShutdownTimeout:
		if !reDigits3.MatchString(line) {
			return fmt.Errorf("%w: timeout %q", ErrTokenInvalid, line)
		}
		n, _ := strconv.Atoi(line)
		if n < 1 || n > 600 {
			return fmt.Errorf("%w: timeout %q", ErrTokenInvalid, line)
		}
	case slotTimeout:
		if !reDigits4.MatchString(line) {
			return fmt.Errorf("%w: timeout %q", ErrTokenInvalid, line)
		}
		n, _ := strconv.Atoi(line)
		if n < 0 || n > 7200 {
			return fmt.Errorf("%w: timeout %q", ErrTokenInvalid, line)
		}
	case slotPid:
		if !reDigits10.MatchString(line) {
			return fmt.Errorf("%w: pid %q", ErrTokenInvalid, line)
		}
		n, _ := strconv.Atoi(line)
		if n <= 0 || n > 1<<31 {
			return fmt.Errorf("%w: pid %q", ErrTokenInvalid, line)
		}
	case slotSize, slotLength:
		// 纯数字且位数与 wrapper 的 RE_SIZE/RE_LEN 一致（+10、-0 会被宿主拒掉，在控制器
		// 就拦住，避免同一输入两侧结论不同）。
		if !reSizeDigits.MatchString(line) {
			return fmt.Errorf("%w: size %q", ErrTokenInvalid, line)
		}
		n, err := strconv.ParseInt(line, 10, 64)
		if err != nil || n < 0 || n > maxIsoBytes {
			return fmt.Errorf("%w: size %q", ErrTokenInvalid, line)
		}
	case slotNode:
		if line != t.cfg.Node {
			return fmt.Errorf("%w: node %q", ErrTokenInvalid, line)
		}
	case slotUPID:
		return validUPIDToken(line)
	case slotSince:
		if !reSince.MatchString(line) {
			return fmt.Errorf("%w: since %q", ErrTokenInvalid, line)
		}
	case slotIPv4:
		ip := net.ParseIP(line)
		if ip == nil || ip.To4() == nil || !reIP.MatchString(line) {
			return fmt.Errorf("%w: ip %q", ErrTokenInvalid, line)
		}
	case slotPath:
		if !reHost.MatchString(line) || hasDotDotAny(line) {
			return fmt.Errorf("%w: path %q", ErrTokenInvalid, line)
		}
	case slotMirrorPath:
		return t.validMirrorPath(line)
	case slotProbePath:
		return t.validProbePath(line)
	case slotStorage:
		return validStorageName(line)
	case slotSubcmd:
		switch line {
		case "ping", "info", "network-get-interfaces", "get-time":
		default:
			return fmt.Errorf("%w: subcommand %q", ErrTokenInvalid, line)
		}
	}
	return nil
}

func hasDotDot(s string) bool {
	for _, seg := range strings.FieldsFunc(s, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return true
		}
	}
	return false
}

// hasDotDotAny 按子串拒绝 ".."：与 wrapper 的 check_tail（`*..*`，作用于整条参数）
// 同口径。sha256/iso-delete/pvesh-get 路径在宿主先过 check_tail，控制器在这里必须
// 同样拒绝，否则 a..b 这类文件名会被控制器放行、到宿主中途才报 65。
func hasDotDotAny(s string) bool {
	return strings.Contains(s, "..")
}

// genericLine 兜底：只拦控制字符、超长与 `..` 段；具体语义由 wrapper 复核。
func genericLine(line string) error {
	if len(line) > maxPayloadLine {
		return fmt.Errorf("%w: line too long", ErrTokenInvalid)
	}
	if hasDotDot(line) {
		return fmt.Errorf("%w: dot-dot segment", ErrTokenInvalid)
	}
	for _, r := range line {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%w: control character", ErrTokenInvalid)
		}
	}
	return nil
}

// validateGuestExec 校验动态元组：vmid, timeout, sync, N, argv×N。
func (t *SSHTransport) validateGuestExec(lines []string) error {
	if len(lines) < 4 {
		return fmt.Errorf("%w: guest exec tuple truncated", ErrTokenInvalid)
	}
	for i, k := range []slot{slotVmid, slotTimeout, slotBool} {
		if err := t.validateSlot(k, lines[i]); err != nil {
			return err
		}
	}
	if !reDigits2.MatchString(lines[3]) {
		return fmt.Errorf("%w: guest exec argc %q", ErrTokenInvalid, lines[3])
	}
	n, _ := strconv.Atoi(lines[3])
	if n < 1 || n > 64 {
		return fmt.Errorf("%w: guest exec argc %q", ErrTokenInvalid, lines[3])
	}
	if len(lines) != 4+n {
		return fmt.Errorf("%w: guest exec argv count mismatch", ErrTokenInvalid)
	}
	for _, a := range lines[4:] {
		if err := validGuestArg(a); err != nil {
			return err
		}
	}
	return nil
}

// HostVerb 是通用出口：裸动词 + stdin 参数元组；逐行做兜底校验。
func (t *SSHTransport) HostVerb(ctx context.Context, verb string, stdin io.Reader) ([]byte, error) {
	return t.hostVerb(ctx, "HostVerb", verb, stdin)
}

func (t *SSHTransport) hostVerb(ctx context.Context, method, verb string, stdin io.Reader) ([]byte, error) {
	spec, ok := wrapperVerbs[verb]
	if !ok || !reVerb.MatchString(verb) {
		return nil, fmt.Errorf("%w: verb %q", ErrTokenInvalid, verb)
	}
	if stdin == nil {
		stdin = strings.NewReader("")
	}
	if spec.framed {
		params, rest, err := readParamLine(stdin)
		if err != nil {
			return nil, err
		}
		if err := t.validateFramed(verb, params); err != nil {
			return nil, err
		}
		return t.call(ctx, method, verb, io.MultiReader(strings.NewReader(params+"\n"), rest))
	}
	lines, err := readLines(stdin, maxPayload)
	if err != nil {
		return nil, err
	}
	if spec.guestExec {
		if err := t.validateGuestExec(lines); err != nil {
			return nil, err
		}
	} else {
		for i, line := range lines {
			if i < len(spec.slots) {
				if err := t.validateSlot(spec.slots[i], line); err != nil {
					return nil, err
				}
				continue
			}
			if err := genericLine(line); err != nil {
				return nil, err
			}
		}
	}
	payload := ""
	if len(lines) > 0 {
		payload = strings.Join(lines, "\n") + "\n"
	}
	return t.call(ctx, method, verb, strings.NewReader(payload))
}

func (t *SSHTransport) validateFramed(verb, params string) error {
	bad := func() error { return fmt.Errorf("%w: %s params", ErrTokenInvalid, verb) }
	// 严格单空格两字段：与 wrapper 的参数行守卫一致，制表符/控制字符/前导尾随空格/
	// 连续空格/缺字段一律在发送前拒绝。
	if params == "" || strings.HasPrefix(params, " ") || strings.HasSuffix(params, " ") {
		return bad()
	}
	for i := 0; i < len(params); i++ {
		b := params[i]
		if b == ' ' {
			continue
		}
		if b < 0x21 || b >= 0x7f {
			return bad()
		}
	}
	fields := strings.Split(params, " ")
	if len(fields) != 2 || fields[0] == "" || fields[1] == "" {
		return bad()
	}
	switch verb {
	case "iso-put":
		if err := t.validateSlot(slotVolid, fields[0]); err != nil {
			return err
		}
		return t.validateSlot(slotSize, fields[1])
	case "mirror-put":
		if err := t.validMirrorPath(fields[0]); err != nil {
			return err
		}
		return t.validateSlot(slotLength, fields[1])
	}
	return fmt.Errorf("%w: unknown framed verb", ErrTokenInvalid)
}

// ---- QM 生命周期 ----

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
	out, err := t.hostVerb(ctx, "QmClone", "qm-clone",
		strings.NewReader(stdinOf(strconv.Itoa(p.VMID), p.Name, p.Description)))
	if err != nil {
		return "", err
	}
	return parseUPIDOptional(out)
}

// QmSet 按用途拆成独立动词，每个选项一次调用；只用固定键集合。
func (t *SSHTransport) QmSet(ctx context.Context, p SetParams) error {
	if err := t.checkCI(p.VMID); err != nil {
		return err
	}
	vmid := strconv.Itoa(p.VMID)
	calls := 0
	run := func(verb string, vals ...string) error {
		calls++
		_, err := t.hostVerb(ctx, "QmSet", verb, strings.NewReader(stdinOf(vals...)))
		return err
	}
	if p.Protection != nil {
		if *p.Protection != 0 && *p.Protection != 1 {
			return fmt.Errorf("%w: protection %d", ErrTokenInvalid, *p.Protection)
		}
		if err := run("qm-set-protection", vmid, strconv.Itoa(*p.Protection)); err != nil {
			return err
		}
	}
	if p.Tags != nil {
		if !reTags.MatchString(*p.Tags) {
			return fmt.Errorf("%w: tags %q", ErrTokenInvalid, *p.Tags)
		}
		if err := run("qm-set-tags", vmid, *p.Tags); err != nil {
			return err
		}
	}
	// digest 校验 + 写描述标记合成一个动词：拆成两次调用时，校验通过到写标记之间
	// config 可被改掉，标记就贴到了未校验的配置上（check-then-act 窗口）。
	if p.Digest != nil && p.Description != nil {
		if !reDigest.MatchString(*p.Digest) {
			return fmt.Errorf("%w: digest %q", ErrTokenInvalid, *p.Digest)
		}
		if err := ValidDescriptionAnchor(*p.Description); err != nil {
			return err
		}
		if err := run("qm-set-digest-description", vmid, *p.Digest, *p.Description); err != nil {
			return err
		}
	} else {
		if p.Digest != nil {
			if !reDigest.MatchString(*p.Digest) {
				return fmt.Errorf("%w: digest %q", ErrTokenInvalid, *p.Digest)
			}
			if err := run("qm-set-digest", vmid, *p.Digest); err != nil {
				return err
			}
		}
		if p.Description != nil {
			if err := ValidDescriptionAnchor(*p.Description); err != nil {
				return err
			}
			if err := run("qm-set-description", vmid, *p.Description); err != nil {
				return err
			}
		}
	}
	if p.SCSIISO != nil {
		if !reSCSIVolid.MatchString(*p.SCSIISO) {
			return fmt.Errorf("%w: scsi volid %q", ErrTokenInvalid, *p.SCSIISO)
		}
		if err := run("qm-set-scsi-iso", vmid, *p.SCSIISO); err != nil {
			return err
		}
	}
	if p.DeleteDrive != nil {
		switch *p.DeleteDrive {
		case "scsi1", "ide2", "sata1", "scsi0":
		default:
			return fmt.Errorf("%w: delete drive %q", ErrTokenInvalid, *p.DeleteDrive)
		}
		if err := run("qm-set-delete", vmid, *p.DeleteDrive); err != nil {
			return err
		}
	}
	if calls == 0 {
		return fmt.Errorf("%w: QmSet without options", ErrTokenInvalid)
	}
	return nil
}

func (t *SSHTransport) simpleQm(ctx context.Context, method, verb string, vmid int) ([]byte, error) {
	if err := t.checkReadAny(vmid); err != nil {
		return nil, err
	}
	return t.hostVerb(ctx, method, verb, strings.NewReader(stdinOf(strconv.Itoa(vmid))))
}

func (t *SSHTransport) QmStart(ctx context.Context, vmid int) (TaskUPID, error) {
	if err := t.checkCI(vmid); err != nil {
		return "", err
	}
	out, err := t.hostVerb(ctx, "QmStart", "qm-start", strings.NewReader(stdinOf(strconv.Itoa(vmid))))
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
	out, err := t.hostVerb(ctx, "QmShutdown", "qm-shutdown",
		strings.NewReader(stdinOf(strconv.Itoa(vmid), strconv.Itoa(timeoutSec), boolFlag(forceStop))))
	if err != nil {
		return "", err
	}
	return parseUPIDOptional(out)
}

func (t *SSHTransport) QmStop(ctx context.Context, vmid int) (TaskUPID, error) {
	if err := t.checkCI(vmid); err != nil {
		return "", err
	}
	out, err := t.hostVerb(ctx, "QmStop", "qm-stop", strings.NewReader(stdinOf(strconv.Itoa(vmid))))
	if err != nil {
		return "", err
	}
	return parseUPIDOptional(out)
}

func (t *SSHTransport) QmStatus(ctx context.Context, vmid int) ([]byte, error) {
	return t.simpleQm(ctx, "QmStatus", "qm-status", vmid)
}

func (t *SSHTransport) QmConfig(ctx context.Context, vmid int) ([]byte, error) {
	return t.simpleQm(ctx, "QmConfig", "qm-config", vmid)
}

func (t *SSHTransport) QmPending(ctx context.Context, vmid int) ([]byte, error) {
	return t.simpleQm(ctx, "QmPending", "qm-pending", vmid)
}

func (t *SSHTransport) QmListSnapshot(ctx context.Context, vmid int) ([]byte, error) {
	return t.simpleQm(ctx, "QmListSnapshot", "qm-listsnapshot", vmid)
}

func (t *SSHTransport) QmList(ctx context.Context) ([]VMRow, error) {
	out, err := t.hostVerb(ctx, "QmList", "qm-list", nil)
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
	skiplock := "0"
	if p.SkiplockProof != nil {
		if err := validUPIDToken(p.SkiplockProof.UPID); err != nil {
			return "", err
		}
		if !strings.HasPrefix(p.SkiplockProof.Status, "settled") && !strings.HasPrefix(p.SkiplockProof.Status, "stopped") {
			return "", fmt.Errorf("%w: destroy proof status %q not settled", ErrTokenInvalid, p.SkiplockProof.Status)
		}
		skiplock = "1"
	}
	out, err := t.hostVerb(ctx, "QmDestroy", "qm-destroy",
		strings.NewReader(stdinOf(strconv.Itoa(p.VMID), skiplock)))
	if err != nil {
		return "", err
	}
	return parseUPIDOptional(out)
}

// QmUnlock 清残留锁；没有「任务已收敛」证明（TaskSettled）一律拒绝——v3 §15.3（任务未收敛只告警，不销毁）。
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
	_, err := t.hostVerb(ctx, "QmUnlock", "qm-unlock", strings.NewReader(stdinOf(strconv.Itoa(vmid))))
	return err
}

func boolFlag(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// ---- QGA ----

func (t *SSHTransport) guestExec(ctx context.Context, method string, vmid, timeoutSec int, sync bool, argv []string) ([]byte, error) {
	if err := t.checkCI(vmid); err != nil {
		return nil, err
	}
	if timeoutSec < 0 || timeoutSec > 7200 {
		return nil, fmt.Errorf("%w: timeout %d", ErrTokenInvalid, timeoutSec)
	}
	if len(argv) == 0 || len(argv) > 64 {
		return nil, fmt.Errorf("%w: argv size %d", ErrTokenInvalid, len(argv))
	}
	for _, a := range argv {
		if err := validGuestArg(a); err != nil {
			return nil, err
		}
	}
	vals := []string{strconv.Itoa(vmid), strconv.Itoa(timeoutSec), boolFlag(sync), strconv.Itoa(len(argv))}
	vals = append(vals, argv...)
	return t.hostVerb(ctx, method, "qm-guest-exec", strings.NewReader(stdinOf(vals...)))
}

func (t *SSHTransport) GuestExecSync(ctx context.Context, vmid, timeoutSec int, argv []string) (ExecResult, error) {
	if timeoutSec < 1 || timeoutSec > 7200 {
		return ExecResult{}, fmt.Errorf("%w: timeout %d", ErrTokenInvalid, timeoutSec)
	}
	out, err := t.guestExec(ctx, "GuestExecSync", vmid, timeoutSec, true, argv)
	if err != nil {
		return ExecResult{}, err
	}
	return parseExecResult(out)
}

func (t *SSHTransport) GuestExecAsync(ctx context.Context, vmid int, argv []string) (int, error) {
	out, err := t.guestExec(ctx, "GuestExecAsync", vmid, 0, false, argv)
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
	out, err := t.hostVerb(ctx, "ExecStatus", "qm-guest-exec-status",
		strings.NewReader(stdinOf(strconv.Itoa(vmid), strconv.Itoa(pid))))
	if err != nil {
		return ExecResult{}, err
	}
	return parseExecResult(out)
}

func (t *SSHTransport) GuestCmd(ctx context.Context, vmid int, cmd string) ([]byte, error) {
	if err := t.checkCI(vmid); err != nil {
		return nil, err
	}
	return t.hostVerb(ctx, "GuestCmd", "qm-guest-cmd", strings.NewReader(stdinOf(strconv.Itoa(vmid), cmd)))
}

const (
	// file-read 单次上限 16MiB，按 1MiB 分段解码（本包传输上限）。
	fileReadChunkMax = 1 << 20
	// 单文件证据上限 64MiB，超出即拒绝并报错。
	fileReadMaxBytes = 64 << 20
	// 宿主 RE_OFFSET 只放行最多 15 位十进制；控制器同界，别让超限 offset 走到运行期。
	fileReadMaxOffset = 999_999_999_999_999
)

func (t *SSHTransport) FileRead(ctx context.Context, vmid int, guestPath string, offset, count int64) (FileReadResult, error) {
	if err := t.checkCI(vmid); err != nil {
		return FileReadResult{}, err
	}
	norm, err := guestpath.Normalize(guestPath)
	if err != nil {
		return FileReadResult{}, fmt.Errorf("%w: %v", ErrTokenInvalid, err)
	}
	if offset < 0 || offset > fileReadMaxOffset || count < 1 || count > fileReadChunkMax {
		return FileReadResult{}, fmt.Errorf("%w: offset %d count %d", ErrTokenInvalid, offset, count)
	}
	pveshPath := fmt.Sprintf("/nodes/%s/qemu/%d/agent/file-read", t.cfg.Node, vmid)
	// wrapper 只接受规范形式（反斜杠、C:\ci\ 前缀）；归一化只在 Go 侧做。
	out, err := t.hostVerb(ctx, "FileRead", "pvesh-get", strings.NewReader(stdinOf(
		pveshPath, norm, strconv.FormatInt(count, 10), strconv.FormatInt(offset, 10))))
	if err != nil {
		return FileReadResult{}, err
	}
	return readFileReadResponse(out)
}

// FileReadAll 按 1MiB 分段循环，段间独立 base64 解码后拼接（本包传输上限）。
func (t *SSHTransport) FileReadAll(ctx context.Context, vmid int, guestPath string) ([]byte, error) {
	var all []byte
	var offset int64
	for {
		res, err := t.FileRead(ctx, vmid, guestPath, offset, fileReadChunkMax)
		if err != nil {
			return nil, err
		}
		if int64(len(all))+int64(len(res.Data)) > fileReadMaxBytes {
			return nil, fmt.Errorf("FileReadAll: file exceeds 64MiB evidence cap")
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

// ---- 只读 host 查询 ----

func (t *SSHTransport) PveshGet(ctx context.Context, p PveshPath) ([]byte, error) {
	pathStr, err := p.render(t.cfg.Node, t.cfg.VMID.Template)
	if err != nil {
		return nil, err
	}
	return t.hostVerb(ctx, "PveshGet", "pvesh-get", strings.NewReader(stdinOf(pathStr)))
}

func (t *SSHTransport) ThinWater(ctx context.Context) ([]byte, error) {
	return t.hostVerb(ctx, "ThinWater", "thin-water", nil)
}

func (t *SSHTransport) Vgs(ctx context.Context) ([]byte, error) {
	return t.hostVerb(ctx, "Vgs", "vgs", nil)
}

func (t *SSHTransport) Sha256(ctx context.Context, path string) ([]byte, error) {
	if !strings.HasPrefix(path, "/") || hasDotDotAny(path) {
		return nil, fmt.Errorf("%w: path %q", ErrTokenInvalid, path)
	}
	// 宿主 sha256 动词经 check_iso_path 只放行 template/iso 下的 ci-*.iso；控制器同口径，
	// 不把镜像日志/探针/其他 ISO 路径发给宿主（读摘要也是不该有的越界能力）。
	base := path[strings.LastIndex(path, "/")+1:]
	dir := strings.TrimSuffix(path, "/"+base)
	if !strings.HasSuffix(dir, "/template/iso") || !strings.HasPrefix(base, "ci-") || !strings.HasSuffix(base, ".iso") || len(base) <= len("ci-.iso") {
		return nil, fmt.Errorf("%w: path %q", ErrTokenInvalid, path)
	}
	return t.hostVerb(ctx, "Sha256", "sha256", strings.NewReader(stdinOf(path)))
}

func (t *SSHTransport) ISOPath(ctx context.Context, volid string) ([]byte, error) {
	if err := validVolid(volid); err != nil {
		return nil, err
	}
	return t.hostVerb(ctx, "ISOPath", "iso-path", strings.NewReader(stdinOf(volid)))
}

func (t *SSHTransport) ISODelete(ctx context.Context, path string) ([]byte, error) {
	if !strings.HasPrefix(path, "/") || hasDotDotAny(path) {
		return nil, fmt.Errorf("%w: path %q", ErrTokenInvalid, path)
	}
	return t.hostVerb(ctx, "ISODelete", "iso-delete", strings.NewReader(stdinOf(path)))
}

func (t *SSHTransport) SSHAudit(ctx context.Context, since string) ([]byte, error) {
	if !reSince.MatchString(since) {
		return nil, fmt.Errorf("%w: since %q", ErrTokenInvalid, since)
	}
	return t.hostVerb(ctx, "SSHAudit", "ssh-audit", strings.NewReader(stdinOf(since)))
}

func (t *SSHTransport) TaskStatus(ctx context.Context, upid string) ([]byte, error) {
	if err := validUPIDToken(upid); err != nil {
		return nil, err
	}
	return t.hostVerb(ctx, "TaskStatus", "task-status", strings.NewReader(stdinOf(t.cfg.Node, upid)))
}

func (t *SSHTransport) TaskLog(ctx context.Context, upid string) ([]byte, error) {
	if err := validUPIDToken(upid); err != nil {
		return nil, err
	}
	return t.hostVerb(ctx, "TaskLog", "task-log", strings.NewReader(stdinOf(t.cfg.Node, upid)))
}

func (t *SSHTransport) ExposureProbe(ctx context.Context, ip string) ([]byte, error) {
	if parsed := net.ParseIP(ip); parsed == nil || parsed.To4() == nil || !reIP.MatchString(ip) {
		return nil, fmt.Errorf("%w: ip %q", ErrTokenInvalid, ip)
	}
	return t.hostVerb(ctx, "ExposureProbe", "exposure-probe", strings.NewReader(stdinOf(ip)))
}

// ---- ISO ----

func (t *SSHTransport) IsoAlloc(ctx context.Context, volid string, size int64) ([]byte, error) {
	if err := validVolid(volid); err != nil {
		return nil, err
	}
	if size < 0 || size > maxIsoBytes {
		return nil, fmt.Errorf("%w: size %d", ErrTokenInvalid, size)
	}
	return t.hostVerb(ctx, "IsoAlloc", "iso-alloc", strings.NewReader(stdinOf(volid, strconv.FormatInt(size, 10))))
}

// IsoPut 唯一上传形态：参数行 + 原始字节流；哈希对账由调用方用 Sha256 完成。
func (t *SSHTransport) IsoPut(ctx context.Context, localPath, volid string) error {
	if err := validVolid(volid); err != nil {
		return err
	}
	f, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	params := volid + " " + strconv.FormatInt(fi.Size(), 10) + "\n"
	_, err = t.hostVerb(ctx, "IsoPut", "iso-put", io.MultiReader(strings.NewReader(params), f))
	return err
}

// ---- 日志镜像 ----

// MirrorRoot 返回日志镜像的挂载根（与 host 侧 wrapper 常量对应）。
func MirrorRoot(cfg *config.Config) string {
	if cfg != nil && cfg.MirrorRoot != "" {
		return strings.TrimSuffix(cfg.MirrorRoot, "/")
	}
	return "" // 新部署必须在 config 里显式设置 mirrorRoot；空值由上层 preflight 拒绝
}

func (t *SSHTransport) validMirrorPath(path string) error {
	return t.validMirrorNamed(path, reMirrorName)
}

// validProbePath 校验日志镜像探针文件名：只接受 ci-log-probe-* 名称（wrapper 的 RE_PROBE_NAME）。
func (t *SSHTransport) validProbePath(path string) error {
	return t.validMirrorNamed(path, reProbeName)
}

func (t *SSHTransport) validMirrorNamed(path string, re *regexp.Regexp) error {
	root := MirrorRoot(t.cfg)
	if root == "" {
		return fmt.Errorf("%w: mirrorRoot not configured", ErrTokenInvalid)
	}
	// 文件名限定为生成的 run ID / probe ID 字符集：`..` 按子串拒绝（与 wrapper 的 `*..*`
	// 同一谓词），名称正则锚定后分隔符/空白/通配符都不可能出现。
	name := strings.TrimPrefix(path, root+"/")
	// `..` 按整条路径的子串拒绝（与 wrapper 的 check_tail 同口径）：MirrorRoot 自身
	// 带 `..` 时也必须拒绝，否则控制器放行、宿主拒绝，同一输入两侧结论不同。
	if name == path || strings.Contains(path, "..") || !re.MatchString(name) {
		return fmt.Errorf("%w: mirror path %q", ErrTokenInvalid, path)
	}
	return nil
}

var reMirrorName = regexp.MustCompile(`^ci-log-[A-Za-z0-9][A-Za-z0-9._-]{0,127}\.jsonl$`)
var reProbeName = regexp.MustCompile(`^ci-log-probe-[A-Za-z0-9][A-Za-z0-9._-]{0,127}\.jsonl$`)

func (t *SSHTransport) LogMirrorPut(ctx context.Context, path string, content []byte) error {
	if err := t.validMirrorPath(path); err != nil {
		return err
	}
	params := path + " " + strconv.Itoa(len(content)) + "\n"
	_, err := t.hostVerb(ctx, "LogMirrorPut", "mirror-put", io.MultiReader(strings.NewReader(params), strings.NewReader(string(content))))
	return err
}

func (t *SSHTransport) LogMirrorGet(ctx context.Context, path string) ([]byte, error) {
	if err := t.validMirrorPath(path); err != nil {
		return nil, err
	}
	return t.hostVerb(ctx, "LogMirrorGet", "mirror-get", strings.NewReader(stdinOf(path)))
}

func (t *SSHTransport) LogMirrorProbeDelete(ctx context.Context, path string) ([]byte, error) {
	if err := t.validProbePath(path); err != nil {
		return nil, err
	}
	return t.hostVerb(ctx, "LogMirrorProbeDelete", "mirror-probe-delete", strings.NewReader(stdinOf(path)))
}
