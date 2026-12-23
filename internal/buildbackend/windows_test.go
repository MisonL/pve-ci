package buildbackend

import (
	"archive/tar"
	"context"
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
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/MisonL/pve-ci/internal/testutil"
)

type fakeStep struct {
	stdout string
	stderr string
	err    error
}

// fakeExec records invocations and replays canned responses in order.
type fakeExec struct {
	mu     sync.Mutex
	steps  []fakeStep
	err    error // applied to every call when set
	stepFn func(index int, argv []string) fakeStep

	calls         int
	concurrent    int
	maxConcurrent int
	sshArgvs      [][]string
	stdins        []string
}

func (f *fakeExec) fn(ctx context.Context, argv []string, stdin io.Reader) ([]byte, []byte, error) {
	f.mu.Lock()
	f.calls++
	f.concurrent++
	if f.concurrent > f.maxConcurrent {
		f.maxConcurrent = f.concurrent
	}
	idx := f.calls - 1
	argvCopy := append([]string(nil), argv...)
	f.sshArgvs = append(f.sshArgvs, argvCopy)
	step := fakeStep{}
	if idx < len(f.steps) {
		step = f.steps[idx]
	}
	stepFn := f.stepFn
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.concurrent--
		f.mu.Unlock()
	}()

	var stdinText string
	if stdin != nil {
		b, _ := io.ReadAll(stdin)
		stdinText = string(b)
	}
	f.mu.Lock()
	f.stdins = append(f.stdins, stdinText)
	f.mu.Unlock()

	if f.err != nil {
		return nil, nil, f.err
	}
	if stepFn != nil {
		step = stepFn(idx, argvCopy)
	}
	if step.err != nil {
		return []byte(step.stdout), []byte(step.stderr), step.err
	}
	return []byte(step.stdout), []byte(step.stderr), nil
}

// cleanedRunDir reports whether a remote cleanup of the run directory ran.
func (f *fakeExec) cleanedRunDir(runID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, argv := range f.sshArgvs {
		joined := strings.Join(argv, " ")
		if strings.Contains(joined, runID) && (strings.Contains(joined, "rd /s /q") || strings.Contains(joined, "Remove-Item")) {
			return true
		}
	}
	return false
}

func okConfig() WindowsCIConfig {
	return WindowsCIConfig{Host: "h", Port: 22, User: "ci", RemoteRoot: `C:\ci\runs`,
		IdentityFile: "/k", KnownHosts: "/kh", BuildTimeout: time.Minute}
}

func okRequest(t *testing.T) Request {
	t.Helper()
	return Request{RunID: "20261216T010203-demo-abcd", Project: "demo",
		SourceTar: testutil.MkTarBody(t, "main.go", "package main\n"),
		CIJSON:    []byte(`{"build":[]}`)}
}

func TestWindowsBuildSuccessAndCleanup(t *testing.T) {
	ctx := context.Background()
	req := okRequest(t)
	ex := &fakeExec{stepFn: func(index int, argv []string) fakeStep {
		switch index {
		case 0:
			return fakeStep{stdout: "go1.27.5 windows/amd64"}
		case 1:
			return fakeStep{stdout: trustedSecurityOutput(t, argv, req, true, true, "")}
		default:
			return fakeStep{}
		}
	}}
	b := newWindowsCI(okConfig(), ex.fn)
	res, err := b.Build(ctx, req)
	if err != nil || res.EnvFingerprint == "" {
		t.Fatalf("%v %+v", err, res)
	}
	if !ex.cleanedRunDir("20261216T010203-demo-abcd") {
		t.Fatal("cleanup")
	}
	for _, argv := range ex.sshArgvs {
		for _, want := range []string{"-i", "IdentitiesOnly=yes", "StrictHostKeyChecking=yes", "BatchMode=yes", "UserKnownHostsFile=/kh"} {
			if !slices.Contains(argv, want) {
				t.Fatalf("argv %v missing %s", argv, want)
			}
		}
	}
}

