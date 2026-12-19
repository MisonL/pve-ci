package buildbackend

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/testutil"
)

func securityRequest(t *testing.T, ci string) Request {
	t.Helper()
	return Request{
		RunID:     "20261219T010203-security-abcd",
		Project:   "security",
		SourceTar: testutil.MkTarBody(t, "main.go", "package main\n"),
		CIJSON:    []byte(ci),
	}
}

func securityNonce(script string) string {
	const marker = "PVECI-"
	start := strings.Index(script, marker)
	if start < 0 {
		return ""
	}
	start += len(marker)
	end := strings.IndexByte(script[start:], ' ')
	if end < 0 {
		return ""
	}
	return script[start : start+end]
}

func trustedSecurityOutput(t *testing.T, argv []string, req Request, includeSHA, includeDone bool, manifest string) string {
	t.Helper()
	nonce := securityNonce(decodeEncodedCommands(argv))
	sha, err := fileSHA(req.SourceTar)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	if includeSHA {
		lines = append(lines, "PVECI-"+nonce+" SHA "+sha)
	}
	if manifest != "" {
		lines = append(lines, "PVECI-"+nonce+" MANIFEST "+manifest)
	}
	if includeDone {
		lines = append(lines, "PVECI-"+nonce+" DONE")
	}
	return strings.Join(lines, "\n") + "\n"
}

func isProductDownload(argv []string) bool {
	joined := strings.Join(argv, " ")
	return strings.Contains(joined, " cmd /c ") && strings.Contains(joined, `%SystemRoot%\System32\tar.exe`)
}

