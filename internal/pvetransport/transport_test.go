package pvetransport

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MisonL/pve-ci/internal/config"
	"github.com/MisonL/pve-ci/internal/guestpath"
)

func testConfig() *config.Config {
	cfg := &config.Config{SSHHost: "192.0.2.251", SSHUser: "root", SSHPort: 8164, Node: "pve-node-1",
		IdentityFile: "/etc/pve-ci/id", KnownHosts: "/etc/pve-ci/known_hosts"}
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

func (r *recorder) exec(_ context.Context, name string, argv []string, stdin io.Reader) ([]byte, []byte, error) {
	body := ""
	if stdin != nil {
		b, _ := io.ReadAll(stdin)
		body = string(b)
	}
	r.calls = append(r.calls, captured{name: name, argv: argv, stdin: body})
	if len(r.scripts) == 0 {
		return nil, nil, fmt.Errorf("unscripted exec call %d: %s %v", len(r.calls), name, argv)
	}
	s := r.scripts[0]
	r.scripts = r.scripts[1:]
	return []byte(s.stdout), []byte(s.stderr), s.err
}

// lastVerb 返回一次调用里 ssh destination 之后的裸动词。
func lastVerb(c captured) string { return c.argv[len(c.argv)-1] }

const validUPID = "UPID:pve-node-1:00001234:00005678:65E00000:qmclone:912:root@pam:\n"

const testRunID = "20261213T023000-demoapp-e5f6"

func TestHostVerbProtocol(t *testing.T) {
	var got [][]string
	fn := func(_ context.Context, name string, argv []string, stdin io.Reader) ([]byte, []byte, error) {
		got = append(got, append([]string{name}, argv...))
		return []byte("ok"), nil, nil
	}
	tr := newWithExec(testConfig(), fn)
	bctx := context.Background()
	if _, err := tr.HostVerb(bctx, "qm;rm", nil); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("bare verb: %v", err)
	}
	if _, err := tr.HostVerb(bctx, "qm-clone", strings.NewReader("../x\n")); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("arg escape: %v", err)
	}
	if _, err := tr.HostVerb(bctx, "qm-clone", strings.NewReader("899\n")); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("target 899: %v", err)
	}
	if _, err := tr.HostVerb(bctx, "qm-clone", strings.NewReader("950\n")); err != nil {
		t.Fatalf("950: %v", err)
	}
	argv := got[len(got)-1]
	if argv[len(argv)-1] != "qm-clone" || argv[len(argv)-2] == "--" {
		t.Fatalf("argv=%v", argv)
	}
	for _, want := range []string{"-i", "IdentitiesOnly=yes", "StrictHostKeyChecking=yes", "BatchMode=yes", "ConnectTimeout=10", "ServerAliveInterval=30"} {
		if !contains(argv, want) {
			t.Fatalf("argv %v missing %s", argv, want)
		}
	}
}

func contains(argv []string, want string) bool {
	for _, a := range argv {
		if a == want {
			return true
		}
	}
	return false
}

func TestCloneUsesBareVerbAndTuple(t *testing.T) {
	rec := &recorder{scripts: []script{{stdout: validUPID}}}
	tr := newWithExec(testConfig(), rec.exec)
	desc := "pve-ci run=" + testRunID + " tok=" + strings.Repeat("ab", 32)
	if _, err := tr.QmClone(context.Background(), CloneParams{
		TemplateID: 899, VMID: 912, Name: "ci-" + testRunID, Description: desc,
	}); err != nil {
		t.Fatalf("QmClone: %v", err)
	}
	c := rec.calls[0]
	if got := lastVerb(c); got != "qm-clone" {
		t.Fatalf("verb = %q", got)
	}
	if strings.Contains(strings.Join(c.argv, " "), "912") {
		t.Fatalf("business values must travel on stdin, argv = %v", c.argv)
	}
	if want := "912\nci-" + testRunID + "\n" + desc + "\n"; c.stdin != want {
		t.Errorf("stdin = %q, want %q", c.stdin, want)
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
		t.Fatalf("QmStart sync output: upid=%q err=%v", upid, err)
	}
	if upid, err := tr.QmStop(context.Background(), 912); err != nil || upid != "" {
		t.Fatalf("QmStop sync output: upid=%q err=%v", upid, err)
	}
	if upid, err := tr.QmShutdown(context.Background(), 912, 60, true); err != nil || upid != "" {
		t.Fatalf("QmShutdown empty output: upid=%q err=%v", upid, err)
	}
	if rec.calls[2].stdin != "912\n60\n1\n" {
		t.Errorf("shutdown tuple = %q", rec.calls[2].stdin)
	}
}

