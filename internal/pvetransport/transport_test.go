package pvetransport

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MisonL/pve-ci/internal/config"
)

func testConfig() *config.Config {
	cfg := &config.Config{SSHHost: "192.0.2.251", SSHUser: "root", SSHPort: 8164, Node: "pve-node-1"}
	cfg.VMID.Template = 899
	cfg.VMID.CIStart = 900
	cfg.VMID.CIEnd = 999
	cfg.Storage.Thin = "local-lvm"
	cfg.Storage.ISO = "hdd"
	return cfg
}

type script struct {
	stdout string
	stderr string
	err    error
}

type captured struct {
	name  string
	argv  []string
	stdin string
}

type recorder struct {
	calls   []captured
	scripts []script
}

func (r *recorder) exec(_ context.Context, name string, argv []string, stdin string) ([]byte, []byte, error) {
	r.calls = append(r.calls, captured{name: name, argv: argv, stdin: stdin})
	if len(r.scripts) == 0 {
		return nil, nil, fmt.Errorf("unscripted exec call %d: %s %v", len(r.calls), name, argv)
	}
	s := r.scripts[0]
	r.scripts = r.scripts[1:]
	return []byte(s.stdout), []byte(s.stderr), s.err
}

const validUPID = "UPID:pve-node-1:00001234:00005678:65E00000:qmclone:912:root@pam:\n"

func golden(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "golden", "ssh-calls", name))
	if err != nil {
		t.Fatalf("read golden %s: %v", name, err)
	}
	return string(b)
}

const testRunID = "20261213T023000-demoapp-e5f6"

func TestSSHCallShapeUsesStdinOnly(t *testing.T) {
	rec := &recorder{scripts: []script{{stdout: validUPID}}}
	tr := newWithExec(testConfig(), rec.exec)
	desc := "pve-ci run=" + testRunID + " tok=" + strings.Repeat("ab", 32)
	if _, err := tr.QmClone(context.Background(), CloneParams{
		TemplateID: 899, VMID: 912, Name: "ci-" + testRunID, Description: desc,
	}); err != nil {
		t.Fatalf("QmClone: %v", err)
	}
	if len(rec.calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(rec.calls))
	}
	c := rec.calls[0]
	if want := golden(t, "clone.txt"); c.stdin == "" || strings.TrimSpace(c.argv[len(c.argv)-1]) != want {
		t.Errorf("remote command = %q, want golden %q", strings.TrimSpace(c.argv[len(c.argv)-1]), want)
	}
	remote := c.argv[len(c.argv)-1]
	if strings.Contains(remote, "912") || strings.Contains(remote, testRunID) {
		t.Errorf("remote command must not contain business values, got %q", remote)
	}
	if wantStdin := "899\n912\nci-" + testRunID + "\n" + desc + "\n"; c.stdin != wantStdin {
		t.Errorf("stdin = %q, want %q", c.stdin, wantStdin)
	}
}

// PVE 9 的 qm clone 会在前台跑完任务、只打印任务日志、不给 UPID；退出码 0 即克隆完成。
func TestCloneToleratesSynchronousOutput(t *testing.T) {
	syncOut := "creating a clone of VM 899 with ID 912\n" +
		"create linked clone of drive efidisk0 (local-lvm:base-899-disk-4)\n" +
		"transferred 4.0 MiB of 4.0 MiB (100.00%)\n"
	rec := &recorder{scripts: []script{{stdout: syncOut}}}
	tr := newWithExec(testConfig(), rec.exec)
	upid, err := tr.QmClone(context.Background(), CloneParams{TemplateID: 899, VMID: 912, Name: "ci-x", Description: "pve-ci run=" + testRunID})
	if err != nil {
		t.Fatalf("synchronous clone (no UPID) must not fail: %v", err)
	}
	if upid != "" {
		t.Fatalf("upid = %q, want empty for a finished synchronous clone", upid)
	}
}

