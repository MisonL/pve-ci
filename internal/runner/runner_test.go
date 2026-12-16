package runner

import (
	"context"
	"io"
	"testing"

	"github.com/MisonL/pve-ci/internal/ciproj"

	"github.com/MisonL/pve-ci/internal/verdict"
)

func TestRunnerConfigInvalidDoesNotTouchInfra(t *testing.T) {
	r := New(Deps{Emit: io.Discard})
	res, err := r.Run(context.Background(), Request{RunID: "20261216T010203-demo-abcd", CIConfig: []byte(`{"schemaVersion":1}`)})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if res.Verdict.FailureClass == nil || *res.Verdict.FailureClass != verdict.FCConfigInvalid {
		t.Fatalf("class = %v", res.Verdict.FailureClass)
	}
}

// 一期强制 WarmSpare=0：ci.json 里写了也不生效（无 spare 池，冷启动可预测）。
func TestPhase1ForcesNoWarmSpare(t *testing.T) {
	ci := &ciproj.Project{}
	ci.Policy.Reuse.WarmSpare = 3
	applyPhase1Policy(ci)
	if ci.Policy.Reuse.WarmSpare != 0 {
		t.Fatalf("warmSpare = %d, want 0", ci.Policy.Reuse.WarmSpare)
	}
}