// QmSet 按用途拆分：每个选项一个固定动词，键集合不接受自由组合。
func TestQmSetSplitsPerPurpose(t *testing.T) {
	rec := &recorder{scripts: []script{{stdout: ""}, {stdout: ""}, {stdout: ""}}}
	tr := newWithExec(testConfig(), rec.exec)
	prot, tags, digest := 1, "pve-ci", strings.Repeat("a", 40)
	if err := tr.QmSet(context.Background(), SetParams{VMID: 912, Protection: &prot, Tags: &tags, Digest: &digest}); err != nil {
		t.Fatalf("QmSet: %v", err)
	}
	if len(rec.calls) != 3 {
		t.Fatalf("calls = %d, want 3", len(rec.calls))
	}
	want := []struct{ verb, stdin string }{
		{"qm-set-protection", "912\n1\n"},
		{"qm-set-tags", "912\npve-ci\n"},
		{"qm-set-digest", "912\n" + digest + "\n"},
	}
	for i, w := range want {
		if lastVerb(rec.calls[i]) != w.verb || rec.calls[i].stdin != w.stdin {
			t.Errorf("call %d = %q %q, want %q %q", i, lastVerb(rec.calls[i]), rec.calls[i].stdin, w.verb, w.stdin)
		}
	}
}

// R2-PIPE-11：digest 校验与写描述标记必须原子（同一 qm set 调用），
// 否则 check 与 act 之间的窗口里 config 可被改掉。
func TestQmSetDigestAndDescriptionIsOneVerb(t *testing.T) {
	rec := &recorder{scripts: []script{{stdout: ""}}}
	tr := newWithExec(testConfig(), rec.exec)
	digest := strings.Repeat("b", 40)
	desc := "pve-ci run=r1 tok=" + strings.Repeat("c", 64) + " ts=1"
	if err := tr.QmSet(context.Background(), SetParams{VMID: 912, Digest: &digest, Description: &desc}); err != nil {
		t.Fatalf("QmSet: %v", err)
	}
	if len(rec.calls) != 1 {
		t.Fatalf("calls = %d, want 1 (digest+description combined)", len(rec.calls))
	}
	if verb := lastVerb(rec.calls[0]); verb != "qm-set-digest-description" {
		t.Fatalf("verb = %q, want qm-set-digest-description", verb)
	}
	if want := "912\n" + digest + "\n" + desc + "\n"; rec.calls[0].stdin != want {
		t.Fatalf("stdin = %q, want %q", rec.calls[0].stdin, want)
	}
}

