package buildbackend

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/MisonL/pve-ci/internal/faults"
	"github.com/MisonL/pve-ci/internal/prodpath"
	"github.com/MisonL/pve-ci/internal/schema"
	"github.com/MisonL/pve-ci/internal/source"
)

const defaultBuildTimeout = 20 * time.Minute

// WindowsCIConfig describes the dedicated Windows build host.
type WindowsCIConfig struct {
	Host         string
	Port         int
	User         string
	RemoteRoot   string
	IdentityFile string
	KnownHosts   string
	NetworkMode  string
	FirewallMode string
	BuildTimeout time.Duration
	// GitBashDir is the Git for Windows install root; its bin, usr/bin and
	// usr/bin/core_perl are prepended to PATH explicitly (never rely on the
	// interactive session PATH).
	GitBashDir string
}

// NewWindowsCI builds the production backend.
func NewWindowsCI(cfg WindowsCIConfig) Backend {
	return newWindowsCIStream(cfg, defaultExec, defaultExecStream)
}

func newWindowsCI(cfg WindowsCIConfig, exec ExecFn) Backend {
	return newWindowsCIStream(cfg, exec, streamFromExec(exec))
}

func newWindowsCIStream(cfg WindowsCIConfig, exec ExecFn, execStream ExecStreamFn) Backend {
	if cfg.Port == 0 {
		cfg.Port = 22
	}
	if cfg.RemoteRoot == "" {
		cfg.RemoteRoot = `C:\ci\runs`
	}
	if cfg.NetworkMode == "" {
		cfg.NetworkMode = "lan"
	}
	if cfg.FirewallMode == "" {
		cfg.FirewallMode = "off"
	}
	if cfg.BuildTimeout <= 0 {
		cfg.BuildTimeout = defaultBuildTimeout
	}
	dir := strings.TrimRight(strings.TrimSpace(cfg.GitBashDir), `\/`)
	if dir == "" {
		dir = `C:\Program Files\Git`
	}
	cfg.GitBashDir = dir
	if execStream == nil {
		execStream = streamFromExec(exec)
	}
	return &windowsCI{cfg: cfg, exec: exec, execStream: execStream, sem: make(chan struct{}, 1)}
}

type windowsCI struct {
	cfg        WindowsCIConfig
	exec       ExecFn
	execStream ExecStreamFn
	sem        chan struct{}
}

func (w *windowsCI) Name() string { return "windows-ci" }

func defaultExec(ctx context.Context, argv []string, stdin io.Reader) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdin = stdin
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return stdout.Bytes(), stderr.Bytes(), exitError{code: exitErr.ExitCode()}
		}
	}
	return stdout.Bytes(), stderr.Bytes(), err
}

// tailBuffer 只保留最后 max 字节的写入：远端诊断有价值的部分在末尾（编译错误、
// 最后一条 marker），而输出量没有上限。丢弃的字节数会显式标注，不把「被截断的输出」
// 当成完整输出。
type tailBuffer struct {
	max     int
	buf     []byte
	dropped int
}

func newTailBuffer(max int) *tailBuffer {
	if max <= 0 {
		max = 1 << 20
	}
	return &tailBuffer{max: max}
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.dropped += len(t.buf) - t.max
		t.buf = append(t.buf[:0], t.buf[len(t.buf)-t.max:]...)
	}
	return n, nil
}

func (t *tailBuffer) Bytes() []byte {
	if t.dropped == 0 {
		return t.buf
	}
	return append([]byte(fmt.Sprintf("[... %d bytes dropped] ", t.dropped)), t.buf...)
}

// markerSink 从流式的构建输出里挑出协议行（"PVECI-<nonce> ..."）并保留有限尾部行。
// 后端判定只依赖协议行与日志尾部，整段 stdout 不再进内存（WIN-P1-1）。
type markerSink struct {
	prefix  string
	carried []byte
	tail    [][]byte
	maxTail int
	partial []byte
}

func newMarkerSink(nonce string) *markerSink {
	return &markerSink{prefix: protocolPrefix(nonce), maxTail: 40}
}

func (m *markerSink) Write(p []byte) (int, error) {
	m.partial = append(m.partial, p...)
	for {
		i := bytes.IndexByte(m.partial, '\n')
		if i < 0 {
			break
		}
		line := append([]byte(nil), m.partial[:i]...)
		m.partial = m.partial[i+1:]
		m.consume(line)
	}
	if len(m.partial) > 1<<16 {
		// 没有换行的超长输出（进度条刷同一行）也要落进尾部，不能让 partial 无界增长。
		m.consume(append([]byte(nil), m.partial...))
		m.partial = m.partial[:0]
	}
	return len(p), nil
}

func (m *markerSink) consume(line []byte) {
	trimmed := bytes.TrimRight(line, "\r")
	if strings.HasPrefix(string(bytes.TrimSpace(trimmed)), m.prefix) {
		m.carried = append(m.carried, trimmed...)
		m.carried = append(m.carried, '\n')
		return
	}
	if len(bytes.TrimSpace(trimmed)) == 0 {
		return
	}
	m.tail = append(m.tail, trimmed)
	if len(m.tail) > m.maxTail {
		m.tail = m.tail[len(m.tail)-m.maxTail:]
	}
}

// stdout 是后端判定的输入：协议行 + 有限尾部（诊断证据）。
func (m *markerSink) stdout() []byte {
	var out []byte
	out = append(out, m.carried...)
	for _, l := range m.tail {
		out = append(out, l...)
		out = append(out, '\n')
	}
	return out
}

