package cliexit

import (
	"testing"

	"github.com/MisonL/pve-ci/internal/verdict"
)

func TestCodeTableExhaustive(t *testing.T) {
	cases := []struct {
		status string
		class  string
		want   int
	}{
		{"passed", "", 0},
		{"no_change", "", 5},
		{"failed", "test_failed", 10},
		{"failed", "test_timeout", 10},
		{"failed", "infra_failed", 20},
		{"failed", "infra_timeout", 20},
		{"failed", "cancelled", 20},
		{"failed", "aborted", 20},
	}
	for _, tc := range cases {
		v := verdict.Verdict{Status: tc.status}
		if tc.class != "" {
			v.FailureClass = &tc.class
		}
		if got := Code(v); got != tc.want {
			t.Errorf("status=%s class=%s → %d, want %d", tc.status, tc.class, got, tc.want)
		}
	}
	// 语义类退出码常量不再重复测：22(queue)/30(schema)/40(preflight)/130(SIGINT)/4(逃生舱)
	if QueueRefused != 22 || SchemaInvalid != 30 || PreflightNotReady != 40 || Interrupted != 130 || EscapeHatch != 4 {
		t.Fatal("semantic exit codes drifted from spec")
	}
}

func TestFailureClassExitCodes(t *testing.T) {
	for _, c := range []struct {
		c    string
		code int
	}{
		{verdict.FCBuildFailed, 10}, {verdict.FCTestFailed, 10},
		{verdict.FCBuildInfraFailed, 20}, {verdict.FCInfraFailed, 20},
		{verdict.FCQueueRefused, 22}, {verdict.FCConfigInvalid, 30},
		{verdict.FCInternal, 50},
	} {
		if CodeForClass(c.c) != c.code {
			t.Fatalf("%s → %d, want %d", c.c, CodeForClass(c.c), c.code)
		}
	}
}
