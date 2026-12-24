package buildbackend

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// 构建输出与产物 tar 都没有上限：整段进内存会让一次啰嗦的构建把控制器打爆（WIN-P1-1）。
// 生产路径必须把 stdout 流给调用方，只把有上限的 stderr 尾部留在内存里。
func TestDefaultExecStreamStreamsStdoutAndBoundsStderr(t *testing.T) {
	if _, err := exec.LookPath("/bin/sh"); err != nil {
		t.Skip("/bin/sh unavailable")
	}
	var out bytes.Buffer
	stderr, err := defaultExecStream(context.Background(), []string{"/bin/sh", "-c",
		"head -c 300000 /dev/zero | tr '\\0' 'x'; head -c 3000000 /dev/zero | tr '\\0' 'e' >&2; echo BOOM-AT-END >&2"}, nil, &out)
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	if out.Len() != 300000 {
		t.Fatalf("streamed stdout = %d bytes, want 300000 (nothing may be dropped)", out.Len())
	}
	if len(stderr) > (1<<20)+256 {
		t.Fatalf("stderr = %d bytes, must be capped at the tail buffer size", len(stderr))
	}
	if !strings.Contains(string(stderr), "BOOM-AT-END") {
		t.Fatalf("stderr tail lost: %q", stderr[:80])
	}
}

func TestDefaultExecStreamMapsExitCode(t *testing.T) {
	if _, err := exec.LookPath("/bin/sh"); err != nil {
		t.Skip("/bin/sh unavailable")
	}
	_, err := defaultExecStream(context.Background(), []string{"/bin/sh", "-c", "echo oops >&2; exit 7"}, nil, io.Discard)
	var coder interface{ ExitCode() int }
	if !errors.As(err, &coder) || coder.ExitCode() != 7 {
		t.Fatalf("err = %v (%T), want exitError code 7", err, err)
	}
}

// markerSink 必须一条协议行都不漏（判定与 manifest 都靠它们），同时把无上限的噪声
// 压成有限尾部。
func TestMarkerSinkKeepsProtocolLinesAndBoundsTail(t *testing.T) {
	const nonce = "0123456789abcdef0123456789abcdef"
	sink := newMarkerSink(nonce)
	var noise strings.Builder
	for i := 0; i < 5000; i++ {
		noise.WriteString("compiling something noisy " + strings.Repeat("x", 40) + "\n")
	}
	// 分块写入，并故意把一条协议行切成两块，验证跨块的行不会被漏掉。
	full := "PVECI-" + nonce + " SHA deadbeef\n" + noise.String() +
		"PVECI-" + nonce + " MANIFEST " + strings.Repeat("a", 64) + "  bin/app.exe\n" +
		"PVECI-" + nonce + " DONE\n"
	first := full[:200]
	for _, chunk := range []string{first, full[200:260], full[260:]} {
		if _, err := sink.Write([]byte(chunk)); err != nil {
			t.Fatal(err)
		}
	}
	got := string(sink.stdout())
	for _, want := range []string{"SHA deadbeef", "MANIFEST", "DONE"} {
		if !strings.Contains(got, want) {
			t.Fatalf("marker %q missing from collected stdout:\n%s", want, got)
		}
	}
	if lines := strings.Count(got, "\n"); lines > 45 {
		t.Fatalf("collected stdout has %d lines; the noise tail is unbounded", lines)
	}
}

func TestTailBufferMarksDroppedBytes(t *testing.T) {
	tb := newTailBuffer(10)
	_, _ = tb.Write([]byte("0123456789abcdefghij"))
	got := string(tb.Bytes())
	if !strings.HasSuffix(got, "bcdefghij") {
		t.Fatalf("tail = %q, want the last 10 bytes", got)
	}
	if !strings.Contains(got, "dropped") {
		t.Fatalf("tail = %q, must state that bytes were dropped", got)
	}
}