func TestWindowsBuildClassification(t *testing.T) {
	ctx := context.Background()
	// 没有 PVECI-BUILDFAIL/PVECI-INFRA 标记的非零退出无法证明是编译失败：按 infra 处理。
	exit1Exec := &fakeExec{steps: []fakeStep{{stdout: "go1.27.5 windows/amd64"}, {err: testutil.ExitErr(1)}}}
	exit1 := newWindowsCI(WindowsCIConfig{Host: "h", BuildTimeout: time.Minute}, exit1Exec.fn)
	if _, err := exit1.Build(ctx, okRequest(t)); !errors.Is(err, ErrBuildInfra) || errors.Is(err, ErrBuildFailed) {
		t.Fatalf("unmarked exit1 must be infra, got %v", err)
	}
	if !exit1Exec.cleanedRunDir("20261216T010203-demo-abcd") {
		t.Fatal("cleanup on build failure")
	}
	toExec := &fakeExec{steps: []fakeStep{{stdout: "go1.27.5 windows/amd64"}, {err: context.DeadlineExceeded}}}
	to := newWindowsCI(WindowsCIConfig{Host: "h", BuildTimeout: time.Minute}, toExec.fn)
	if _, err := to.Build(ctx, okRequest(t)); !errors.Is(err, ErrBuildInfra) || errors.Is(err, ErrBuildFailed) {
		t.Fatalf("timeout: %v", err)
	}
	if !toExec.cleanedRunDir("20261216T010203-demo-abcd") {
		t.Fatal("cleanup on timeout")
	}
}

// 构建命令的编译诊断在 stderr 上（Go 编译器就是这样）：build_failed 的错误信息
// 必须带上 stderr 尾部，否则 build-failed run 不产生归档时，编译错误无处可查（真机实测）。
func TestWindowsBuildFailureSurfacesStderr(t *testing.T) {
	ctx := context.Background()
	req := okRequest(t)
	ex := &fakeExec{stepFn: func(index int, argv []string) fakeStep {
		switch index {
		case 0:
			return fakeStep{stdout: "go1.27.5 windows/amd64"}
		case 1:
			nonce := securityNonce(decodeEncodedCommands(argv))
			return fakeStep{
				stdout: "PVECI-" + nonce + " BUILDFAIL build step failed\n",
				stderr: "#< CLIXML\n.\\main.go:3:13: syntax error: unexpected name syntax, expected (\n<Objs Version=\"1.1.0.1\"><Obj><MS><I64 N=\"SourceId\">1</I64></MS></Obj></Objs>",
				err:    testutil.ExitErr(3),
			}
		default:
			return fakeStep{}
		}
	}}
	b := newWindowsCI(WindowsCIConfig{Host: "h", BuildTimeout: time.Minute}, ex.fn)
	_, err := b.Build(ctx, req)
	if !errors.Is(err, ErrBuildFailed) || errors.Is(err, ErrBuildInfra) {
		t.Fatalf("err = %v, want ErrBuildFailed", err)
	}
	if !strings.Contains(err.Error(), "syntax error") {
		t.Fatalf("err = %v, want compiler stderr in message", err)
	}
}

func TestWindowsBuildRejectsInjectionAndUnsafeTar(t *testing.T) {
	ctx := context.Background()
	for _, rid := range []string{"a;b", "a&&b", "a`b", "../a"} {
		ex := &fakeExec{}
		if _, err := newWindowsCI(WindowsCIConfig{Host: "h"}, ex.fn).Build(ctx, Request{RunID: rid, SourceTar: testutil.MkTarBody(t, "x", "y")}); err == nil || ex.calls != 0 {
			t.Fatalf("%q", rid)
		}
	}
	ex := &fakeExec{}
	if _, err := newWindowsCI(WindowsCIConfig{Host: "h"}, ex.fn).Build(ctx, Request{RunID: "20261216T010203-demo-abcd", SourceTar: testutil.MkTar(t, []testutil.Entry{{Name: "../evil", Type: tar.TypeReg}})}); err == nil || ex.calls != 0 {
		t.Fatal("unsafe tar")
	}
	if got := runTwoConcurrentBuilds(t); got > 1 {
		t.Fatalf("serial: %d", got)
	}
}

