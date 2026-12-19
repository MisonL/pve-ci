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
func NewWindowsCI(cfg WindowsCIConfig) Backend { return newWindowsCI(cfg, defaultExec) }

func newWindowsCI(cfg WindowsCIConfig, exec ExecFn) Backend {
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
	return &windowsCI{cfg: cfg, exec: exec, sem: make(chan struct{}, 1)}
}

type windowsCI struct {
	cfg  WindowsCIConfig
	exec ExecFn
	sem  chan struct{}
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
	for _, st := range doc.Build {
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
		b.WriteString("# step " + st.ID + "\n")
		b.WriteString("( cd " + shQuote(cwd) + " || exit 90; " + envPrefix + st.Cmd + " )\n")
	}
	return b.String(), nil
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
	productSegRE    = regexp.MustCompile(`^[^"|<>?*\x00-\x1f\x7f\\:]+$`)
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

// validProductName 接受 stage.from 的 repo 相对路径（形如 bin/hello-win.exe），
// 与 ciproj 的 stage.from 谓词同宽：拒绝空段、"."/".." 段、绝对路径，以及会破坏
// 远端 argv/manifest 的引号、通配符、控制字符、反斜杠与冒号（盘符/ADS）。
func validProductName(name string) bool {
	if name == "" || strings.HasPrefix(name, "/") {
		return false
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == "." || seg == ".." || !productSegRE.MatchString(seg) {
			return false
		}
	}
	return true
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

func (w *windowsCI) Build(ctx context.Context, req Request) (Result, error) {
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
		return Result{}, fmt.Errorf("%w: fault build_unreachable", ErrBuildInfra)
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
	defer w.cleanup(context.WithoutCancel(ctx), runDir, req.RunID)

	fingerprint, err := w.EnvFingerprint(ctx)
	if err != nil {
		return Result{}, err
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
	res := Result{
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

	stdout, stderr, err := w.exec(bctx, w.sshArgv(w.mainScript(runDir, script, prod, nonce)...), tarFile)
	logBytes := append(append([]byte{}, stdout...), stderr...)
	_ = os.WriteFile(res.LogPath, logBytes, 0o600)
	if err != nil {
		if bctx.Err() != nil {
			w.killRun(context.WithoutCancel(ctx), req.RunID, nonce)
		}
		// 必须用构建自己的 ctx 分类：BuildTimeout 杀 ssh 得到的是 ExitError(-1)，
		// 用父 ctx 分类会把超时误判成 build_failed（不可重试）。
		return Result{}, w.classify(bctx, err, stdout, stderr, nonce)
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
		return Result{}, fmt.Errorf("%w: missing trusted completion marker", ErrBuildInfra)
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
		if err := w.downloadProducts(bctx, runDir, manifestData, res.ProductsDir); err != nil {
			return Result{}, err
		}
	}
	buildOK = true
	return res, nil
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
	fmt.Fprintf(&b, "('%s ' + $PID) | Set-Content -LiteralPath (Join-Path $rd 'run.pid')\n", psQuote(nonce))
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
		fmt.Fprintf(&b, "if (-not (Test-Path -LiteralPath $p)) { Write-Output 'PVECI-%s MISSING %s'; exit 3 }\n", nonce, q(f))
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
	stdout, stderr, err := w.exec(ctx, w.sshArgv(quoted...), nil)
	if err != nil {
		return w.classify(ctx, err, stdout, stderr, "")
	}
	return extractProducts(stdout, manifestData, dir)
}

// killRun 超时后杀远端构建进程树：脚本把 nonce 和自身 PID 写进 run.pid，
// 只有同时匹配控制器下发 nonce 的记录才允许进入 taskkill。
func (w *windowsCI) killRun(ctx context.Context, runID, nonce string) {
	if !protocolNonceRE.MatchString(nonce) {
		return
	}
	kctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	pidPath := w.runDir(runID) + `\run.pid`
	script := "$ErrorActionPreference = 'Stop'\n" +
		"Get-Content -LiteralPath '" + psQuote(pidPath) + "'\n"
	out, _, err := w.exec(kctx, w.sshArgv(psCommand(script)...), nil)
	if err != nil {
		return
	}
	fields := strings.Fields(strings.TrimSpace(string(out)))
	if len(fields) != 2 || fields[0] != nonce {
		return
	}
	pid, perr := strconv.Atoi(fields[1])
	if perr != nil || pid <= 0 {
		return
	}
	_, _, _ = w.exec(kctx, w.sshArgv("taskkill /T /F /PID "+strconv.Itoa(pid)), nil)
}

func (w *windowsCI) cleanup(ctx context.Context, runDir, runID string) {
	kctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, _, _ = w.exec(kctx, w.sshArgv(`rd /s /q "`+runDir+`"`), nil)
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
func extractProducts(stream, manifestData []byte, dir string) error {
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
	tr := tar.NewReader(bytes.NewReader(stream))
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
		var buf bytes.Buffer
		if _, err := io.Copy(&buf, tr); err != nil {
			return fmt.Errorf("%w: %w: products tar: %v", ErrBuildInfra, ErrBuildInfraTransient, err)
		}
		sum := sha256.Sum256(buf.Bytes())
		if hex.EncodeToString(sum[:]) != expect {
			return fmt.Errorf("%w: product %q sha mismatch", ErrBuildFailed, name)
		}
		target := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return fmt.Errorf("%w: %v", ErrBuildInfra, err)
		}
		if err := os.WriteFile(target, buf.Bytes(), 0o600); err != nil {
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