// 传输断掉（SSH 255）时远端可能还在跑：没有 DONE 就必须回收，不能只处理超时。
func TestWindowsBuildKillsRemoteWhenTransportDiesWithoutDone(t *testing.T) {
	var mu sync.Mutex
	var argvs []string
	var nonce string
	req := okRequest(t)
	ex := &fakeExec{stepFn: func(index int, argv []string) fakeStep {
		text := decodeEncodedCommands(argv)
		mu.Lock()
		argvs = append(argvs, strings.Join(argv, " ")+"\n"+text)
		mu.Unlock()
		switch index {
		case 0:
			return fakeStep{stdout: "go1.27.5 windows/amd64"}
		case 1:
			nonce = securityNonce(text)
			// 只回了 SHA，连接就断了：没有 DONE。
			sha, err := fileSHA(req.SourceTar)
			if err != nil {
				t.Fatal(err)
			}
			return fakeStep{stdout: "PVECI-" + nonce + " SHA " + sha + "\n",
				err: exitError{code: 255}}
		case 2:
			return fakeStep{stdout: nonce + " 4242 133500000000000000\n"} // run.pid：nonce + pid + 创建时间
		case 3:
			return fakeStep{stdout: ""} // 身份核验通过（创建时间匹配）
		default:
			return fakeStep{}
		}
	}}
	b := newWindowsCI(okConfig(), ex.fn)
	_, err := b.Build(context.Background(), req)
	if !errors.Is(err, ErrBuildInfra) {
		t.Fatalf("err = %v, want ErrBuildInfra", err)
	}
	mu.Lock()
	defer mu.Unlock()
	joined := strings.Join(argvs, "\n")
	if !strings.Contains(joined, "StartTime.ToFileTimeUtc() -ne [long]133500000000000000") {
		t.Fatalf("kill issued without verifying the recorded process instance:\n%s", joined)
	}
	if !strings.Contains(joined, "taskkill /T /F /PID 4242") {
		t.Fatalf("no taskkill although the remote build never reported DONE:\n%s", joined)
	}
}