func runTwoConcurrentBuilds(t *testing.T) int {
	t.Helper()
	ex := &fakeExec{}
	b := newWindowsCI(okConfig(), ex.fn)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			src := testutil.MkTarBody(t, "x", "y")
			_, _ = b.Build(context.Background(), Request{
				RunID:     fmt.Sprintf("20261216T010203-demo-%04d", i),
				SourceTar: src,
			})
		}(i)
	}
	wg.Wait()
	return ex.maxConcurrent
}

func productsTar(t *testing.T, name, body string) []byte {
	t.Helper()
	path := testutil.MkTarBody(t, name, body)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func shaOf(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

func TestWindowsBuildProductsManifest(t *testing.T) {
	ctx := context.Background()
	body := "binary"
	req := Request{RunID: "20261216T010203-demo-abcd", Project: "demo",
		SourceTar: testutil.MkTarBody(t, "main.go", "package main\n"),
		CIJSON:    []byte(`{"stage":[{"from":"hello-win.exe","to":"hello-win.exe"}]}`)}
	ex := &fakeExec{stepFn: func(index int, argv []string) fakeStep {
		switch index {
		case 0:
			return fakeStep{stdout: "go1.27.5 windows/amd64"}
		case 1:
			return fakeStep{stdout: trustedSecurityOutput(t, argv, req, true, true, shaOf(body)+"  hello-win.exe")}
		case 2:
			return fakeStep{stdout: string(productsTar(t, "hello-win.exe", body))}
		default:
			return fakeStep{}
		}
	}}
	b := newWindowsCI(okConfig(), ex.fn)
	res, err := b.Build(ctx, req)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(res.ProductsDir, "hello-win.exe"))
	if err != nil || string(got) != body {
		t.Fatalf("product: %q %v", got, err)
	}
}

// stage.from 允许 repo 相对路径（真实 ci.json 写作 bin/hello-win.exe）：产物名校验
// 不能把含 "/" 的合法路径判成危险名字（ciproj 同口径只拒绝对路径与 .. 段）。
func TestWindowsBuildProductsWithNestedPath(t *testing.T) {
	ctx := context.Background()
	body := "binary"
	req := Request{RunID: "20261216T010203-demo-abcd", Project: "demo",
		SourceTar: testutil.MkTarBody(t, "main.go", "package main\n"),
		CIJSON:    []byte(`{"stage":[{"from":"bin/hello-win.exe","to":"hello-win.exe"}]}`)}
	ex := &fakeExec{stepFn: func(index int, argv []string) fakeStep {
		switch index {
		case 0:
			return fakeStep{stdout: "go1.27.5 windows/amd64"}
		case 1:
			return fakeStep{stdout: trustedSecurityOutput(t, argv, req, true, true, shaOf(body)+"  bin/hello-win.exe")}
		case 2:
			return fakeStep{stdout: string(productsTar(t, "bin/hello-win.exe", body))}
		default:
			return fakeStep{}
		}
	}}
	b := newWindowsCI(okConfig(), ex.fn)
	res, err := b.Build(ctx, req)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(res.ProductsDir, "bin", "hello-win.exe"))
	if err != nil || string(got) != body {
		t.Fatalf("product: %q %v", got, err)
	}
}

func TestWindowsBuildProductsShaMismatch(t *testing.T) {
	ctx := context.Background()
	req := Request{RunID: "20261216T010203-demo-abcd",
		SourceTar: testutil.MkTarBody(t, "main.go", "package main\n"),
		CIJSON:    []byte(`{"stage":[{"from":"hello-win.exe","to":"hello-win.exe"}]}`)}
	ex := &fakeExec{stepFn: func(index int, argv []string) fakeStep {
		switch index {
		case 0:
			return fakeStep{stdout: "go1.27.5 windows/amd64"}
		case 1:
			return fakeStep{stdout: trustedSecurityOutput(t, argv, req, true, true, shaOf("expected")+"  hello-win.exe")}
		case 2:
			return fakeStep{stdout: string(productsTar(t, "hello-win.exe", "tampered"))}
		default:
			return fakeStep{}
		}
	}}
	b := newWindowsCI(okConfig(), ex.fn)
	if _, err := b.Build(ctx, req); !errors.Is(err, ErrBuildFailed) {
		t.Fatalf("mismatch: %v", err)
	}
}

