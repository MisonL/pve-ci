package assert

import (
	"errors"
	"testing"
)

// N1（P1）：powershell 断言的传输错误必须以 infra 上浮，绝不按失败断言判 test 红。
func TestPSErrorNotTestFailure(t *testing.T) {
	spec := AssertSpec{Powershell: &PSSpec{Script: "assert-fixture.ps1", ExpectExit: 0}}
	_, err := Run(spec, LogSet{Files: map[string][]byte{
		"ps-error:assert-fixture.ps1": []byte("qga timeout"),
	}}, Witness{})
	if err == nil {
		t.Fatal("ps transport error must surface as error (infra), not failed assertion")
	}
	if errors.Is(err, ErrStaleLog) {
		t.Fatal("ps-error must not be misclassified as stale log")
	}
}
