package guestassets

import (
	"bytes"
	"io/fs"
	"testing"
)

func TestAllScriptsEmbedded(t *testing.T) {
	names, err := Names()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"assert-fixture.ps1", "assert-native-dll-absent.ps1", "pre-checks.ps1",
		"run-step.ps1", "sls-probe.ps1", "stage-verify.ps1", "step-gui.ps1",
		"step-mutex.ps1", "step-sls.ps1", "watchdog.ps1",
	}
	if len(names) != len(want) {
		t.Fatalf("scripts = %v, want %d entries", names, len(want))
	}
	for i, n := range want {
		if names[i] != n {
			t.Fatalf("scripts[%d] = %s, want %s", i, names[i], n)
		}
	}
	set, err := SHA256Set()
	if err != nil {
		t.Fatal(err)
	}
	for n, sum := range set {
		if len(sum) != 64 {
			t.Fatalf("%s sha = %q", n, sum)
		}
	}
}

func TestBOMContract(t *testing.T) {
	if err := VerifyBOM(); err != nil {
		t.Fatal(err)
	}
}

// step-sls 契约：出站封锁必须由步骤自己证明——封锁后跑探针，探针能连通就 fail-closed，
// 不能把“上传成功与否”押在 exe 的警告计数上（那是与进程退出竞争的偶然产物）。
func TestStepSlsFailsWhenEgressOpen(t *testing.T) {
	b, err := fs.ReadFile(FS(), "step-sls.ps1")
	if err != nil {
		t.Fatal(err)
	}
	for _, must := range []string{"sls-probe.ps1", "sls-probe.json", "exit 3", "HTTPS_PROXY"} {
		if !bytes.Contains(b, []byte(must)) {
			t.Errorf("step-sls.ps1 missing %q", must)
		}
	}
}

// run-step 契约：必须有 AppLog 参数与见证盖戳实现；witness 语义不得只写 out.log。
func TestRunStepAppLogContract(t *testing.T) {
	b, err := fs.ReadFile(FS(), "run-step.ps1")
	if err != nil {
		t.Fatal(err)
	}
	for _, must := range []string{"$AppLog", "WriteAllBytes"} {
		if !bytes.Contains(b, []byte(must)) {
			t.Errorf("run-step.ps1 missing %q", must)
		}
	}
}
