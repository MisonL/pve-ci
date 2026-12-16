package faults

import "testing"

func TestEnabledRequiresBothGates(t *testing.T) {
	t.Setenv("PVE_CI_FAULT_ALLOW", "1")
	t.Setenv("PVE_CI_FAULT", "journal_fail")
	if !Enabled("journal_fail") {
		t.Fatal("both gates set must enable")
	}
	if Enabled("build_unreachable") {
		t.Fatal("other name must stay off")
	}
	t.Setenv("PVE_CI_FAULT_ALLOW", "")
	if Enabled("journal_fail") {
		t.Fatal("missing allow gate must disable")
	}
}