// PID 会被复用：身份核验不匹配时绝不能下 taskkill（那是在杀别人的进程）。
func TestWindowsBuildNoKillWhenProcessIdentityMismatch(t *testing.T) {
	var mu sync.Mutex
	var argvs []string
	var nonce string
	req := okRequest(t)
	ex := &fakeExec{stepFn: func(index int, argv []string) fakeStep {
		text := decodeEncodedCommands(argv)
		mu.Lock()
		argvs = append(argvs, strings.Join(argv, " ")+"\n"+text)
		mu.Unlock()
		switch index {
		case 0:
			return fakeStep{stdout: "go1.27.5 windows/amd64"}
		case 1:
			nonce = securityNonce(text)
			return fakeStep{stdout: "PVECI-" + nonce + " SHA deadbeef\n", err: exitError{code: 255}}
		case 2:
			return fakeStep{stdout: nonce + " 4242 133500000000000000\n"}
		case 3:
			return fakeStep{stdout: "PVECI-KILL-MISMATCH\n"}
		default:
			return fakeStep{}
		}
	}}
	b := newWindowsCI(okConfig(), ex.fn)
	if _, err := b.Build(context.Background(), req); !errors.Is(err, ErrBuildInfra) {
		t.Fatalf("err = %v, want ErrBuildInfra", err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, a := range argvs {
		if strings.Contains(a, "taskkill /T /F /PID") {
			t.Fatalf("taskkill issued for a process that no longer belongs to the run:\n%s", a)
		}
	}
}

// rd 失败此前是静默的：泄漏的远端工作目录既占磁盘，下一轮又会在同名目录里读到残渣。
func TestWindowsBuildCleanupResidueFailsBuild(t *testing.T) {
	req := okRequest(t)
	ex := &fakeExec{stepFn: func(index int, argv []string) fakeStep {
		switch index {
		case 0:
			return fakeStep{stdout: "go1.27.5 windows/amd64"}
		case 1:
			return fakeStep{stdout: trustedSecurityOutput(t, argv, req, true, true, "")}
		case 3:
			return fakeStep{stdout: "PVECI-CLEANUP-RESIDUE\n"}
		default:
			return fakeStep{}
		}
	}}
	b := newWindowsCI(okConfig(), ex.fn)
	_, err := b.Build(context.Background(), req)
	if !errors.Is(err, ErrBuildInfra) {
		t.Fatalf("err = %v, want ErrBuildInfra when the remote work dir survives", err)
	}
	if !strings.Contains(err.Error(), "still present") {
		t.Fatalf("err = %v, want the residue named", err)
	}
}

// 验收矩阵要求「连不上构建机」按重试预算跑 3 次 attempt：注入的故障必须带 transient 标记，
// 否则重试逻辑根本不覆盖它。
func TestBuildUnreachableFaultIsTransient(t *testing.T) {
	t.Setenv("PVE_CI_FAULT_ALLOW", "1")
	t.Setenv("PVE_CI_FAULT", "build_unreachable")
	ex := &fakeExec{stepFn: func(int, []string) fakeStep { return fakeStep{} }}
	b := newWindowsCI(okConfig(), ex.fn)
	_, err := b.Build(context.Background(), okRequest(t))
	if !errors.Is(err, ErrBuildInfra) || !errors.Is(err, ErrBuildInfraTransient) {
		t.Fatalf("err = %v, want ErrBuildInfra + ErrBuildInfraTransient", err)
	}
}

// 清理远端进程用的是「已取消的构建 ctx」：kill 必须能在父 ctx 取消后继续发出请求，
// 否则超时路径只会留下一个跑不完的构建。
func TestKillSurvivesCancelledParentContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ex := &fakeExec{stepFn: func(int, []string) fakeStep { return fakeStep{stdout: "not-bound\n"} }}
	w := newWindowsCI(okConfig(), ex.fn).(*windowsCI)
	if err := w.killRun(context.WithoutCancel(ctx), "20261216T010203-demo-abcd", strings.Repeat("a", 32)); err == nil {
		t.Fatal("err = nil, want the nonce-binding error")
	}
	if ex.calls != 1 {
		t.Fatalf("calls = %d, want the detached context to reach the host once", ex.calls)
	}
}

// TestBuildScriptPerStepTimeout 固定住「ci.json 的 build[].timeout 真的进脚本」这件事：
// 此前后端解析了这个字段却从不使用，配置里的超时是假的。
//
// 必须用 coreutils 的 timeout 前台包装，不能再用后台 `sleep` 监视器：Windows OpenSSH
// 会一直等到会话里最后一个进程退出，后台 sleep 会让每次构建都拖满整段超时预算
// （真机复现：533ms 的 go build 之后 ssh 仍挂 180s，verdict 报成 build_infra_failed）。
func TestBuildScriptWrapsStepWithItsOwnTimeout(t *testing.T) {
	var doc ciDoc
	if err := json.Unmarshal([]byte(`{"build":[{"id":"compile","cmd":"go build ./...","timeout":"90s"}]}`), &doc); err != nil {
		t.Fatal(err)
	}
	script, err := buildScript(&doc)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"timeout -k 5 90 bash .pve-ci-step-1.sh", "rm -f .pve-ci-step-1.sh", "build step compile timed out after 90s", "exit $_rc"} {
		if !strings.Contains(script, want) {
			t.Fatalf("script missing %q:\n%s", want, script)
		}
	}
	for _, forbidden := range []string{"sleep ", "$!", "_watch", "&\n"} {
		if strings.Contains(script, forbidden) {
			t.Fatalf("script must not background a watchdog (%q):\n%s", forbidden, script)
		}
	}
}

func TestBuildScriptWithoutTimeoutStaysPlain(t *testing.T) {
	var doc ciDoc
	if err := json.Unmarshal([]byte(`{"build":[{"id":"compile","cmd":"go build"}]}`), &doc); err != nil {
		t.Fatal(err)
	}
	script, err := buildScript(&doc)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(script, "sleep ") || strings.Contains(script, "timeout -k") {
		t.Fatalf("unspecified timeout must not add a watchdog:\n%s", script)
	}
}