// PVE 9 对 qm start/stop 也可能只打印设备侧提示（如 swtpm）而不给 UPID；退出码 0 即完成。
func TestStartStopTolerateMissingUPID(t *testing.T) {
	rec := &recorder{scripts: []script{
		{stdout: "swtpm_setup: Not overwriting existing state file.\n"},
		{stdout: "swtpm_setup: Not overwriting existing state file.\n"},
		{stdout: ""},
	}}
	tr := newWithExec(testConfig(), rec.exec)
	if upid, err := tr.QmStart(context.Background(), 912); err != nil || upid != "" {
		t.Fatalf("QmStart sync output: upid=%q err=%v, want empty upid and nil error", upid, err)
	}
	if upid, err := tr.QmStop(context.Background(), 912); err != nil || upid != "" {
		t.Fatalf("QmStop sync output: upid=%q err=%v, want empty upid and nil error", upid, err)
	}
	if upid, err := tr.QmShutdown(context.Background(), 912, 60, true); err != nil || upid != "" {
		t.Fatalf("QmShutdown empty output: upid=%q err=%v, want empty upid and nil error", upid, err)
	}
}

func TestCloneParamsHaveNoTags(t *testing.T) {
	rec := &recorder{scripts: []script{{stdout: validUPID}, {stdout: ""}}}
	tr := newWithExec(testConfig(), rec.exec)
	if _, err := tr.QmClone(context.Background(), CloneParams{TemplateID: 899, VMID: 912, Name: "ci-x", Description: "pve-ci run=" + testRunID}); err != nil {
		t.Fatalf("QmClone: %v", err)
	}
	if remote := rec.calls[0].argv[len(rec.calls[0].argv)-1]; strings.Contains(remote, "--tags") {
		t.Errorf("clone must not carry --tags (qm clone rejects it), got %q", remote)
	}
	prot, tags := 1, "pve-ci"
	if err := tr.QmSet(context.Background(), SetParams{VMID: 912, Protection: &prot, Tags: &tags}); err != nil {
		t.Fatalf("QmSet: %v", err)
	}
	if got := strings.TrimSpace(rec.calls[1].argv[len(rec.calls[1].argv)-1]); got != golden(t, "set-protection-tags.txt") {
		t.Errorf("QmSet remote = %q, want golden", got)
	}
	if rec.calls[1].stdin != "912\n1\npve-ci\n" {
		t.Errorf("QmSet stdin = %q", rec.calls[1].stdin)
	}
}

func TestExecAsyncRejectsTimeout(t *testing.T) {
	rec := &recorder{scripts: []script{{stdout: `{"pid": 4242}`}}}
	tr := newWithExec(testConfig(), rec.exec)
	pid, err := tr.GuestExecAsync(context.Background(), 912, []string{"cmd.exe", "/c", "whoami"})
	if err != nil {
		t.Fatalf("GuestExecAsync: %v", err)
	}
	if pid != 4242 {
		t.Errorf("pid = %d, want 4242", pid)
	}
	remote := rec.calls[0].argv[len(rec.calls[0].argv)-1]
	if strings.Contains(remote, "--timeout") {
		t.Errorf("async template must not carry --timeout (qm.pm raises), got %q", remote)
	}
	if !strings.Contains(remote, "--synchronous 0") {
		t.Errorf("async template must pin --synchronous 0, got %q", remote)
	}
	// argv 长度=3 的 golden 形态校验（V0=vmid，argv 从 V1 起）
	if !strings.Contains(remote, `"$V1" "$V2" "$V3"`) {
		t.Errorf("argv placeholders missing, got %q", remote)
	}
}

func TestFileReadDecodeZero(t *testing.T) {
	seg1 := []byte{0xff, 'h', 0xc3, 0xa9, '-', 0xfe, 0x80, 0x01}
	seg2 := []byte("tail\x00end")
	resp := func(b []byte, truncated bool, n int64) script {
		j, _ := json.Marshal(map[string]any{"result": map[string]any{
			"buffer": base64.StdEncoding.EncodeToString(b), "truncated": truncated, "bytes-read": n,
		}})
		return script{stdout: string(j)}
	}
	rec := &recorder{scripts: []script{resp(seg1, true, int64(len(seg1))), resp(seg2, false, int64(len(seg2)))}}
	tr := newWithExec(testConfig(), rec.exec)
	data, err := tr.FileReadAll(context.Background(), 912, `C:\ci\logs\r1.log`)
	if err != nil {
		t.Fatalf("FileReadAll: %v", err)
	}
	if want := append(append([]byte{}, seg1...), seg2...); string(data) != string(want) {
		t.Errorf("data = %x, want %x", data, want)
	}
	if got := strings.TrimSpace(rec.calls[0].argv[len(rec.calls[0].argv)-1]); got != golden(t, "file-read.txt") {
		t.Errorf("file-read remote = %q, want golden", got)
	}
	// 分页推进：第二段 offset 必须 = 首段 bytes-read
	if rec.calls[1].stdin != "/nodes/pve-node-1/qemu/912/agent/file-read\nC:\\ci\\logs\\r1.log\n1048576\n8\n" {
		t.Errorf("second call stdin = %q (offset must advance by bytes-read)", rec.calls[1].stdin)
	}
	if !strings.Contains(rec.calls[0].stdin, "1048576") {
		t.Errorf("count must be capped at 1MiB, stdin = %q", rec.calls[0].stdin)
	}
}

