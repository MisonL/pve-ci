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