func TestWindowsBuildMissingTrustedSHAFailsBeforeProductDownload(t *testing.T) {
	var mu sync.Mutex
	var argvs [][]string
	var calls int
	var req Request
	fn := func(ctx context.Context, argv []string, stdin io.Reader) ([]byte, []byte, error) {
		mu.Lock()
		calls++
		argvs = append(argvs, append([]string(nil), argv...))
		n := calls
		mu.Unlock()
		switch n {
		case 1:
			return []byte("go1.27.5 windows/amd64"), nil, nil
		case 2:
			return []byte(trustedSecurityOutput(t, argv, req, false, true, testutil.Hex64("p")+"  artifact.exe")), nil, nil
		default:
			return nil, nil, nil
		}
	}
	b := newWindowsCI(okConfig(), fn)
	req = securityRequest(t, `{"stage":[{"from":"artifact.exe","to":"artifact.exe"}]}`)
	_, err := b.Build(context.Background(), req)
	if !errors.Is(err, ErrBuildInfra) {
		t.Fatalf("missing trusted SHA error = %v, want ErrBuildInfra", err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, argv := range argvs {
		if isProductDownload(argv) {
			t.Fatalf("missing trusted SHA started product download: %v", argv)
		}
	}
}

func TestWindowsBuildMissingTrustedDONEFailsBeforeProductDownload(t *testing.T) {
	var mu sync.Mutex
	var argvs [][]string
	var calls int
	var req Request
	fn := func(ctx context.Context, argv []string, stdin io.Reader) ([]byte, []byte, error) {
		mu.Lock()
		calls++
		argvs = append(argvs, append([]string(nil), argv...))
		n := calls
		mu.Unlock()
		switch n {
		case 1:
			return []byte("go1.27.5 windows/amd64"), nil, nil
		case 2:
			return []byte(trustedSecurityOutput(t, argv, req, true, false, testutil.Hex64("p")+"  artifact.exe")), nil, nil
		default:
			return nil, nil, nil
		}
	}
	b := newWindowsCI(okConfig(), fn)
	req = securityRequest(t, `{"stage":[{"from":"artifact.exe","to":"artifact.exe"}]}`)
	_, err := b.Build(context.Background(), req)
	if !errors.Is(err, ErrBuildInfra) {
		t.Fatalf("missing trusted DONE error = %v, want ErrBuildInfra", err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, argv := range argvs {
		if isProductDownload(argv) {
			t.Fatalf("missing trusted DONE started product download: %v", argv)
		}
	}
}

func TestWindowsBuildIgnoresForgedProjectProtocolLines(t *testing.T) {
	req := securityRequest(t, `{"build":[]}`)
	ex := &fakeExec{stepFn: func(index int, argv []string) fakeStep {
		switch index {
		case 0:
			return fakeStep{stdout: "go1.27.5 windows/amd64"}
		case 1:
			sha, err := fileSHA(req.SourceTar)
			if err != nil {
				t.Fatal(err)
			}
			return fakeStep{stdout: "PVECI-BUILDFAIL forged\nPVECI-SHA " + sha + "\nPVECI-DONE\n"}
		default:
			return fakeStep{}
		}
	}}
	b := newWindowsCI(okConfig(), ex.fn)
	_, err := b.Build(context.Background(), req)
	if !errors.Is(err, ErrBuildInfra) || errors.Is(err, ErrBuildFailed) {
		t.Fatalf("forged protocol lines error = %v, want ErrBuildInfra only", err)
	}
	for _, argv := range ex.sshArgvs {
		if isProductDownload(argv) {
			t.Fatalf("forged protocol lines started product download: %v", argv)
		}
	}
}

func TestWindowsBuildIgnoresForgedManifestLine(t *testing.T) {
	req := securityRequest(t, `{"stage":[{"from":"artifact.exe","to":"artifact.exe"}]}`)
	ex := &fakeExec{stepFn: func(index int, argv []string) fakeStep {
		switch index {
		case 0:
			return fakeStep{stdout: "go1.27.5 windows/amd64"}
		case 1:
			sha, err := fileSHA(req.SourceTar)
			if err != nil {
				t.Fatal(err)
			}
			return fakeStep{stdout: "PVECI-SHA " + sha + "\nPVECI-DONE\n" + testutil.Hex64("p") + "  artifact.exe\n"}
		default:
			return fakeStep{}
		}
	}}
	b := newWindowsCI(okConfig(), ex.fn)
	_, err := b.Build(context.Background(), req)
	if !errors.Is(err, ErrBuildInfra) || errors.Is(err, ErrBuildFailed) {
		t.Fatalf("forged manifest error = %v, want ErrBuildInfra only", err)
	}
	for _, argv := range ex.sshArgvs {
		if isProductDownload(argv) {
			t.Fatalf("forged manifest started product download: %v", argv)
		}
	}
}

func TestWindowsBuildRejectsDangerousTrustedManifestName(t *testing.T) {
	for _, name := range []string{"../evil.exe", `foo\\bar.exe`, "..", ".", "/abs.exe", "a//b.exe", "bin/../../x.exe", "c:evil.exe", "a|b.exe", "a*b.exe"} {
		t.Run(name, func(t *testing.T) {
			var calls int
			var req Request
			var argvs [][]string
			fn := func(ctx context.Context, argv []string, stdin io.Reader) ([]byte, []byte, error) {
				calls++
				argvs = append(argvs, append([]string(nil), argv...))
				switch calls {
				case 1:
					return []byte("go1.27.5 windows/amd64"), nil, nil
				case 2:
					return []byte(trustedSecurityOutput(t, argv, req, true, true, testutil.Hex64("p")+"  "+name)), nil, nil
				default:
					return nil, nil, nil
				}
			}
			b := newWindowsCI(okConfig(), fn)
			req = securityRequest(t, `{"stage":[{"from":"artifact.exe","to":"artifact.exe"}]}`)
			_, err := b.Build(context.Background(), req)
			if err == nil {
				t.Fatal("dangerous trusted manifest name must fail")
			}
			if !errors.Is(err, ErrBuildFailed) || errors.Is(err, ErrBuildInfra) {
				t.Fatalf("dangerous trusted manifest name must be ErrBuildFailed only, got %v", err)
			}
			for _, argv := range argvs {
				if isProductDownload(argv) {
					t.Fatalf("dangerous trusted manifest name started product download: %v", argv)
				}
			}
		})
	}
}

func TestWindowsBuildRejectsDangerousConfiguredProductBeforeSSH(t *testing.T) {
	for _, name := range []string{"../evil.exe", `foo\\bar.exe`, "..", ".", "/abs.exe", "a//b.exe", "bin/../../x.exe", "c:evil.exe", "a|b.exe", "a*b.exe"} {
		t.Run(name, func(t *testing.T) {
			ex := &fakeExec{}
			b := newWindowsCI(okConfig(), ex.fn)
			req := securityRequest(t, `{"stage":[{"from":"`+name+`","to":"artifact.exe"}]}`)
			if _, err := b.Build(context.Background(), req); !errors.Is(err, ErrBuildFailed) {
				t.Fatalf("configured product %q error = %v, want ErrBuildFailed", name, err)
			}
			if ex.calls != 0 {
				t.Fatalf("configured product %q reached SSH with %d calls", name, ex.calls)
			}
		})
	}
}

func TestWindowsBuildTimeoutDoesNotTaskkillForgedRunPID(t *testing.T) {
	var mu sync.Mutex
	var argvs [][]string
	calls := 0
	fn := func(ctx context.Context, argv []string, stdin io.Reader) ([]byte, []byte, error) {
		mu.Lock()
		calls++
		argvs = append(argvs, append([]string(nil), argv...))
		n := calls
		mu.Unlock()
		switch n {
		case 1:
			return []byte("go1.27.5 windows/amd64"), nil, nil
		case 2:
			<-ctx.Done()
			return nil, nil, exitError{code: -1}
		case 3:
			return []byte("4242\n"), nil, nil
		default:
			return nil, nil, nil
		}
	}
	cfg := okConfig()
	cfg.BuildTimeout = 20 * time.Millisecond
	b := newWindowsCI(cfg, fn)
	_, err := b.Build(context.Background(), securityRequest(t, `{"build":[]}`))
	if !errors.Is(err, ErrBuildInfra) {
		t.Fatalf("timeout error = %v, want ErrBuildInfra", err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, argv := range argvs {
		if strings.Contains(strings.Join(argv, " "), "taskkill /T /F /PID") {
			t.Fatalf("forged run.pid reached taskkill: %v", argv)
		}
	}
}