// defaultExecStream 是生产用的流式执行：stdout 直接写进 out，stderr 收进有上限的尾部缓冲。
func defaultExecStream(ctx context.Context, argv []string, stdin io.Reader, out io.Writer) ([]byte, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdin = stdin
	stderr := newTailBuffer(1 << 20)
	cmd.Stdout = out
	cmd.Stderr = stderr
	err := cmd.Run()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return stderr.Bytes(), exitError{code: exitErr.ExitCode()}
		}
	}
	return stderr.Bytes(), err
}

// streamFromExec 让注入的 ExecFn 满足流式调用：测试替身仍整段返回。
func streamFromExec(fn ExecFn) ExecStreamFn {
	return func(ctx context.Context, argv []string, stdin io.Reader, out io.Writer) ([]byte, error) {
		stdout, errOut, err := fn(ctx, argv, stdin)
		if len(stdout) > 0 {
			if _, werr := out.Write(stdout); werr != nil && err == nil {
				return errOut, werr
			}
		}
		return errOut, err
	}
}

// exitError carries the remote exit code across the fake/real boundary.
type exitError struct{ code int }

func (e exitError) Error() string { return fmt.Sprintf("exit status %d", e.code) }
func (e exitError) ExitCode() int { return e.code }

func exitCode(err error) (int, bool) {
	var coder interface{ ExitCode() int }
	if errors.As(err, &coder) {
		return coder.ExitCode(), true
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), true
	}
	return 0, false
}

// sshArgv builds a hardened ssh invocation. A nil verb list means the argv is
// only assembled for tests.
func (w *windowsCI) sshArgv(remote ...string) []string {
	argv := []string{
		"ssh", "-p", strconv.Itoa(w.cfg.Port),
		"-o", "ConnectTimeout=10",
		"-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=yes",
		"-o", "ServerAliveInterval=30",
		"-o", "ServerAliveCountMax=3",
	}
	if w.cfg.IdentityFile != "" {
		argv = append(argv, "-i", w.cfg.IdentityFile, "-o", "IdentitiesOnly=yes")
	}
	if w.cfg.KnownHosts != "" {
		argv = append(argv, "-o", "UserKnownHostsFile="+w.cfg.KnownHosts)
	}
	argv = append(argv, w.cfg.User+"@"+w.cfg.Host)
	return append(argv, remote...)
}

func psQuote(s string) string { return strings.ReplaceAll(s, "'", "''") }

func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// pathPrelude prepends Git Bash's bin, /usr/bin and core_perl to PATH so the
// remote build never depends on the session PATH.
func (w *windowsCI) pathPrelude() string {
	g := psQuote(w.cfg.GitBashDir)
	return "$env:Path = '" + g + `\bin;` + g + `\usr\bin;` + g + `\usr\bin\core_perl;' + $env:Path` + "\n"
}

// psCommand encodes a script so no quoting crosses the ssh boundary.
func psCommand(script string) []string {
	u := utf16.Encode([]rune(script))
	buf := make([]byte, 0, len(u)*2)
	for _, r := range u {
		buf = append(buf, byte(r), byte(r>>8))
	}
	return []string{"powershell", "-NoProfile", "-NonInteractive", "-EncodedCommand",
		base64.StdEncoding.EncodeToString(buf)}
}