// 超时必须真的按时终止步骤并留下可读原因（不只是脚本里有 timeout 这个字）。
// macOS 默认没有 coreutils timeout；构建机是 Git for Windows，Linux 有，装不到就跳过。
func TestBuildScriptTimeoutKillsHungStep(t *testing.T) {
	if _, err := exec.LookPath("timeout"); err != nil {
		t.Skip("no coreutils timeout on this host")
	}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	var doc ciDoc
	if err := json.Unmarshal([]byte(`{"build":[{"id":"hang","cmd":"sleep 30; echo should-not-run","timeout":"1s"}]}`), &doc); err != nil {
		t.Fatal(err)
	}
	script, err := buildScript(&doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "build.sh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	cmd := exec.Command("bash", "build.sh")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("hung step must fail, output:\n%s", out)
	}
	if elapsed > 15*time.Second {
		t.Fatalf("timeout did not fire promptly: %s", elapsed)
	}
	if !strings.Contains(string(out), "build step hang timed out after 1s") {
		t.Fatalf("missing timeout reason:\n%s", out)
	}
	if strings.Contains(string(out), "should-not-run") {
		t.Fatalf("step kept running after timeout:\n%s", out)
	}
}

// 解析不了的/非正的超时值必须报错（按配置问题归类），不能退回「不限」。
func TestBuildScriptRejectsBadTimeout(t *testing.T) {
	for _, raw := range []string{"0s", "-5m", "500ms", "12ns", "twelve"} {
		var doc ciDoc
		if err := json.Unmarshal([]byte(`{"build":[{"id":"compile","cmd":"go build","timeout":"`+raw+`"}]}`), &doc); err != nil {
			t.Fatal(err)
		}
		if _, err := buildScript(&doc); !errors.Is(err, ErrConfigInvalid) {
			t.Fatalf("timeout %q: err = %v, want ErrConfigInvalid", raw, err)
		}
	}
}

