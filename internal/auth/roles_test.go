package auth_test

import (
	"testing"

	"github.com/MisonL/pve-ci/internal/auth"
)

// 项目级角色矩阵：org 范围的动作（reap/destroy/audit 全局）只由组织管理员承担，
// 由 server 侧 isOrgAdmin/effectiveOrgRole 判定，不在项目角色表里重复。
func TestRoleMatrix(t *testing.T) {
	cases := []struct {
		role string
		act  auth.Action
		proj bool
	}{
		{"viewer", auth.ActionReadRun, true},
		{"viewer", auth.ActionSubmitRun, false},
		{"runner", auth.ActionSubmitRun, true},
		{"runner", auth.ActionCancelOther, false},
		{"runner", auth.ActionReap, false},
		{"maintainer", auth.ActionPublishConfig, true},
		// maintainer 是项目运营角色：能发布配置，也要能取消项目内别人的 run。
		{"maintainer", auth.ActionCancelOther, true},
		{"maintainer", auth.ActionManageMembers, false},
		// spec §12.2：maintainer 可看项目内审计（全局视图仍只给 org admin）。
		{"maintainer", auth.ActionReadAudit, true},
		{"admin", auth.ActionManageMembers, true},
		{"admin", auth.ActionReadAudit, true},
	}
	for _, c := range cases {
		if got := auth.ProjectAllowed(c.role, c.act); got != c.proj {
			t.Fatalf("project %s/%s => %v", c.role, c.act, got)
		}
	}
	if auth.RoleRank("maintainer") >= auth.RoleRank("admin") || auth.RoleRank("runner") <= auth.RoleRank("viewer") {
		t.Fatal("rank ordering")
	}
}