func TestVMIDRangeGate(t *testing.T) {
	rec := &recorder{}
	tr := newWithExec(testConfig(), rec.exec)
	for _, vmid := range []int{100, 899, 1000} {
		if _, err := tr.QmDestroy(context.Background(), QmDestroyParams{VMID: vmid}); !errors.Is(err, ErrForbiddenTarget) {
			t.Errorf("QmDestroy(%d) err = %v, want ErrForbiddenTarget", vmid, err)
		}
	}
	if len(rec.calls) != 0 {
		t.Fatalf("forbidden targets must not reach exec, got %d calls", len(rec.calls))
	}
}

func TestDestroySkiplockNeedsProof(t *testing.T) {
	rec := &recorder{scripts: []script{{stdout: validUPID}, {stdout: validUPID}}}
	tr := newWithExec(testConfig(), rec.exec)
	if _, err := tr.QmDestroy(context.Background(), QmDestroyParams{VMID: 912}); err != nil {
		t.Fatalf("destroy: %v", err)
	}
	if got := strings.TrimSpace(rec.calls[0].argv[len(rec.calls[0].argv)-1]); got != golden(t, "destroy.txt") {
		t.Errorf("destroy remote = %q, want golden", got)
	}
	if _, err := tr.QmDestroy(context.Background(), QmDestroyParams{VMID: 912, SkiplockProof: &TaskSettled{UPID: "UPID:x:1:2:3:qmstop:912:root@pam:", Status: "stopped"}}); err != nil {
		t.Fatalf("destroy skiplock: %v", err)
	}
	if got, want := strings.TrimSpace(rec.calls[1].argv[len(rec.calls[1].argv)-1]), golden(t, "destroy-skiplock.txt"); got != want {
		t.Errorf("destroy skiplock remote = %q, want golden", got)
	}
}