func (w *windowsCI) runDir(runID string) string {
	return w.cfg.RemoteRoot + `\` + runID
}

func (w *windowsCI) EnvFingerprint(ctx context.Context) (string, error) {
	script := "$ErrorActionPreference = 'Stop'\n" + w.pathPrelude() +
		"& bash -lc '" + psQuote("go version && bash --version | head -1") + "'\nexit $LASTEXITCODE\n"
	out, errOut, err := w.exec(ctx, w.sshArgv(psCommand(script)...), nil)
	if err != nil {
		// The probe touches no project code: every failure is host/transport infra.
		detail := tailText(append(append([]byte{}, out...), errOut...), 400)
		return "", fmt.Errorf("%w: %w: env fingerprint: %v %s", ErrBuildInfra, ErrBuildInfraTransient, err, detail)
	}
	sum := sha256.Sum256(append(bytes.TrimSpace(out), bytes.TrimSpace(errOut)...))
	return hex.EncodeToString(sum[:]), nil
}

// classify maps a transport/process failure onto the build failure classes.
func (w *windowsCI) classify(ctx context.Context, err error, stdout, stderr []byte, nonce string) error {
	if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w: timeout", ErrBuildInfra, ErrBuildInfraTransient)
	}
	if code, ok := exitCode(err); ok {
		// OpenSSH uses 255 for its own connection/auth failures.
		if code == 255 {
			return fmt.Errorf("%w: %w: ssh: %v %s", ErrBuildInfra, ErrBuildInfraTransient, err, tailText(stderr, 400))
		}
		if hasProtocolMarker(stdout, nonce, "INFRA") {
			return fmt.Errorf("%w: %w: %v %s", ErrBuildInfra, ErrBuildInfraTransient, err, tailText([]byte(bothText(stdout, stderr)), 400))
		}
		// 只有明确的构建标记才判 build_failed（编译/守卫失败不重试）。
		// 其余非零退出（PowerShell 崩溃、远端脚本出错、环境缺工具）无法证明是编译失败，
		// 按 infra 处理并保留 stderr 证据。
		if hasProtocolMarker(stdout, nonce, "BUILDFAIL") || hasProtocolMarker(stdout, nonce, "MISSING") {
			return fmt.Errorf("%w: %v %s", ErrBuildFailed, err, tailText([]byte(bothText(stdout, stderr)), 400))
		}
		return fmt.Errorf("%w: unexpected remote exit %d: %v %s", ErrBuildInfra, code, err,
			tailText([]byte(bothText(stdout, stderr)), 400))
	}
	return fmt.Errorf("%w: %v", ErrBuildInfra, err)
}

func tailText(b []byte, n int) string {
	s := strings.TrimSpace(string(b))
	if len(s) <= n {
		return s
	}
	return "..." + s[len(s)-n:]
}

// bothText 把 stdout 与 stderr 拼成可读证据，并剥掉 PowerShell 的 CLIXML 噪声：
// 真机 stderr 是 `#< CLIXML` + 编译器诊断 + `<Objs ...>...</Objs>` 序列化块，
// 不剥的话 tailText 取尾部全是 XML，唯一有用的编译诊断反倒被挤出去。
func bothText(stdout, stderr []byte) string {
	s := string(stderr)
	if i := strings.Index(s, "<Objs"); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimSpace(strings.ReplaceAll(s, "#< CLIXML", ""))
	out := strings.TrimSpace(string(stdout))
	switch {
	case s == "":
		return out
	case out == "":
		return s
	default:
		return out + " | stderr: " + s
	}
}

type ciDoc struct {
	Build []struct {
		ID      string            `json:"id"`
		Cmd     string            `json:"cmd"`
		Cwd     string            `json:"cwd,omitempty"`
		Shell   string            `json:"shell,omitempty"`
		Timeout string            `json:"timeout,omitempty"`
		Env     map[string]string `json:"env,omitempty"`
	} `json:"build"`
	Stage []struct {
		From string `json:"from"`
		To   string `json:"to"`
	} `json:"stage,omitempty"`
}

// buildScript renders the project's build steps as a bash script for Git Bash.
func buildScript(doc *ciDoc) (string, error) {
	var b strings.Builder
	b.WriteString("#!/bin/bash\nset -eo pipefail\ncd \"$(dirname \"$0\")/src\" || exit 90\n")
	for i, st := range doc.Build {
		switch st.Shell {
		case "", "bash":
		default:
			return "", fmt.Errorf("build step %s: unsupported shell %q", st.ID, st.Shell)
		}
		cwd := st.Cwd
		if cwd == "" {
			cwd = "."
		}
		keys := make([]string, 0, len(st.Env))
		for k := range st.Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		envPrefix := ""
		for _, k := range keys {
			if !envNameRE.MatchString(k) {
				return "", fmt.Errorf("build step %s: invalid env name %q", st.ID, k)
			}
			envPrefix += "export " + k + "=" + shQuote(st.Env[k]) + "; "
		}
		b.WriteString("# step " + sanitizeStepID(st.ID) + "\n")
		step := "( cd " + shQuote(cwd) + " || exit 90; " + envPrefix + st.Cmd + " )"
		if st.Timeout == "" {
			b.WriteString(step + "\n")
			continue
		}
		secs, terr := stepTimeoutSeconds(st.Timeout)
		if terr != nil {
			return "", terr
		}
		// 每步自己的预算必须真的生效：此前 ci.json 的 build[].timeout 被静默忽略，
		// 一条卡住的步骤会一路拖到宿主的整次构建超时（20 分钟起），前面几步的时间也白烧。
		// 用前台 coreutils timeout 包装（Git for Windows 自带 /usr/bin/timeout）：它把
		// 命令放进独立进程组并按组发信号。不能用后台 sleep 监视器——Windows OpenSSH
		// 要等会话里最后一个进程退出才关连接，后台 sleep 会让每次构建拖满整段预算
		// （真机：go build 533ms 完成后 ssh 仍挂 180s，整次被判 build_infra_failed）。
		// 步骤体写进独立文件再交给 timeout：直接 `bash -c <quoted>` 会在生成的
		// build.sh 里叠一层转义，出错时日志里全是 \'\''。heredoc 终止符带步骤体哈希，
		// 命令里不可能出现与自身哈希相同的终止行。
		sum := sha256.Sum256([]byte(step))
		id := sanitizeStepID(st.ID)
		num := fmt.Sprintf("%d", i+1)
		marker := "PVECI_STEP_EOF_" + num + "_" + hex.EncodeToString(sum[:4])
		b.WriteString("_rc=0\n")
		b.WriteString("_t0=$SECONDS\n")
		fmt.Fprintf(&b, "cat > .pve-ci-step-%s.sh <<'%s'\n%s\n%s\n", num, marker, step, marker)
		fmt.Fprintf(&b, "timeout -k 5 %d bash .pve-ci-step-%s.sh || _rc=$?\n", secs, num)
		fmt.Fprintf(&b, "if [ $_rc -eq 124 ] || [ $_rc -eq 137 ]; then\n")
		fmt.Fprintf(&b, "  if [ $((SECONDS - _t0)) -ge %d ]; then echo 'pve-ci: build step %s timed out after %ds' >&2; else echo 'pve-ci: build step %s exited with code '\"$_rc\" >&2; fi\n", secs, id, secs, id)
		b.WriteString("fi\n")
		fmt.Fprintf(&b, "rm -f .pve-ci-step-%s.sh\n", num)
		b.WriteString("if [ $_rc -eq 0 ]; then :; else exit $_rc; fi\n")
	}
	return b.String(), nil
}

// sanitizeStepID 把 build[].id 变成可以安全写进 bash 注释的串：id 此前原样落进
// build.sh，含换行的 id 就能往受信的构建脚本里注入任意一行，绕开 steps 的超时、日志与
// 断言体系。注释本身没有语义，这里只保证它不跨越那一行。
var stepIDUnsafeRE = regexp.MustCompile(`[^A-Za-z0-9._ +/\-]`)

func sanitizeStepID(id string) string {
	if id == "" {
		return "(unnamed)"
	}
	return strings.TrimRight(stepIDUnsafeRE.ReplaceAllString(id, "_"), " ")
}

// stepTimeoutSeconds 把 ci.json 的 build[].timeout 换算成脚本里的秒数。
// 小于 1s 或解析不了的写法一律按配置错误拒绝：静默忽略等于给用户一个假的超时保证。
func stepTimeoutSeconds(raw string) (int, error) {
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%w: build step timeout %q: %v", ErrConfigInvalid, raw, err)
	}
	if d < time.Second {
		// 子秒值会被 int() 取整成 0，而 `timeout 0` 表示禁用超时——必须拒绝，不能静默失守。
		return 0, fmt.Errorf("%w: build step timeout %q must be at least 1s", ErrConfigInvalid, raw)
	}
	return int(d.Seconds()), nil
}

var envNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// products lists the stage sources as the product set.
func products(doc *ciDoc) []string {
	seen := map[string]bool{}
	var out []string
	for _, se := range doc.Stage {
		if se.From == "" || seen[se.From] {
			continue
		}
		seen[se.From] = true
		out = append(out, se.From)
	}
	return out
}

var (
	manifestLineRE  = regexp.MustCompile(`^([0-9a-f]{64})  (.+)$`)
	winRootRE       = regexp.MustCompile(`^[A-Za-z]:\\[^\\/:*?"<>|\r\n]+(\\[^\\/:*?"<>|\r\n]+)*$`)
	protocolNonceRE = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

func newProtocolNonce() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func protocolPrefix(nonce string) string { return "PVECI-" + nonce + " " }

// validProductName 接受 stage.from 的 repo 相对路径（形如 bin/hello-win.exe）。
// 谓词本体在 staging.ValidStageSourceShape：配置层、ISO 组装层与这里必须同一口径，
// 三份各写一遍时配置期放行的写法会一路走到远端才失败（并被归成可重试的 infra_failed）。
func validProductName(name string) bool {
	return prodpath.ValidRepoRel(name)
}

func protocolMarker(stdout []byte, nonce, kind string) (string, bool) {
	if !protocolNonceRE.MatchString(nonce) {
		return "", false
	}
	prefix := protocolPrefix(nonce) + kind
	for _, line := range strings.Split(string(stdout), "\n") {
		line = strings.TrimSpace(strings.TrimRight(line, "\r"))
		if line == prefix {
			return "", true
		}
		if strings.HasPrefix(line, prefix+" ") {
			return strings.TrimSpace(strings.TrimPrefix(line, prefix+" ")), true
		}
	}
	return "", false
}

func hasProtocolMarker(stdout []byte, nonce, kind string) bool {
	_, ok := protocolMarker(stdout, nonce, kind)
	return ok
}

func (w *windowsCI) Build(ctx context.Context, req Request) (res Result, err error) {
	if !schema.ValidRunID(req.RunID) {
		return Result{}, fmt.Errorf("buildbackend: invalid run id %q", req.RunID)
	}
	if !winRootRE.MatchString(w.cfg.RemoteRoot) {
		return Result{}, fmt.Errorf("buildbackend: invalid remote root %q", w.cfg.RemoteRoot)
	}
	if _, err := source.Validate(req.SourceTar, source.DefaultLimits()); err != nil {
		return Result{}, fmt.Errorf("buildbackend: source tar rejected: %w", err)
	}
	if faults.Enabled("build_unreachable") {
		// 注入的是「连不上构建机」：属于传输类故障，必须带 transient 标记，
		// 否则重试预算不覆盖，验收矩阵里的「3 次 attempt」永远走不到。
		return Result{}, fmt.Errorf("%w: %w: fault build_unreachable", ErrBuildInfra, ErrBuildInfraTransient)
	}
	var doc ciDoc
	if len(req.CIJSON) > 0 {
		if err := json.Unmarshal(req.CIJSON, &doc); err != nil {
			return Result{}, fmt.Errorf("buildbackend: ci.json: %w", err)
		}
	}
	script, err := buildScript(&doc)
	if err != nil {
		return Result{}, err
	}
	prod := products(&doc)
	for _, name := range prod {
		if !validProductName(name) {
			return Result{}, fmt.Errorf("%w: invalid product name %q", ErrBuildFailed, name)
		}
	}
	nonce, err := newProtocolNonce()
	if err != nil {
		return Result{}, fmt.Errorf("%w: protocol nonce: %v", ErrBuildInfra, err)
	}

	select {
	case w.sem <- struct{}{}:
		defer func() { <-w.sem }()
	case <-ctx.Done():
		return Result{}, fmt.Errorf("%w: %v", ErrBuildInfra, ctx.Err())
	}

	runDir := w.runDir(req.RunID)
	// 远端工作目录必须核验真的删掉了：rd 失败在此前是静默的，泄漏的目录既占构建机磁盘，
	// 也会让下一轮复用同名目录时读到上一轮的残渣。核验失败就失败关闭（err == nil 时）。
	// 构建本身失败时此前整段 cleanup 错误被丢：残留目录没人知道。保留原错误分类，
	// 把清理失败作为注释挂在同一错误上（errors.Is 仍判得到原 sentinel）。
	defer func() {
		cerr := w.cleanup(context.WithoutCancel(ctx), runDir)
		if cerr == nil {
			return
		}
		if err == nil {
			if res.RootDir != "" {
				_ = os.RemoveAll(res.RootDir)
			}
			err = fmt.Errorf("%w: %v", ErrBuildInfra, cerr)
			return
		}
		err = fmt.Errorf("%w; %v", err, cerr)
	}()

	// 调用方（runner 的身份阶段）已经探过工具链指纹时不再重探：每次 attempt 两次 SSH
	// 往返只是把构建机的负载翻倍。
	fingerprint := req.EnvFingerprint
	if fingerprint == "" {
		fingerprint, err = w.EnvFingerprint(ctx)
		if err != nil {
			return Result{}, err
		}
	}

	resultDir, err := os.MkdirTemp("", "pve-ci-build-"+req.RunID+"-")
	if err != nil {
		return Result{}, fmt.Errorf("%w: %v", ErrBuildInfra, err)
	}
	// 失败路径由后端清掉本地临时目录；成功时路径交给调用方（runner）在复制进
	// 内容寻址存储后删除。
	buildOK := false
	defer func() {
		if !buildOK {
			_ = os.RemoveAll(resultDir)
		}
	}()
	res = Result{
		RootDir:        resultDir,
		ProductsDir:    filepath.Join(resultDir, "products"),
		ManifestPath:   filepath.Join(resultDir, "manifest.sha256"),
		LogPath:        filepath.Join(resultDir, "build.log"),
		EnvFingerprint: fingerprint,
	}
	if err := os.MkdirAll(res.ProductsDir, 0o700); err != nil {
		return Result{}, fmt.Errorf("%w: %v", ErrBuildInfra, err)
	}

	tarFile, err := os.Open(req.SourceTar)
	if err != nil {
		return Result{}, fmt.Errorf("%w: %v", ErrBuildInfra, err)
	}
	defer tarFile.Close()

	timeout := w.cfg.BuildTimeout
	if req.Timeout > 0 && req.Timeout < timeout {
		timeout = req.Timeout
	}
	bctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// 构建输出直接写进日志文件；内存里只留协议行与有限尾部（WIN-P1-1）。
	sink := newMarkerSink(nonce)
	logFile, lerr := os.OpenFile(res.LogPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if lerr != nil {
		return Result{}, fmt.Errorf("%w: %v", ErrBuildInfra, lerr)
	}
	defer logFile.Close()
	stderr, err := w.execStream(bctx, w.sshArgv(w.mainScript(runDir, script, prod, nonce)...), tarFile,
		io.MultiWriter(logFile, sink))
	_, _ = logFile.Write(stderr)
	stdout := sink.stdout()
	if err != nil {
		// 没拿到 DONE 就意味着远端可能还在跑：不只是超时，SSH 断开、脚本崩溃都会留下
		// 一个占着工作目录与 CPU 的构建。此前只在 ctx 超时时 kill。
		killNote := w.killUnfinished(context.WithoutCancel(ctx), req.RunID, nonce, stdout)
		// 必须用构建自己的 ctx 分类：BuildTimeout 杀 ssh 得到的是 ExitError(-1)，
		// 用父 ctx 分类会把超时误判成 build_failed（不可重试）。
		return Result{}, withNote(w.classify(bctx, err, stdout, stderr, nonce), killNote)
	}
	if hasProtocolMarker(stdout, nonce, "INFRA") {
		return Result{}, fmt.Errorf("%w: %w: %s", ErrBuildInfra, ErrBuildInfraTransient, tailText(stdout, 400))
	}
	if hasProtocolMarker(stdout, nonce, "BUILDFAIL") || hasProtocolMarker(stdout, nonce, "MISSING") {
		// 同上：编译诊断在 stderr，缺失的产物名也一样；没有 stderr 的话 verdict 只剩 marker。
		return Result{}, fmt.Errorf("%w: %s", ErrBuildFailed, tailText([]byte(bothText(stdout, stderr)), 400))
	}
	sha, ok := shaLine(stdout, nonce)
	if !ok {
		return Result{}, fmt.Errorf("%w: missing trusted source sha marker", ErrBuildInfra)
	}
	want, err := fileSHA(req.SourceTar)
	if err != nil {
		return Result{}, fmt.Errorf("%w: %v", ErrBuildInfra, err)
	}
	if sha != want {
		return Result{}, fmt.Errorf("%w: %w: source sha mismatch remote=%s local=%s", ErrBuildInfra, ErrBuildInfraTransient, sha, want)
	}
	if !hasProtocolMarker(stdout, nonce, "DONE") {
		return Result{}, withNote(fmt.Errorf("%w: missing trusted completion marker", ErrBuildInfra),
			w.killUnfinished(context.WithoutCancel(ctx), req.RunID, nonce, stdout))
	}
	manifestData, err := parseManifest(stdout, nonce)
	if err != nil {
		return Result{}, err
	}
	if len(prod) > 0 && len(manifestData) == 0 {
		return Result{}, fmt.Errorf("%w: missing trusted product manifest", ErrBuildInfra)
	}
	if err := os.WriteFile(res.ManifestPath, manifestData, 0o600); err != nil {
		return Result{}, fmt.Errorf("%w: %v", ErrBuildInfra, err)
	}
	if len(prod) > 0 {
		if derr := w.downloadProducts(bctx, runDir, manifestData, res.ProductsDir); derr != nil {
			return Result{}, derr
		}
	}
	buildOK = true
	return res, nil
}

// withNote 把清理失败的原因挂到已分类的错误后面，同时保留 sentinel 可判定。
func withNote(err error, note string) error {
	if note == "" {
		return err
	}
	return fmt.Errorf("%w; %s", err, note)
}

// killUnfinished 在没有 DONE 的情况下回收远端构建；返回可读的失败原因（空串表示成功/无需）。
func (w *windowsCI) killUnfinished(ctx context.Context, runID, nonce string, stdout []byte) string {
	if hasProtocolMarker(stdout, nonce, "DONE") {
		return ""
	}
	if kerr := w.killRun(ctx, runID, nonce); kerr != nil {
		return "remote process cleanup: " + kerr.Error()
	}
	return ""
}

// mainScript builds the remote PowerShell script for one run: receive tar,
// verify, extract, build, list products.
func (w *windowsCI) mainScript(runDir, script string, prod []string, nonce string) []string {
	src := runDir + `\src`
	q := psQuote
	var b strings.Builder
	b.WriteString("$ErrorActionPreference = 'Stop'\n")
	b.WriteString(w.pathPrelude())
	fmt.Fprintf(&b, "$rd = '%s'\n", q(runDir))
	fmt.Fprintf(&b, "$src = '%s'\n", q(src))
	b.WriteString("if (Test-Path -LiteralPath $rd) { Remove-Item -LiteralPath $rd -Recurse -Force }\n")
	b.WriteString("New-Item -ItemType Directory -Path $rd | Out-Null\n")
	b.WriteString("New-Item -ItemType Directory -Path $src | Out-Null\n")
	// 记下远端脚本 PID 和控制器生成的 nonce。超时处理只接受同时匹配 nonce 的记录。
	// 第三列是进程创建时间：远端命令是 powershell -EncodedCommand，命令行里看不到
	// runDir（base64 不含 '\\' ':'），PID 也可能被复用——只有创建时间能把进程实例钉死。
	fmt.Fprintf(&b, "('%s ' + $PID + ' ' + (Get-Process -Id $PID).StartTime.ToFileTimeUtc()) | Set-Content -LiteralPath (Join-Path $rd 'run.pid')\n", psQuote(nonce))
	b.WriteString("$tar = Join-Path $rd 'src.tar'\n")
	b.WriteString("$fs = [IO.File]::Create($tar)\n")
	b.WriteString("[Console]::OpenStandardInput().CopyTo($fs)\n")
	b.WriteString("$fs.Close()\n")
	b.WriteString("$sha = (Get-FileHash -Algorithm SHA256 -LiteralPath $tar).Hash.ToLowerInvariant()\n")
	fmt.Fprintf(&b, "Write-Output \"PVECI-%s SHA $sha\"\n", nonce)
	// PATH 前置了 Git 的 usr/bin，裸 tar.exe 会命中 GNU tar 并把 C:\ 当远端主机。
	b.WriteString("& \"$env:SystemRoot\\System32\\tar.exe\" -xf $tar -C $src\n")
	fmt.Fprintf(&b, "if ($LASTEXITCODE -ne 0) { Write-Output 'PVECI-%s INFRA tar extract failed'; exit 20 }\n", nonce)
	encoded := base64.StdEncoding.EncodeToString([]byte(script))
	fmt.Fprintf(&b, "[IO.File]::WriteAllBytes((Join-Path $rd 'build.sh'), [Convert]::FromBase64String('%s'))\n", encoded)
	b.WriteString("Set-Location $rd\n")
	b.WriteString("& bash build.sh\n")
	fmt.Fprintf(&b, "if ($LASTEXITCODE -ne 0) { Write-Output 'PVECI-%s BUILDFAIL build step failed'; exit 3 }\n", nonce)
	for _, f := range prod {
		fmt.Fprintf(&b, "$p = Join-Path $src '%s'\n", q(f))
		// -PathType Leaf：目录也「存在」。缺了这个限定，一个指向目录的 stage.from 会走到
		// 后面的 Get-FileHash 抛错，配置笔误就被读成构建机故障（可重试的 infra 失败）。
		fmt.Fprintf(&b, "if (-not (Test-Path -LiteralPath $p -PathType Leaf)) { Write-Output 'PVECI-%s MISSING %s'; exit 3 }\n", nonce, q(f))
		b.WriteString("$h = (Get-FileHash -Algorithm SHA256 -LiteralPath $p).Hash.ToLowerInvariant()\n")
		// 产品名可能含 $ 与反引号（validProductName 允许），必须放在单引号字面量里：
		// 双引号字符串会让构建机把 `bin/$(x).exe` 当子表达式执行。
		fmt.Fprintf(&b, "Write-Output ('PVECI-%s MANIFEST ' + $h + '  %s')\n", nonce, q(f))
	}
	fmt.Fprintf(&b, "Write-Output 'PVECI-%s DONE'\n", nonce)
	return psCommand(b.String())
}

func (w *windowsCI) downloadProducts(ctx context.Context, runDir string, manifestData []byte, dir string) error {
	names, err := manifestNames(manifestData)
	if err != nil {
		return err
	}
	if len(names) == 0 {
		return nil
	}
	quoted := make([]string, 0, len(names)+4)
	quoted = append(quoted, "cmd", "/c", `%SystemRoot%\System32\tar.exe`, "-cf", "-", "-C", `"`+runDir+`\src"`, "--")
	for _, n := range names {
		if !validProductName(n) {
			return fmt.Errorf("%w: product name %q", ErrBuildFailed, n)
		}
		quoted = append(quoted, `"`+n+`"`)
	}
	// 产物 tar 直接流进解包器：整包驻留内存等于把构建产物的体积压进控制器
	// （上限就是 source 的 MaxTotalBytes）。
	pr, pw := io.Pipe()
	execErr := make(chan error, 1)
	go func() {
		_, serr := w.execStream(ctx, w.sshArgv(quoted...), nil, pw)
		if serr != nil {
			_ = pw.CloseWithError(serr)
			execErr <- serr
			return
		}
		_ = pw.Close()
		execErr <- nil
	}()
	xerr := extractProducts(pr, manifestData, dir)
	if xerr == nil {
		// tar.Reader 在两道 EOF 零块处就停，而 Windows 系统 tar 会把归档补齐到
		// 10KiB 记录边界。把余下的填充排空，否则写侧会写进刚关掉的读端得到
		// io.ErrClosedPipe，整次构建被误判成 build_infra_failed。
		_, _ = io.Copy(io.Discard, pr)
	}
	// 解包提前返回（sha 不符、超限）时必须先关掉读端，否则还在写管道的 exec
	// goroutine 会永远阻塞，<-execErr 就把整个构建挂死。
	_ = pr.Close()
	cerr := <-execErr
	if xerr != nil {
		return xerr
	}
	if cerr != nil {
		return w.classify(ctx, cerr, nil, nil, "")
	}
	return nil
}

// killRun 超时后杀远端构建进程树：脚本把 nonce 和自身 PID 写进 run.pid，
// 只有同时匹配控制器下发 nonce 的记录才允许进入 taskkill。
// killRun 超时/失败后回收远端构建进程树。
// 两道身份核验：run.pid 里的记录必须带本次 nonce；而且该 PID 现在的命令行必须仍指向
// 这个 run 的工作目录——PID 会被复用，光凭 pid+nonce 就能把别人的进程杀了。
func (w *windowsCI) killRun(ctx context.Context, runID, nonce string) error {
	if !protocolNonceRE.MatchString(nonce) {
		return errors.New("kill: invalid protocol nonce")
	}
	kctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	runDir := w.runDir(runID)
	pidPath := runDir + `\run.pid`
	script := "$ErrorActionPreference = 'Stop'\n" +
		"if (-not (Test-Path -LiteralPath '" + psQuote(pidPath) + "')) { exit 0 }\n" +
		"Get-Content -LiteralPath '" + psQuote(pidPath) + "'\n"
	out, _, err := w.exec(kctx, w.sshArgv(psCommand(script)...), nil)
	if err != nil {
		return fmt.Errorf("kill: read run.pid: %w", err)
	}
	fields := strings.Fields(strings.TrimSpace(string(out)))
	if len(fields) == 0 {
		return nil // 目录或记录已不在：没有 owned 进程可杀
	}
	if len(fields) < 2 || fields[0] != nonce {
		return fmt.Errorf("kill: run.pid record is not nonce-bound")
	}
	pid, perr := strconv.Atoi(fields[1])
	if perr != nil || pid <= 0 {
		return fmt.Errorf("kill: bad pid %q", fields[1])
	}
	// 身份核验：优先用 run.pid 里记下的进程创建时间（PID 复用也挡得住）。
	// 旧记录只有两列时回退到命令行核验——那是本改动前写入的格式。
	var check string
	if len(fields) >= 3 {
		check = "$ErrorActionPreference = 'Stop'\n" +
			"$p = Get-Process -Id " + strconv.Itoa(pid) + " -ErrorAction SilentlyContinue\n" +
			"if (-not $p) { exit 0 }\n" +
			"if ($p.StartTime.ToFileTimeUtc() -ne [long]" + psQuote(fields[2]) + ") { Write-Output 'PVECI-KILL-MISMATCH' }\n"
	} else {
		check = "$ErrorActionPreference = 'Stop'\n" +
			"$p = Get-CimInstance Win32_Process -Filter 'ProcessId=" + strconv.Itoa(pid) + "'\n" +
			"if (-not $p) { exit 0 }\n" +
			"if ($p.CommandLine -notlike '*" + psQuote(runDir) + "*') { Write-Output 'PVECI-KILL-MISMATCH' }\n"
	}
	cout, _, cerr := w.exec(kctx, w.sshArgv(psCommand(check)...), nil)
	if cerr != nil {
		return fmt.Errorf("kill: verify pid %d: %w", pid, cerr)
	}
	if strings.Contains(string(cout), "PVECI-KILL-MISMATCH") {
		return fmt.Errorf("kill: pid %d no longer belongs to %s", pid, runDir)
	}
	if _, _, terr := w.exec(kctx, w.sshArgv("taskkill /T /F /PID "+strconv.Itoa(pid)), nil); terr != nil {
		return fmt.Errorf("kill: taskkill %d: %v", pid, terr)
	}
	return nil
}

// cleanup 删除远端工作目录并核验结果：rd 失败此前是静默的。
func (w *windowsCI) cleanup(ctx context.Context, runDir string) error {
	kctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, _, err := w.exec(kctx, w.sshArgv(`rd /s /q "`+runDir+`"`), nil); err != nil {
		return fmt.Errorf("cleanup: %w", err)
	}
	script := "$ErrorActionPreference = 'Stop'\n" +
		"if (Test-Path -LiteralPath '" + psQuote(runDir) + "') { Write-Output 'PVECI-CLEANUP-RESIDUE' }\n"
	out, _, err := w.exec(kctx, w.sshArgv(psCommand(script)...), nil)
	if err != nil {
		return fmt.Errorf("cleanup: verify: %w", err)
	}
	if strings.Contains(string(out), "PVECI-CLEANUP-RESIDUE") {
		return fmt.Errorf("cleanup: %s still present after removal", runDir)
	}
	return nil
}

func shaLine(stdout []byte, nonce string) (string, bool) {
	s, ok := protocolMarker(stdout, nonce, "SHA")
	if !ok || !schema.ValidHex64(s) {
		return "", false
	}
	return s, true
}

// parseManifest extracts nonce-bound "<sha>  <name>" product lines from build output.
func parseManifest(stdout []byte, nonce string) ([]byte, error) {
	var b strings.Builder
	for _, line := range strings.Split(string(stdout), "\n") {
		line = strings.TrimRight(line, "\r")
		line = strings.TrimSpace(line)
		prefix := protocolPrefix(nonce) + "MANIFEST "
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		m := manifestLineRE.FindStringSubmatch(strings.TrimPrefix(line, prefix))
		if m == nil {
			return nil, fmt.Errorf("%w: bad trusted manifest line %q", ErrBuildInfra, line)
		}
		if !validProductName(m[2]) {
			return nil, fmt.Errorf("%w: product name %q", ErrBuildFailed, m[2])
		}
		b.WriteString(m[1] + "  " + m[2] + "\n")
	}
	return []byte(b.String()), nil
}

func manifestNames(manifest []byte) ([]string, error) {
	var names []string
	for _, line := range strings.Split(string(manifest), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		m := manifestLineRE.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			return nil, fmt.Errorf("%w: bad manifest line %q", ErrBuildFailed, line)
		}
		if !validProductName(m[2]) {
			return nil, fmt.Errorf("%w: product name %q", ErrBuildFailed, m[2])
		}
		names = append(names, m[2])
	}
	return names, nil
}

// extractProducts unpacks the downloaded tar into dir and verifies every file
// against the build-host manifest.
func extractProducts(stream io.Reader, manifestData []byte, dir string) error {
	want := map[string]string{}
	for _, line := range strings.Split(string(manifestData), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		m := manifestLineRE.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			return fmt.Errorf("%w: bad manifest line %q", ErrBuildFailed, line)
		}
		if !validProductName(m[2]) {
			return fmt.Errorf("%w: product name %q", ErrBuildFailed, m[2])
		}
		want[m[2]] = m[1]
	}
	got := map[string]bool{}
	tr := tar.NewReader(stream)
	var total int64
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("%w: %w: products tar: %v", ErrBuildInfra, ErrBuildInfraTransient, err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		name, err := source.CleanPath(hdr.Name)
		if err != nil {
			return fmt.Errorf("%w: product %q: %v", ErrBuildFailed, hdr.Name, err)
		}
		expect, ok := want[name]
		if !ok {
			continue
		}
		total += hdr.Size
		if total > source.DefaultLimits().MaxTotalBytes {
			return fmt.Errorf("%w: products exceed size limit", ErrBuildFailed)
		}
		// 边读边落临时文件再按哈希核对：512MiB 上限下把每个产物整份读进
		// bytes.Buffer 会造出明显的内存尖峰。
		tmp, terr := os.CreateTemp(dir, ".product-*")
		if terr != nil {
			return fmt.Errorf("%w: %v", ErrBuildInfra, terr)
		}
		tmpName := tmp.Name()
		h := sha256.New()
		_, cerr := io.Copy(io.MultiWriter(tmp, h), tr)
		closeErr := tmp.Close()
		if cerr != nil {
			_ = os.Remove(tmpName)
			return fmt.Errorf("%w: %w: products tar: %v", ErrBuildInfra, ErrBuildInfraTransient, cerr)
		}
		if closeErr != nil {
			_ = os.Remove(tmpName)
			return fmt.Errorf("%w: %v", ErrBuildInfra, closeErr)
		}
		if hex.EncodeToString(h.Sum(nil)) != expect {
			_ = os.Remove(tmpName)
			return fmt.Errorf("%w: product %q sha mismatch", ErrBuildFailed, name)
		}
		target := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			_ = os.Remove(tmpName)
			return fmt.Errorf("%w: %v", ErrBuildInfra, err)
		}
		if err := os.Rename(tmpName, target); err != nil {
			_ = os.Remove(tmpName)
			return fmt.Errorf("%w: %v", ErrBuildInfra, err)
		}
		got[name] = true
	}
	for name := range want {
		if !got[name] {
			return fmt.Errorf("%w: product %q missing from download", ErrBuildFailed, name)
		}
	}
	return nil
}

func fileSHA(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