func TestGuestExecTuples(t *testing.T) {
	rec := &recorder{scripts: []script{{stdout: `{"pid": 4242}`}, {stdout: `{"pid":7,"exited":1,"exitcode":0,"out-data":"hi"}`}}}
	tr := newWithExec(testConfig(), rec.exec)
	pid, err := tr.GuestExecAsync(context.Background(), 912, []string{"cmd.exe", "/c", "whoami"})
	if err != nil || pid != 4242 {
		t.Fatalf("GuestExecAsync: %d %v", pid, err)
	}
	if got, want := rec.calls[0].stdin, "912\n0\n0\n3\ncmd.exe\n/c\nwhoami\n"; got != want {
		t.Errorf("async tuple = %q, want %q", got, want)
	}
	res, err := tr.GuestExecSync(context.Background(), 912, 60, []string{"ping", "-n", "1", "127.0.0.1"})
	if err != nil || !res.Exited || string(res.OutData) != "hi" {
		t.Fatalf("GuestExecSync: %+v %v", res, err)
	}
	if got, want := rec.calls[1].stdin, "912\n60\n1\n4\nping\n-n\n1\n127.0.0.1\n"; got != want {
		t.Errorf("sync tuple = %q, want %q", got, want)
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
	if lastVerb(rec.calls[0]) != "pvesh-get" {
		t.Errorf("verb = %q", lastVerb(rec.calls[0]))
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
	if rec.calls[0].stdin != "912\n0\n" {
		t.Errorf("plain destroy tuple = %q", rec.calls[0].stdin)
	}
	if _, err := tr.QmDestroy(context.Background(), QmDestroyParams{VMID: 912, SkiplockProof: &TaskSettled{UPID: "UPID:x:1:2:3:qmstop:912:root@pam:", Status: "stopped"}}); err != nil {
		t.Fatalf("destroy skiplock: %v", err)
	}
	if rec.calls[1].stdin != "912\n1\n" {
		t.Errorf("skiplock tuple = %q", rec.calls[1].stdin)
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
	if got := lastVerb(rec.calls[0]); got != "pvesh-get" {
		t.Errorf("verb = %q", got)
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

func TestIsoPutFramedUpload(t *testing.T) {
	dir := t.TempDir()
	isoPath := filepath.Join(dir, "ci-x.iso")
	body := []byte("fake iso bytes")
	if err := os.WriteFile(isoPath, body, 0o600); err != nil {
		t.Fatal(err)
	}
	rec := &recorder{scripts: []script{{stdout: "/srv/pve-data/template/iso/ci-x.iso\n"}}}
	tr := newWithExec(testConfig(), rec.exec)
	if err := tr.IsoPut(context.Background(), isoPath, "hdd:iso/ci-x.iso"); err != nil {
		t.Fatalf("IsoPut: %v", err)
	}
	c := rec.calls[0]
	if lastVerb(c) != "iso-put" {
		t.Fatalf("verb = %q", lastVerb(c))
	}
	params := fmt.Sprintf("hdd:iso/ci-x.iso %d\n", len(body))
	if !strings.HasPrefix(c.stdin, params) || strings.TrimPrefix(c.stdin, params) != string(body) {
		t.Errorf("stdin = %q, want params %q + body", c.stdin, params)
	}
	// volid 必须解析为 ci-*.iso
	if err := tr.IsoPut(context.Background(), isoPath, "hdd:iso/evil.iso"); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("bad volid err = %v", err)
	}
}

func TestQmListParse(t *testing.T) {
	out := "      VMID NAME                 STATUS     MEM(MB)    BOOTDISK(GB) PID\n" +
		"       100 generic-build-host            running    6144              80.00 25123\n" +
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
	if rec.calls[0].stdin != "912\nping\n" {
		t.Errorf("guest cmd tuple = %q", rec.calls[0].stdin)
	}
}

// PVE 的 `qm guest exec` 把 GA 的 exited 布尔值改写成 0/1 数字；两种形态都要能解析。
func TestParseExecResultAcceptsBoolOrNumericExited(t *testing.T) {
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

// 无参数动词必须发空 stdin：wrapper 的 expect_eof 会拒绝任何多余行（含一个空行）。
func TestZeroArgVerbsSendNoStdin(t *testing.T) {
	rec := &recorder{scripts: []script{{stdout: ""}, {stdout: ""}, {stdout: ""}}}
	tr := newWithExec(testConfig(), rec.exec)
	ctx := context.Background()
	if _, err := tr.QmList(ctx); err != nil {
		t.Fatalf("QmList: %v", err)
	}
	if _, err := tr.ThinWater(ctx); err != nil {
		t.Fatalf("ThinWater: %v", err)
	}
	if _, err := tr.Vgs(ctx); err != nil {
		t.Fatalf("Vgs: %v", err)
	}
	for i, c := range rec.calls {
		if c.stdin != "" {
			t.Errorf("call %d (%s) stdin = %q, want empty", i, lastVerb(c), c.stdin)
		}
	}
}

// guest 路径校验与 Win32/PowerShell 语义对齐：尾随 '.'/' ' 段与 '['/']' 通配符一律拒绝。
func TestValidGuestPathRejectsWin32Aliases(t *testing.T) {
	for _, bad := range []string{
		`C:\ci\run-step.ps1.`,
		`C:\ci\foo `,
		`C:\ci\a.\b.log`,
		`C:\ci\app[1].exe`,
		`C:\ci\app].log`,
	} {
		if err := ValidGuestPath(bad); !errors.Is(err, ErrTokenInvalid) {
			t.Errorf("ValidGuestPath(%q) err = %v, want ErrTokenInvalid", bad, err)
		}
	}
	for _, ok := range []string{`C:\ci\logs\r1.log`, `C:\ci\evidence\prechecks.json`} {
		if err := ValidGuestPath(ok); err != nil {
			t.Errorf("ValidGuestPath(%q) rejected: %v", ok, err)
		}
	}
}

// 发给 wrapper 的 guest 路径必须是规范形式（评审第 4 轮：两侧谓词不一致）。
func TestFileReadSendsCanonicalPath(t *testing.T) {
	rec := &recorder{scripts: []script{{stdout: `{"result":{"buffer":"","truncated":false,"bytes-read":0}}`}}}
	tr := newWithExec(testConfig(), rec.exec)
	if _, err := tr.FileRead(context.Background(), 912, `C:/CI/logs/r1.log`, 0, 1024); err != nil {
		t.Fatalf("FileRead: %v", err)
	}
	if !strings.Contains(rec.calls[0].stdin, "\nC:\\ci\\logs\\r1.log\n") {
		t.Fatalf("stdin must carry canonical path: %q", rec.calls[0].stdin)
	}
}

// file-read 的 offset 经 pvesh-get 路径传给宿主，宿主按 RE_OFFSET（最多 15 位）拒掉；
// 控制器必须先同口径拦住，不能放行 16 位 offset 到运行期才被宿主拒。
func TestFileReadOffsetMatchesWrapper(t *testing.T) {
	rec := &recorder{}
	tr := newWithExec(testConfig(), rec.exec)
	if _, err := tr.FileRead(context.Background(), 912, `C:\ci\logs\r1.log`, 1_000_000_000_000_000, 16); !errors.Is(err, ErrTokenInvalid) {
		t.Errorf("16-digit offset err = %v, want ErrTokenInvalid", err)
	}
	if len(rec.calls) != 0 {
		t.Fatalf("out-of-range offset must not reach exec: %v", rec.calls)
	}
	rec2 := &recorder{scripts: []script{{stdout: `{"result":{"buffer":"","truncated":false,"bytes-read":0}}`}}}
	tr2 := newWithExec(testConfig(), rec2.exec)
	if _, err := tr2.FileRead(context.Background(), 912, `C:\ci\logs\r1.log`, 999_999_999_999_999, 16); err != nil {
		t.Errorf("15-digit offset must be accepted: %v", err)
	}
}

// 镜像日志名限定为 ci-log-<id>.jsonl：通配符、空白、分隔符一律拒绝（wrapper 侧同一谓词）。
func TestMirrorPathNameIsStrict(t *testing.T) {
	cfg := testConfig()
	cfg.MirrorRoot = "/mnt/pve/hdd"
	rec := &recorder{}
	tr := newWithExec(cfg, rec.exec)
	for _, bad := range []string{
		"/mnt/pve/hdd/ci-log-*.jsonl",
		"/mnt/pve/hdd/ci-log-a b.jsonl",
		"/mnt/pve/hdd/sub/ci-log-a.jsonl",
		"/mnt/pve/hdd/ci-log-..jsonl",
		"/mnt/pve/hdd/ci-log-a?.jsonl",
		"/other/ci-log-a.jsonl",
	} {
		if err := tr.LogMirrorPut(context.Background(), bad, []byte("x")); !errors.Is(err, ErrTokenInvalid) {
			t.Errorf("LogMirrorPut(%q) err = %v, want ErrTokenInvalid", bad, err)
		}
	}
	for _, ok := range []string{
		"/mnt/pve/hdd/ci-log-20261219T010203-p1-abcd.jsonl",
		"/mnt/pve/hdd/ci-log-probe-1700000000.jsonl",
	} {
		if err := tr.validMirrorPath(ok); err != nil {
			t.Errorf("validMirrorPath(%q) = %v, want nil", ok, err)
		}
	}
}

// 严格 ASCII guest 路径白名单与 argv token 谓词自洽：凡 guestpath 接受的规范路径，
// 作为 qm guest-exec 的单个 argv 元素也必须被 reGuestArg 接受（否则调用方拿到两类错误）。
// 样本从白名单字符全集生成，而不是写死几个路径：白名单以后若放宽，这里会立即暴露分叉。
func TestValidGuestPathImpliesValidGuestArg(t *testing.T) {
	var segs []string
	for _, r := range "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._+-" {
		segs = append(segs, string(r), "a"+string(r)+"b")
	}
	segs = append(segs, "a..b.log", ".hidden", "run-step.ps1", "a-b_c+d", "--", "._")
	checked := 0
	check := func(in string) {
		norm, err := guestpath.Normalize(in)
		if err != nil {
			return
		}
		checked++
		if err := validGuestArg(norm); err != nil {
			t.Errorf("validGuestArg(%q) = %v, want nil (guestpath accepted %q)", norm, err, in)
		}
	}
	check(`C:\ci\`)
	for _, s1 := range segs {
		check(`C:\ci\` + s1)
		for _, s2 := range []string{"x", `logs\ok.log`} {
			check(`C:\ci\` + s1 + `\` + s2)
		}
	}
	if checked < 200 {
		t.Fatalf("too few accepted samples: %d", checked)
	}
}

// mirror 名称谓词与 wrapper 一致：`..` 按子串拒绝（不只是路径段）。
func TestMirrorNameDotDotSubstring(t *testing.T) {
	cfg := testConfig()
	cfg.MirrorRoot = "/mnt/pve/hdd"
	tr := newWithExec(cfg, (&recorder{}).exec)
	for _, bad := range []string{
		"/mnt/pve/hdd/ci-log-a..b.jsonl",
		"/mnt/pve/hdd/ci-log-a..jsonl",
	} {
		if err := tr.validMirrorPath(bad); !errors.Is(err, ErrTokenInvalid) {
			t.Errorf("validMirrorPath(%q) = %v, want ErrTokenInvalid", bad, err)
		}
	}
	if err := tr.validMirrorPath("/mnt/pve/hdd/ci-log-a.b.jsonl"); err != nil {
		t.Errorf("single-dot name rejected: %v", err)
	}
}

// probe-delete 只接受 ci-log-probe-* 名称，且与 mirror 同样拒绝 `..` 子串。
func TestProbePathRequiresProbePrefix(t *testing.T) {
	cfg := testConfig()
	cfg.MirrorRoot = "/mnt/pve/hdd"
	tr := newWithExec(cfg, (&recorder{}).exec)
	if err := tr.validProbePath("/mnt/pve/hdd/ci-log-probe-1700000000.jsonl"); err != nil {
		t.Errorf("validProbePath(good) = %v", err)
	}
	for _, bad := range []string{
		"/mnt/pve/hdd/ci-log-1700000000.jsonl",
		"/mnt/pve/hdd/ci-log-probe-a..b.jsonl",
		"/mnt/pve/hdd/ci-log-probe-*.jsonl",
		"/mnt/pve/hdd/sub/ci-log-probe-1.jsonl",
		"/other/ci-log-probe-1.jsonl",
	} {
		if err := tr.validProbePath(bad); !errors.Is(err, ErrTokenInvalid) {
			t.Errorf("validProbePath(%q) = %v, want ErrTokenInvalid", bad, err)
		}
	}
	if _, err := tr.LogMirrorProbeDelete(context.Background(), "/mnt/pve/hdd/ci-log-1700000000.jsonl"); !errors.Is(err, ErrTokenInvalid) {
		t.Errorf("LogMirrorProbeDelete accepted non-probe name: %v", err)
	}
}

// framed 参数行严格解析：与 wrapper 同样拒绝制表符、前导/尾随空格、连续空格与缺字段。
func TestHostVerbFramedParamsStrict(t *testing.T) {
	rec := &recorder{}
	tr := newWithExec(testConfig(), rec.exec)
	for verb, in := range map[string]string{
		"iso-put":    "hdd:iso/ci-abc.iso\t10\n",
		"mirror-put": "/mnt/pve/hdd/ci-log-a.jsonl\t1\n",
	} {
		if _, err := tr.HostVerb(context.Background(), verb, strings.NewReader(in)); !errors.Is(err, ErrTokenInvalid) {
			t.Errorf("%s tab params err = %v, want ErrTokenInvalid", verb, err)
		}
	}
	for _, tc := range []struct{ verb, in string }{
		{"iso-put", " hdd:iso/ci-abc.iso 10\n"},
		{"iso-put", "hdd:iso/ci-abc.iso 10 \n"},
		{"iso-put", "hdd:iso/ci-abc.iso  10\n"},
		{"iso-put", "hdd:iso/ci-abc.iso\n"},
		{"iso-put", "hdd:iso/ci-abc.iso 10 extra\n"},
		{"mirror-put", "/mnt/pve/hdd/ci-log-a.jsonl 1 extra\n"},
	} {
		if _, err := tr.HostVerb(context.Background(), tc.verb, strings.NewReader(tc.in)); !errors.Is(err, ErrTokenInvalid) {
			t.Errorf("%s %q err = %v, want ErrTokenInvalid", tc.verb, tc.in, err)
		}
	}
	if len(rec.calls) != 0 {
		t.Fatalf("invalid framed params must not reach exec: %v", rec.calls)
	}
}

// framed 参数行的数字必须与 wrapper 的 RE_SIZE/RE_LEN 同语法：只允许规范十进制
// （无符号、无前导零、最多 13 位）。
func TestValidateFramedRejectsSignedAndOversizedNumbers(t *testing.T) {
	rec := &recorder{}
	tr := newWithExec(testConfig(), rec.exec)
	for _, in := range []string{
		"hdd:iso/ci-abc.iso +10\n",
		"hdd:iso/ci-abc.iso -0\n",
		"hdd:iso/ci-abc.iso 010\n",            // 前导零：wrapper 用字符串比对 actual != size，会在写完 10 字节后报 size mismatch
		"hdd:iso/ci-abc.iso 00\n",             //
		"hdd:iso/ci-abc.iso 10000000000000\n", // 14 位：超过 wrapper RE_SIZE 的 13 位
	} {
		if _, err := tr.HostVerb(context.Background(), "iso-put", strings.NewReader(in)); !errors.Is(err, ErrTokenInvalid) {
			t.Errorf("iso-put %q err = %v, want ErrTokenInvalid", in, err)
		}
	}
	if len(rec.calls) != 0 {
		t.Fatalf("bad numbers must not reach exec: %v", rec.calls)
	}
	// 合法边界仍然通过（13 位、0）。
	ok := &recorder{scripts: []script{{}, {}, {}}}
	tr2 := newWithExec(testConfig(), ok.exec)
	if _, err := tr2.HostVerb(context.Background(), "iso-put", strings.NewReader("hdd:iso/ci-abc.iso 0\n")); err != nil {
		t.Errorf("iso-put size 0: %v", err)
	}
	if _, err := tr2.HostVerb(context.Background(), "iso-put", strings.NewReader("hdd:iso/ci-abc.iso 1099511627776\n")); err != nil {
		t.Errorf("iso-put size maxIsoBytes: %v", err)
	}
}

// 镜像路径谓词必须覆盖整个路径（含 MirrorRoot），与 wrapper 的 check_tail 同口径；
// 通用 HostVerb 也不能绕过镜像专用谓词（wrapper 侧仍会拒，但控制器要先 fail closed）。
func TestMirrorPredicatesCoverRootAndHostVerb(t *testing.T) {
	cfg := testConfig()
	cfg.MirrorRoot = "/mnt/ci..mirror"
	tr := newWithExec(cfg, (&recorder{}).exec)
	if err := tr.validMirrorPath("/mnt/ci..mirror/ci-log-a.jsonl"); !errors.Is(err, ErrTokenInvalid) {
		t.Errorf("dot-dot inside MirrorRoot accepted: %v", err)
	}

	cfg2 := testConfig()
	cfg2.MirrorRoot = "/mnt/pve/hdd"
	rec := &recorder{}
	tr2 := newWithExec(cfg2, rec.exec)
	for _, verb := range []string{"mirror-get", "mirror-probe-delete"} {
		for _, p := range []string{"/tmp/other/ci-log-a.jsonl", "/mnt/pve/hdd/../x", "/mnt/pve/hdd/../../etc/passwd"} {
			if _, err := tr2.HostVerb(context.Background(), verb, strings.NewReader(p+"\n")); !errors.Is(err, ErrTokenInvalid) {
				t.Errorf("HostVerb(%s, %q) err = %v, want ErrTokenInvalid", verb, p, err)
			}
		}
	}
	okRec := &recorder{scripts: []script{{}}}
	tr3 := newWithExec(cfg2, okRec.exec)
	if _, err := tr3.HostVerb(context.Background(), "mirror-get", strings.NewReader("/mnt/pve/hdd/ci-log-a.jsonl\n")); err != nil {
		t.Errorf("valid mirror-get rejected: %v", err)
	}
	if len(okRec.calls) != 1 {
		t.Fatalf("valid mirror-get must reach exec once: %v", okRec.calls)
	}
	if len(rec.calls) != 0 {
		t.Fatalf("invalid mirror paths must not reach exec: %v", rec.calls)
	}
}

// framed 载荷的数值上限与行式槽位一致：HostVerb 直连也不能发出超过 ISO 上限的尺寸。
func TestFramedSizeUpperBound(t *testing.T) {
	graf := testConfig()
	graf.MirrorRoot = "/mnt/pve/hdd"
	rec := &recorder{}
	tr := newWithExec(graf, rec.exec)
	// 先证明同形输入在边界内确实放行，再证明把数字 +1 就拒绝：否则路径谓词提前失败
	// 会让超限断言因错误的原因变绿（mirror-put 曾因 testConfig 没设 MirrorRoot 而如此）。
	for _, tc := range []struct{ verb, head, n string }{
		{"iso-put", "hdd:iso/ci-abc.iso ", "1099511627777"},
		{"mirror-put", "/mnt/pve/hdd/ci-log-a.jsonl ", "9999999999999"},
	} {
		in := tc.head + tc.n + "\n"
		if _, err := tr.HostVerb(context.Background(), tc.verb, strings.NewReader(in)); !errors.Is(err, ErrTokenInvalid) {
			t.Errorf("%s size %s err = %v, want ErrTokenInvalid", tc.verb, tc.n, err)
		}
	}
	if len(rec.calls) != 0 {
		t.Fatalf("oversized framed params must not reach exec: %v", rec.calls)
	}
	// 边界内的仍然放行（两种动词各一次，证明上面的拒绝不是路径谓词造成的）。
	ok := &recorder{scripts: []script{{}, {}}}
	tr2 := newWithExec(graf, ok.exec)
	if _, err := tr2.HostVerb(context.Background(), "iso-put", strings.NewReader("hdd:iso/ci-abc.iso 1099511627776\n")); err != nil {
		t.Errorf("max-size iso-put rejected: %v", err)
	}
	if _, err := tr2.HostVerb(context.Background(), "mirror-put", strings.NewReader("/mnt/pve/hdd/ci-log-a.jsonl 1099511627776\n")); err != nil {
		t.Errorf("max-size mirror-put rejected: %v", err)
	}
	if len(ok.calls) != 2 {
		t.Fatalf("max-size framed verbs must reach exec: %v", ok.calls)
	}
}

// 数字槽位必须与 wrapper 的数字语法对齐：wrapper 的 RE_TIMEOUT_3/4、RE_PID、RE_COUNT、
// RE_OFFSET 是纯数字（^[0-9]{n,m}$），check_vmid 是恰好三位 9xx；Go 的 Atoi 却接受
// +5、-0、0950 这类写法，会造成控制器放行、宿主中途拒绝。
func TestNumericSlotsRejectNonDigitForms(t *testing.T) {
	rec := &recorder{}
	tr := newWithExec(testConfig(), rec.exec)
	for _, tc := range []struct{ verb, in string }{
		{"qm-config", "+950\n"},
		{"qm-config", "0950\n"},
		{"qm-status", " 950\n"},
		{"qm-shutdown", "950\n+5\n0\n"},
		{"qm-shutdown", "950\n0600\n0\n"}, // 4 位超过 RE_TIMEOUT_3
		{"qm-guest-exec", "950\n+60\n0\n1\nx\n"},
		{"qm-guest-exec", "950\n60\n0\n+1\nx\n"},
		{"qm-guest-exec-status", "950\n+5\n"},
		// 写动词的 vmid 槽位（slotVmid）同样要按 9xx 形状校验。
		{"qm-start", "+950\n"},
		{"qm-shutdown", "0950\n30\n0\n"},
		{"qm-guest-exec", "+950\n0\n0\n1\nx\n"},
		{"qm-guest-exec-status", "+950\n5\n"},
	} {
		if _, err := tr.HostVerb(context.Background(), tc.verb, strings.NewReader(tc.in)); !errors.Is(err, ErrTokenInvalid) {
			t.Errorf("%s %q err = %v, want ErrTokenInvalid", tc.verb, tc.in, err)
		}
	}
	if len(rec.calls) != 0 {
		t.Fatalf("non-digit forms must not reach exec: %v", rec.calls)
	}
	// 规范形式仍然放行（含模板 VMID 的读动词）。
	ok := &recorder{scripts: []script{{}}}
	tr2 := newWithExec(testConfig(), ok.exec)
	if _, err := tr2.HostVerb(context.Background(), "qm-config", strings.NewReader("899\n")); err != nil {
		t.Errorf("template qm-config rejected: %v", err)
	}
}

// 描述锚点：wrapper 的 qm-set-description 拒绝 ".." 子串、两个描述动词都限 512 字符；
// Go 的 reAnchor 之前允许 ".." 且最长可到 ~800 字符。两侧统一为无 ".."、<=512。
func TestDescriptionAnchorRejectsDotDotAndLong(t *testing.T) {
	if err := ValidDescriptionAnchor("pve-ci run 1..2 x"); err == nil {
		t.Error("anchor with .. accepted")
	}
	long := "pve-ci"
	for i := 0; i < 6; i++ {
		long += " " + strings.Repeat("a", 96)
	}
	if err := ValidDescriptionAnchor(long); err == nil {
		t.Errorf("anchor of %d chars accepted", len(long))
	}
	if err := ValidDescriptionAnchor("pve-ci run 1"); err != nil {
		t.Errorf("valid anchor rejected: %v", err)
	}
}

// volid 名字里出现 ".." 子串时，宿主 iso-delete/sha256 的 check_tail 会拒绝：若控制器
// 还允许创建这种 ISO，就会出现"建得出、删不掉"的残留。两侧都按子串拒绝。
func TestVolidRejectsDotDotSubstring(t *testing.T) {
	if err := validVolid("hdd:iso/ci-a..b.iso"); err == nil {
		t.Error("volid with .. accepted")
	}
	rec := &recorder{}
	tr := newWithExec(testConfig(), rec.exec)
	// scsi volid 必须带 ,media=cdrom 才匹配 reSCSIVolid：不带后缀的用例走不到这条分支。
	for _, in := range []string{
		"950\nhdd:iso/ci-a..b.iso,media=cdrom\n",
		"950\nhdd:iso/ci-a..b.iso\n",
	} {
		if _, err := tr.HostVerb(context.Background(), "qm-set-scsi-iso", strings.NewReader(in)); !errors.Is(err, ErrTokenInvalid) {
			t.Errorf("scsi volid %q err = %v, want ErrTokenInvalid", in, err)
		}
	}
	if len(rec.calls) != 0 {
		t.Fatalf("dot-dot volids must not reach exec: %v", rec.calls)
	}
}

// pvesh 读路径里的 VMID 必须与宿主 check_vmid_read 同界：只放行模板 VMID 或 9xx。
// 控制器放宽成"任意正整数"时，宿主会在中途拒绝（配置类分歧不该留到运行期）。
func TestPveshReadVmidMatchesWrapper(t *testing.T) {
	rec := &recorder{scripts: []script{{}, {}}}
	tr := newWithExec(testConfig(), rec.exec)
	if _, err := tr.PveshGet(context.Background(), PveshPath{Kind: PQemuConfig, VMID: 898}); !errors.Is(err, ErrTokenInvalid) {
		t.Errorf("non-template non-9xx vmid err = %v, want ErrTokenInvalid", err)
	}
	if _, err := tr.PveshGet(context.Background(), PveshPath{Kind: PQemuConfig, VMID: 912}); err != nil {
		t.Errorf("9xx vmid rejected: %v", err)
	}
	if _, err := tr.PveshGet(context.Background(), PveshPath{Kind: PQemuConfig, VMID: 899}); err != nil {
		t.Errorf("template vmid rejected: %v", err)
	}
	if len(rec.calls) != 2 {
		t.Fatalf("only 9xx/template vmid may reach exec: %v", rec.calls)
	}
}

// sha256 只能算 CI 自己的 ISO：宿主 wrapper 的 check_iso_path 只放行
// template/iso 下的 ci-*.iso，镜像根下的日志/探针/别人的 ISO 不该被读。
func TestSha256OnlyAcceptsHostISOPath(t *testing.T) {
	rec := &recorder{scripts: []script{{stdout: "abc  /srv/pve-data/template/iso/ci-x.iso\n"}}}
	tr := newWithExec(testConfig(), rec.exec)
	for _, bad := range []string{
		"/mnt/pve/hdd/ci-log-20261219T010203-p1-abcd.jsonl",
		"/mnt/pve/hdd/template/iso/other.iso",
		"/mnt/pve/hdd/template/iso/ci-x.iso.bak",
		"/etc/passwd",
	} {
		if _, err := tr.Sha256(context.Background(), bad); !errors.Is(err, ErrTokenInvalid) {
			t.Errorf("Sha256(%q) err = %v, want ErrTokenInvalid", bad, err)
		}
	}
	if len(rec.calls) != 0 {
		t.Fatalf("non-ISO paths must not reach exec: %v", rec.calls)
	}
	if _, err := tr.Sha256(context.Background(), "/srv/pve-data/template/iso/ci-x.iso"); err != nil {
		t.Errorf("CI ISO path rejected: %v", err)
	}
}

// 宿主 wrapper 的 check_tail 对整条路径按 ".." 子串拒绝（不止 `..` 段）；控制器的
// slotPath 与 Sha256/ISODelete 必须同口径，否则控制器放行、宿主中途拒绝。
func TestHostPathRejectsDotDotSubstring(t *testing.T) {
	rec := &recorder{}
	tr := newWithExec(testConfig(), rec.exec)
	for _, tc := range []struct{ verb, line string }{
		{"sha256", "/mnt/pve/hdd/ci-log-a..b.jsonl\n"},
		{"iso-delete", "/var/lib/vz/template/iso/ci-a..b.iso\n"},
		{"pvesh-get", "/nodes/pve-node-1/storage/hdd/content..x\n"},
	} {
		if _, err := tr.HostVerb(context.Background(), tc.verb, strings.NewReader(tc.line)); !errors.Is(err, ErrTokenInvalid) {
			t.Errorf("%s %q err = %v, want ErrTokenInvalid", tc.verb, tc.line, err)
		}
	}
	if len(rec.calls) != 0 {
		t.Fatalf("dot-dot substring paths must not reach exec: %v", rec.calls)
	}
}