func decodePSCommand(t *testing.T, argv []string) string {
	t.Helper()
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] == "-EncodedCommand" {
			raw, err := base64.StdEncoding.DecodeString(argv[i+1])
			if err != nil {
				t.Fatal(err)
			}
			u := make([]uint16, len(raw)/2)
			for j := range u {
				u[j] = uint16(raw[2*j]) | uint16(raw[2*j+1])<<8
			}
			return string(utf16.Decode(u))
		}
	}
	t.Fatalf("no -EncodedCommand in argv %v", argv)
	return ""
}

// PATH 必须由后端显式设置（Git Bash /usr/bin 与 core_perl），不能依赖会话 PATH；build[].env 必须生效。
func TestWindowsBuildExplicitPathAndStepEnv(t *testing.T) {
	ctx := context.Background()
	cfg := okConfig()
	cfg.GitBashDir = `D:\Tools\Git`
	ci := `{"build":[{"id":"build","cmd":"go build -o bin/x.exe .","cwd":".","shell":"bash","timeout":"3m","env":{"GOOS":"windows","GOARCH":"amd64","CGO_ENABLED":"0"}}]}`
	req := Request{RunID: "20261216T010203-demo-abcd", Project: "demo",
		SourceTar: testutil.MkTarBody(t, "main.go", "package main\n"), CIJSON: []byte(ci)}
	ex := &fakeExec{stepFn: func(index int, argv []string) fakeStep {
		switch index {
		case 0:
			return fakeStep{stdout: "go version go1.27.5 windows/amd64\nGNU bash, version 5.3\n"}
		case 1:
			return fakeStep{stdout: trustedSecurityOutput(t, argv, req, true, true, "")}
		default:
			return fakeStep{}
		}
	}}
	b := newWindowsCI(cfg, ex.fn)
	if _, err := b.Build(ctx, req); err != nil {
		t.Fatal(err)
	}
	if len(ex.sshArgvs) < 2 {
		t.Fatalf("ssh calls = %d, want >= 2", len(ex.sshArgvs))
	}
	fp := decodePSCommand(t, ex.sshArgvs[0])
	for _, want := range []string{`D:\Tools\Git\bin`, `D:\Tools\Git\usr\bin`, `D:\Tools\Git\usr\bin\core_perl`, `$env:Path`, `bash -lc`} {
		if !strings.Contains(fp, want) {
			t.Errorf("EnvFingerprint script missing %q:\n%s", want, fp)
		}
	}
	build := decodePSCommand(t, ex.sshArgvs[1])
	for _, want := range []string{`D:\Tools\Git\bin`, `D:\Tools\Git\usr\bin\core_perl`} {
		if !strings.Contains(build, want) {
			t.Errorf("build script missing %q:\n%s", want, build)
		}
	}
	const marker = "[Convert]::FromBase64String('"
	i := strings.Index(build, marker)
	if i < 0 {
		t.Fatalf("no embedded build.sh:\n%s", build)
	}
	rest := build[i+len(marker):]
	j := strings.Index(rest, "')")
	if j < 0 {
		t.Fatalf("unterminated embedded build.sh")
	}
	raw, err := base64.StdEncoding.DecodeString(rest[:j])
	if err != nil {
		t.Fatal(err)
	}
	sh := string(raw)
	for _, want := range []string{`export GOOS='windows'`, `export GOARCH='amd64'`, `export CGO_ENABLED='0'`, `go build -o bin/x.exe .`} {
		if !strings.Contains(sh, want) {
			t.Errorf("build.sh missing %q:\n%s", want, sh)
		}
	}
}