// 调用方已经带了指纹（身份阶段探过）就不该再探一次：每次 attempt 两次 SSH 往返
// 只是把构建机的负载翻倍。
func TestBuildReusesCallerFingerprint(t *testing.T) {
	req := okRequest(t)
	req.EnvFingerprint = strings.Repeat("f", 64)
	ex := &fakeExec{stepFn: func(index int, argv []string) fakeStep {
		switch index {
		case 0:
			return fakeStep{stdout: trustedSecurityOutput(t, argv, req, true, true, "")}
		default:
			return fakeStep{}
		}
	}}
	b := newWindowsCI(okConfig(), ex.fn)
	res, err := b.Build(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if res.EnvFingerprint != strings.Repeat("f", 64) {
		t.Fatalf("fingerprint = %q, want the caller-provided one", res.EnvFingerprint)
	}
	ex.mu.Lock()
	defer ex.mu.Unlock()
	for _, argv := range ex.sshArgvs {
		if strings.Contains(decodeEncodedCommands(argv), "go version") {
			t.Fatalf("re-probed the toolchain although the caller supplied the fingerprint: %v", argv)
		}
	}
	if ex.calls != 3 {
		t.Fatalf("calls = %d, want build + rd + cleanup verify only", ex.calls)
	}
}

func TestDownloadProductsReportsEarlyReaderClose(t *testing.T) {
	// manifest 与 tar 内容不一致：解包必须在校验处报错，而不是等整包传完。
	manifest := shaOf("payload") + "  app.exe\n"
	buf := &bytes.Buffer{}
	tw := tar.NewWriter(buf)
	_ = tw.WriteHeader(&tar.Header{Name: "app.exe", Mode: 0o600, Size: int64(len("other"))})
	_, _ = tw.Write([]byte("other"))
	_ = tw.Close()
	dir := t.TempDir()
	err := extractProducts(bytes.NewReader(buf.Bytes()), []byte(manifest), dir)
	if err == nil || !strings.Contains(err.Error(), "sha mismatch") {
		t.Fatalf("err = %v, want sha mismatch", err)
	}
}

// 构建本身失败时，defer 里 cleanup 的错误此前被整个丢掉：远端目录泄漏没人知道。
// 失败必须同时保留原始分类（sentinel 不变）并点名残留目录。
func TestWindowsBuildCleanupResidueNotSwallowedOnBuildFailure(t *testing.T) {
	req := okRequest(t)
	var cleanupCalls int
	ex := &fakeExec{stepFn: func(index int, argv []string) fakeStep {
		switch index {
		case 0:
			return fakeStep{stdout: "go1.27.5 windows/amd64"}
		case 1:
			nonce := securityNonce(decodeEncodedCommands(argv))
			return fakeStep{stdout: "PVECI-" + nonce + " BUILDFAIL compile failed\n", err: exitError{code: 3}}
		case 2:
			// killUnfinished 的 run.pid 读取：目录不在 → 无需 kill
			return fakeStep{stdout: ""}
		default:
			cleanupCalls++
			if cleanupCalls == 1 {
				return fakeStep{} // rd 成功
			}
			return fakeStep{stdout: "PVECI-CLEANUP-RESIDUE\n"}
		}
	}}
	b := newWindowsCI(okConfig(), ex.fn)
	_, err := b.Build(context.Background(), req)
	if !errors.Is(err, ErrBuildFailed) {
		t.Fatalf("err = %v, want original ErrBuildFailed classification kept", err)
	}
	if !strings.Contains(err.Error(), "still present") {
		t.Fatalf("err = %v, cleanup residue on the failure path was swallowed", err)
	}
}

// bsdtar（Windows 系统 tar）把产物 tar 补齐到 10KiB 记录边界；Go 的 tar.Reader
// 在两道 EOF 零块处就停，剩下的填充字节还在管道里。downloadProducts 此前读完 tar
// 立刻关读端，写侧 goroutine 下一笔填充写进已关管道得到 io.ErrClosedPipe，整次构建
// 被误判成 build_infra_failed（真机 20261223T181001 复现：构建本身约 2s 成功）。
func TestDownloadProductsDrainsTrailingTarPadding(t *testing.T) {
	payload := []byte("payload")
	buf := &bytes.Buffer{}
	tw := tar.NewWriter(buf)
	if err := tw.WriteHeader(&tar.Header{Name: "app.exe", Mode: 0o600, Size: int64(len(payload))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	tarBytes := buf.Bytes()
	pad := make([]byte, 10240)
	manifest := []byte(shaOf(string(payload)) + "  app.exe\n")

	execStream := func(ctx context.Context, argv []string, stdin io.Reader, out io.Writer) ([]byte, error) {
		if _, err := out.Write(tarBytes); err != nil {
			return nil, err
		}
		// 给解包器时间读到 tar EOF 并返回，再写填充字节；不排空就会写进已关读端。
		time.Sleep(100 * time.Millisecond)
		if _, err := out.Write(pad); err != nil {
			return nil, err
		}
		return nil, nil
	}
	dir := t.TempDir()
	b := newWindowsCIStream(okConfig(), (&fakeExec{}).fn, execStream).(*windowsCI)
	if err := b.downloadProducts(context.Background(), `C:\ci\runs\x`, manifest, dir); err != nil {
		t.Fatalf("downloadProducts: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "app.exe"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("product = %q, want %q", got, payload)
	}
}

// 步骤自身以 124/137 退出（或外部 SIGKILL）时不能被说成 timed out：
// 只有实际耗时达到预算才报 timed out，否则如实报 exited with code。
func TestBuildScriptQuickExit124IsNotReportedAsTimeout(t *testing.T) {
	if _, err := exec.LookPath("timeout"); err != nil {
		t.Skip("no coreutils timeout on this host")
	}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	var doc ciDoc
	if err := json.Unmarshal([]byte(`{"build":[{"id":"self124","cmd":"exit 124","timeout":"90s"}]}`), &doc); err != nil {
		t.Fatal(err)
	}
	script, err := buildScript(&doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "build.sh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "build.sh")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("step exiting 124 must fail the script, output:\n%s", out)
	}
	if strings.Contains(string(out), "timed out after") {
		t.Fatalf("quick exit 124 mislabeled as timeout:\n%s", out)
	}
	if !strings.Contains(string(out), "exited with code 124") {
		t.Fatalf("missing accurate exit-code diagnostic:\n%s", out)
	}
}
