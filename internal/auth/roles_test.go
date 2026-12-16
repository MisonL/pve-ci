package auth_test

import (
	"testing"

	"github.com/MisonL/pve-ci/internal/auth"
)

func TestRoleMatrix(t *testing.T) {
	cases := []struct {
		role string
		act  auth.Action
		ok   bool
		proj bool
	}{
		{"viewer", auth.ActionReadRun, true, true},
		{"viewer", auth.ActionSubmitRun, false, false},
		{"runner", auth.ActionSubmitRun, true, true},
		{"runner", auth.ActionCancelOther, false, false},
		{"runner", auth.ActionReap, false, false},
		{"maintainer", auth.ActionPublishConfig, false, true},
		{"maintainer", auth.ActionManageMembers, false, false},
		{"admin", auth.ActionManageMembers, true, true},
		{"admin", auth.ActionReadAudit, true, true},
	}
	for _, c := range cases {
		if got := auth.Allowed(c.role, c.act); got != c.ok {
			t.Fatalf("org %s/%s => %v", c.role, c.act, got)
		}
		if got := auth.ProjectAllowed(c.role, c.act); got != c.proj {
			t.Fatalf("project %s/%s => %v", c.role, c.act, got)
		}
	}
	if auth.RoleRank("maintainer") >= auth.RoleRank("admin") || auth.RoleRank("runner") <= auth.RoleRank("viewer") {
		t.Fatal("rank ordering")
	}
}