// build.sh 里 cd 失败必须中止步骤（env 导出不能破坏短路）；env 必须真的生效。
func TestBuildScriptCwdFailureAbortsStepAndEnvApplies(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	var bad ciDoc
	if err := json.Unmarshal([]byte(`{"build":[{"id":"b","cmd":"touch ran","cwd":"missing","env":{"A":"1","B":"2"}}]}`), &bad); err != nil {
		t.Fatal(err)
	}
	script, err := buildScript(&bad)
	if err != nil {
		t.Fatal(err)
	}
	badPath := filepath.Join(dir, "bad.sh")
	if err := os.WriteFile(badPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("bash", badPath).CombinedOutput(); err == nil {
		t.Fatalf("missing cwd must fail the step: %s", out)
	}
	if _, err := os.Stat(filepath.Join(dir, "src", "ran")); err == nil {
		t.Fatal("cmd ran despite cd failure")
	}

	var good ciDoc
	if err := json.Unmarshal([]byte(`{"build":[{"id":"b","cmd":"printf '%s-%s' \"$A\" \"$B\" > envout","cwd":".","env":{"A":"hello","B":"world"}}]}`), &good); err != nil {
		t.Fatal(err)
	}
	script2, err := buildScript(&good)
	if err != nil {
		t.Fatal(err)
	}
	goodPath := filepath.Join(dir, "good.sh")
	if err := os.WriteFile(goodPath, []byte(script2), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("bash", goodPath).CombinedOutput(); err != nil {
		t.Fatalf("good build failed: %v %s", err, out)
	}
	got, err := os.ReadFile(filepath.Join(dir, "src", "envout"))
	if err != nil || string(got) != "hello-world" {
		t.Fatalf("envout = %q err=%v", got, err)
	}
}

// 环境指纹探针的任何失败（bash/go 缺失、ssh 断开）都是构建机基础设施问题，不能算项目构建失败。
func TestEnvFingerprintFailuresAreInfra(t *testing.T) {
	for _, code := range []int{1, 126, 127, 255} {
		ex := &fakeExec{err: testutil.ExitErr(code)}
		b := newWindowsCI(okConfig(), ex.fn)
		_, err := b.EnvFingerprint(context.Background())
		if !errors.Is(err, ErrBuildInfra) {
			t.Fatalf("exit %d: err = %v, want ErrBuildInfra", code, err)
		}
		script := decodePSCommand(t, ex.sshArgvs[0])
		if !strings.Contains(script, "$ErrorActionPreference = 'Stop'") {
			t.Fatalf("fingerprint script must stop on errors:\n%s", script)
		}
	}
}

func TestGitBashDirNormalized(t *testing.T) {
	cfg := okConfig()
	cfg.GitBashDir = `  D:\Tools\Git\  `
	w := newWindowsCI(cfg, (&fakeExec{}).fn).(*windowsCI)
	pre := w.pathPrelude()
	if !strings.Contains(pre, `D:\Tools\Git\bin;D:\Tools\Git\usr\bin;D:\Tools\Git\usr\bin\core_perl;`) || strings.Contains(pre, `Git\\`) {
		t.Fatalf("pathPrelude = %q", pre)
	}
}

// 显式 PATH 把 Git 的 usr/bin 放到前面后，裸 tar.exe 会解析到 GNU tar，
// 把 C:\... 当成远端主机（Cannot connect to C: resolve failed）；必须用系统 tar。
func TestWindowsBuildUsesSystemTar(t *testing.T) {
	ex := &fakeExec{}
	b := newWindowsCI(okConfig(), ex.fn).(*windowsCI)
	script := decodePSCommand(t, b.mainScript(`C:\ci\runs\x`, "#!/bin/bash\n", []string{"x.exe"}, "0123456789abcdef0123456789abcdef"))
	const wantExtract = `& "$env:SystemRoot\System32\tar.exe" -xf $tar -C $src`
	if !strings.Contains(script, wantExtract) {
		t.Errorf("main script must use system tar (%s):\n%s", wantExtract, script)
	}
	if strings.Contains(script, "& tar.exe") {
		t.Errorf("main script must not call bare tar.exe:\n%s", script)
	}
	dir := t.TempDir()
	manifest := []byte(strings.Repeat("a", 64) + "  x.exe\n")
	_ = b.downloadProducts(context.Background(), `C:\ci\runs\x`, manifest, dir)
	if len(ex.sshArgvs) != 1 {
		t.Fatalf("download calls = %d, want 1", len(ex.sshArgvs))
	}
	joined := strings.Join(ex.sshArgvs[0], " ")
	if !strings.Contains(joined, `%SystemRoot%\System32\tar.exe`) {
		t.Errorf("download must use system tar, argv: %s", joined)
	}
}

// 构建超时：BuildTimeout 杀掉的 ssh 是 ExitError(-1)；必须按构建 ctx 判成
// build_infra_failed(transient)，并靠 nonce 绑定的 run.pid + taskkill /T 杀远端进程树。
func TestWindowsBuildTimeoutKillsTreeByPID(t *testing.T) {
	var mu sync.Mutex
	var argvs [][]string
	calls := 0
	var runNonce string
	fn := func(ctx context.Context, argv []string, stdin io.Reader) ([]byte, []byte, error) {
		mu.Lock()
		calls++
		n := calls
		argvs = append(argvs, append([]string(nil), argv...))
		mu.Unlock()
		switch n {
		case 1:
			return []byte("go1.27.5 windows/amd64"), nil, nil
		case 2:
			runNonce = securityNonce(decodeEncodedCommands(argv))
			<-ctx.Done() // 模拟长构建被 BuildTimeout 终止
			return nil, nil, exitError{code: -1}
		case 3:
			return []byte(runNonce + " 4242 133500000000000000\n"), nil, nil // 读 run.pid（nonce + pid + 创建时间）
		default:
			return nil, nil, nil // taskkill
		}
	}
	cfg := okConfig()
	cfg.BuildTimeout = 100 * time.Millisecond
	b := newWindowsCI(cfg, fn)
	_, err := b.Build(context.Background(), okRequest(t))
	if !errors.Is(err, ErrBuildInfra) || !errors.Is(err, ErrBuildInfraTransient) || errors.Is(err, ErrBuildFailed) {
		t.Fatalf("timeout err = %v, want build_infra_failed transient", err)
	}
	mu.Lock()
	defer mu.Unlock()
	var sawPIDRead, sawTaskkill, sawInstanceCheck bool
	for _, argv := range argvs {
		joined := strings.Join(argv, " ")
		text := decodeEncodedCommands(argv)
		if strings.Contains(text, "run.pid") {
			sawPIDRead = true
		}
		if strings.Contains(text, "StartTime.ToFileTimeUtc() -ne [long]133500000000000000") {
			sawInstanceCheck = true
		}
		if strings.Contains(joined, "taskkill /T /F /PID 4242") {
			sawTaskkill = true
		}
	}
	if !sawPIDRead || !sawInstanceCheck || !sawTaskkill {
		t.Fatalf("kill must read run.pid, verify the process instance, then taskkill /T (pid-read=%v instance=%v taskkill=%v), argvs=%v",
			sawPIDRead, sawInstanceCheck, sawTaskkill, argvs)
	}
}

// decodeEncodedCommands 把 ssh argv 里的 PowerShell -EncodedCommand 解开，
// 方便对远端脚本内容做断言（编码后 argv 里看不到明文）。
func decodeEncodedCommands(argv []string) string {
	var out strings.Builder
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] != "-EncodedCommand" {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(argv[i+1])
		if err != nil {
			continue
		}
		u := make([]uint16, len(raw)/2)
		for j := range u {
			u[j] = uint16(raw[2*j]) | uint16(raw[2*j+1])<<8
		}
		out.WriteString(string(utf16.Decode(u)))
	}
	return out.String()
}

// 失败的 Build 不能把本地临时 resultDir 留在 /tmp（ProductsDir/日志目录都在里面）。
func TestWindowsBuildFailureCleansResultDir(t *testing.T) {
	runID := "20261216T010203-demo-clean"
	pattern := filepath.Join(os.TempDir(), "pve-ci-build-"+runID+"-*")
	before, _ := filepath.Glob(pattern)
	ex := &fakeExec{steps: []fakeStep{{stdout: "go1.27.5 windows/amd64"}, {err: testutil.ExitErr(1)}}}
	b := newWindowsCI(WindowsCIConfig{Host: "h", BuildTimeout: time.Minute}, ex.fn)
	req := Request{RunID: runID, Project: "demo",
		SourceTar: testutil.MkTarBody(t, "main.go", "package main\n"), CIJSON: []byte(`{"build":[]}`)}
	if _, err := b.Build(context.Background(), req); err == nil {
		t.Fatal("expected build error")
	}
	after, _ := filepath.Glob(pattern)
	for _, dir := range after {
		if !slices.Contains(before, dir) {
			t.Fatalf("failed build leaked temp dir %s", dir)
		}
	}
}

// BuildTimeout 必须覆盖产物下载阶段：主构建成功后下载卡住也要在预算内失败且归为 infra。
func TestWindowsProductDownloadHonorsBuildTimeout(t *testing.T) {
	var calls int
	var req Request
	fn := func(ctx context.Context, argv []string, stdin io.Reader) ([]byte, []byte, error) {
		calls++
		switch calls {
		case 1:
			return []byte("go1.27.5 windows/amd64"), nil, nil
		case 2:
			return []byte(trustedSecurityOutput(t, argv, req, true, true, shaOf("binary")+"  hello-win.exe")), nil, nil
		default:
			<-ctx.Done()
			return nil, nil, exitError{code: -1}
		}
	}
	cfg := okConfig()
	cfg.BuildTimeout = 100 * time.Millisecond
	b := newWindowsCI(cfg, fn)
	req = Request{RunID: "20261216T010203-demo-abcd", Project: "demo",
		SourceTar: testutil.MkTarBody(t, "main.go", "package main\n"),
		CIJSON:    []byte(`{"stage":[{"from":"hello-win.exe","to":"hello-win.exe"}]}`)}
	_, err := b.Build(context.Background(), req)
	if !errors.Is(err, ErrBuildInfra) || !errors.Is(err, ErrBuildInfraTransient) {
		t.Fatalf("download timeout err = %v, want transient infra", err)
	}
}

// 成功构建暴露本地 resultDir 根：manifest/build.log 都在 ProductsDir 之外，
// 只删 ProductsDir 会把整个气泡目录留在 /tmp。
func TestWindowsBuildResultExposesRootDir(t *testing.T) {
	body := "binary"
	req := Request{RunID: "20261216T010203-demo-root", Project: "demo",
		SourceTar: testutil.MkTarBody(t, "main.go", "package main\n"),
		CIJSON:    []byte(`{"stage":[{"from":"hello-win.exe","to":"hello-win.exe"}]}`)}
	ex := &fakeExec{stepFn: func(index int, argv []string) fakeStep {
		switch index {
		case 0:
			return fakeStep{stdout: "go1.27.5 windows/amd64"}
		case 1:
			return fakeStep{stdout: trustedSecurityOutput(t, argv, req, true, true, shaOf(body)+"  hello-win.exe")}
		case 2:
			return fakeStep{stdout: string(productsTar(t, "hello-win.exe", body))}
		default:
			return fakeStep{}
		}
	}}
	b := newWindowsCI(okConfig(), ex.fn)
	res, err := b.Build(context.Background(), req)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	defer func() { _ = os.RemoveAll(res.RootDir) }()
	if res.RootDir == "" {
		t.Fatal("Result.RootDir must point at the local result dir")
	}
	if filepath.Dir(res.ProductsDir) != res.RootDir {
		t.Fatalf("ProductsDir %q not under RootDir %q", res.ProductsDir, res.RootDir)
	}
	for _, p := range []string{res.ManifestPath, res.LogPath} {
		if filepath.Dir(p) != res.RootDir {
			t.Fatalf("%q must live under RootDir %q", p, res.RootDir)
		}
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("stat %s: %v", p, err)
		}
	}
}