func TestInjectCorpusRejected(t *testing.T) {
	corpus := []string{
		"a;reboot;", `..\`, `"quoted"`, "'single'", "line\nbreak", "9;DROP",
		"/etc/passwd", `C:\..\Windows`, "`tick`", "$(id)", "a b", "*", ">x", "a|b", "a&b",
	}
	validators := map[string]func(string) error{
		"ValidRunID":             ValidRunID,
		"ValidStepID":            ValidStepID,
		"ValidGuestPath":         ValidGuestPath,
		"ValidDescriptionAnchor": ValidDescriptionAnchor,
		"validStorageName":       validStorageName,
		"validUPID":              validUPIDToken,
	}
	for name, fn := range validators {
		for _, bad := range corpus {
			if err := fn(bad); !errors.Is(err, ErrTokenInvalid) {
				t.Errorf("%s(%q) err = %v, want ErrTokenInvalid", name, bad, err)
			}
		}
	}
	// validGuestArg 走 argv 通道（无 shell 参与），只需拒绝 shell 元字符；
	// `..\`、`/etc/passwd`、`C:\..\Windows` 这类路径语义由 ValidGuestPath 管辖。
	for _, bad := range []string{"a;reboot;", `"q"`, "'s'", "line\nbreak", "a b", "*", ">x", "a|b", "a&b", "`t`", "$(id)"} {
		if err := validGuestArg(bad); !errors.Is(err, ErrTokenInvalid) {
			t.Errorf("validGuestArg(%q) err = %v, want ErrTokenInvalid", bad, err)
		}
	}
	if err := ValidRunID(testRunID); err != nil {
		t.Errorf("valid runID rejected: %v", err)
	}
	if err := ValidGuestPath(`C:\ci\logs\r1.log`); err != nil {
		t.Errorf("valid guest path rejected: %v", err)
	}
	if err := ValidDescriptionAnchor("pve-ci run=" + testRunID + " tok=" + strings.Repeat("ab", 32)); err != nil {
		t.Errorf("valid anchor rejected: %v", err)
	}
	rec := &recorder{}
	tr := newWithExec(testConfig(), rec.exec)
	if _, err := tr.QmClone(context.Background(), CloneParams{TemplateID: 899, VMID: 912, Name: "ci-" + testRunID, Description: "bad desc $(id)"}); !errors.Is(err, ErrTokenInvalid) {
		t.Errorf("clone with bad description err = %v", err)
	}
	if len(rec.calls) != 0 {
		t.Fatalf("invalid tokens must not reach exec")
	}
}

func TestPveshPathEnumGates(t *testing.T) {
	rec := &recorder{scripts: []script{{stdout: `{}`}}}
	tr := newWithExec(testConfig(), rec.exec)
	if _, err := tr.PveshGet(context.Background(), PveshPath{Kind: PStorageContent, Storage: "bad;name"}); !errors.Is(err, ErrTokenInvalid) {
		t.Errorf("bad storage slot err = %v", err)
	}
	if len(rec.calls) != 0 {
		t.Fatal("bad slot must not reach exec")
	}
	if _, err := tr.PveshGet(context.Background(), PveshPath{Kind: PStorageContent, Storage: "local-lvm"}); err != nil {
		t.Fatalf("good storage: %v", err)
	}
	if got := rec.calls[0].stdin; got != "/nodes/pve-node-1/storage/local-lvm/content\n" {
		t.Errorf("pvesh path stdin = %q", got)
	}
}

func TestPveshConfigPathCarriesDigest(t *testing.T) {
	rec := &recorder{scripts: []script{{stdout: `{"digest":"abc"}`}}}
	tr := newWithExec(testConfig(), rec.exec)
	if _, err := tr.PveshGet(context.Background(), PveshPath{Kind: PQemuConfig, VMID: 912}); err != nil {
		t.Fatalf("config: %v", err)
	}
	if got := rec.calls[0].stdin; got != "/nodes/pve-node-1/qemu/912/config\n" {
		t.Errorf("pvesh path stdin = %q", got)
	}
	if _, err := tr.PveshGet(context.Background(), PveshPath{Kind: PQemuConfig, VMID: 0}); !errors.Is(err, ErrTokenInvalid) {
		t.Errorf("bad vmid err = %v", err)
	}
	if len(rec.calls) != 1 {
		t.Fatalf("bad vmid must not reach exec, calls = %d", len(rec.calls))
	}
}

func TestFileReadGuestPathGate(t *testing.T) {
	rec := &recorder{}
	tr := newWithExec(testConfig(), rec.exec)
	if _, err := tr.FileRead(context.Background(), 912, `C:\Windows\System32\config\SAM`, 0, 1024); !errors.Is(err, ErrTokenInvalid) {
		t.Errorf("path outside C:\\ci\\ err = %v", err)
	}
	if len(rec.calls) != 0 {
		t.Fatal("invalid guest path must not reach exec")
	}
}

func TestScpUploadGolden(t *testing.T) {
	rec := &recorder{scripts: []script{{stdout: "/mnt/pve-data/template/iso/ci-x.iso\n"}, {stdout: ""}}}
	tr := newWithExec(testConfig(), rec.exec)
	if err := tr.ScpUpload(context.Background(), "/tmp/ci-x.iso", "hdd:iso/ci-x.iso"); err != nil {
		t.Fatalf("ScpUpload: %v", err)
	}
	if len(rec.calls) != 2 {
		t.Fatalf("calls = %d, want 2 (resolve + scp)", len(rec.calls))
	}
	scp := rec.calls[1]
	wantArgv := []string{"-O", "-P", "8164", "--", "/tmp/ci-x.iso", "root@192.0.2.251:/mnt/pve-data/template/iso/ci-x.iso"}
	if strings.Join(scp.argv, "\x00") != strings.Join(wantArgv, "\x00") {
		t.Errorf("scp argv = %v, want %v", scp.argv, wantArgv)
	}
	// 解析结果不在 /template/iso 时拒绝
	rec2 := &recorder{scripts: []script{{stdout: "/etc/passwd\n"}}}
	tr2 := newWithExec(testConfig(), rec2.exec)
	if err := tr2.ScpUpload(context.Background(), "/tmp/ci-x.iso", "hdd:iso/ci-x.iso"); err == nil {
		t.Fatal("expected error for resolved path outside /template/iso")
	}
	if len(rec2.calls) != 1 {
		t.Fatal("scp must not run after failed path validation")
	}
}

func TestQmListParse(t *testing.T) {
	out := "      VMID NAME                 STATUS     MEM(MB)    BOOTDISK(GB) PID\n" +
		"       100 windows-build-host            running    6144              80.00 25123\n" +
		"       912 ci-20261213T023000-demoapp-e5f6 running 6144      64.00 0\n"
	rec := &recorder{scripts: []script{{stdout: out}}}
	tr := newWithExec(testConfig(), rec.exec)
	rows, err := tr.QmList(context.Background())
	if err != nil {
		t.Fatalf("QmList: %v", err)
	}
	if len(rows) != 2 || rows[0].VMID != 100 || rows[1].VMID != 912 || rows[1].Status != "running" {
		t.Errorf("rows = %+v", rows)
	}
}

func TestGuestCmdEnum(t *testing.T) {
	rec := &recorder{scripts: []script{{stdout: "{}"}}}
	tr := newWithExec(testConfig(), rec.exec)
	if _, err := tr.GuestCmd(context.Background(), 912, "shell"); !errors.Is(err, ErrTokenInvalid) {
		t.Errorf("bad guest cmd err = %v", err)
	}
	if _, err := tr.GuestCmd(context.Background(), 912, "ping"); err != nil {
		t.Fatalf("ping: %v", err)
	}
}

// PVE 的 `qm guest exec` 把 GA 的 exited 布尔值改写成 0/1 数字；两种形态都要能解析。
func TestParseExecResultAcceptsBoolOrNumericExited(t *testing.T) {
	// qm guest exec 的输出是纯文本；"aGk=" 这种看起来像 base64 的内容也不能被再解码
	numeric := []byte(`{"exitcode":0,"exited":1,"out-data":"hi\r\naGk=","err-data":""}`)
	res, err := parseExecResult(numeric)
	if err != nil {
		t.Fatalf("numeric exited: %v", err)
	}
	if !res.Exited || res.ExitCode != 0 || string(res.OutData) != "hi\r\naGk=" {
		t.Fatalf("numeric exited parsed wrong: %+v", res)
	}
	boolean := []byte(`{"pid":7,"exited":true,"out-data":"hi"}`)
	res, err = parseExecResult(boolean)
	if err != nil {
		t.Fatalf("boolean exited: %v", err)
	}
	if !res.Exited || res.Pid != 7 {
		t.Fatalf("boolean exited parsed wrong: %+v", res)
	}
	stillRunning := []byte(`{"pid":9,"exited":0}`)
	res, err = parseExecResult(stillRunning)
	if err != nil {
		t.Fatalf("exited=0: %v", err)
	}
	if res.Exited {
		t.Fatal("exited=0 must mean still running")
	}
}

// PVE 的 agent/file-read 返回 {"bytes-read":N,"content":"<base64>"}；不是 GA 的 buffer 字段。
func TestFileReadParsesContentField(t *testing.T) {
	rec := &recorder{scripts: []script{{stdout: `{"bytes-read":4,"content":"aGkK"}`}}}
	tr := newWithExec(testConfig(), rec.exec)
	res, err := tr.FileRead(context.Background(), 912, `C:\ci\x.json`, 0, 1024)
	if err != nil {
		t.Fatalf("FileRead: %v", err)
	}
	if string(res.Data) != "hi\n" {
		t.Fatalf("data = %q, want content decoded from the content field", res.Data)
	}
	if res.BytesRead != 4 {
		t.Fatalf("bytes-read = %d", res.BytesRead)
	}
}
