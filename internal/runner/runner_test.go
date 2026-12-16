package runner

import (
	"context"
	"io"
	"testing"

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
