package auth

// Action is one protected operation.
type Action string

const (
	ActionReadRun        Action = "read_run"
	ActionReadLogs       Action = "read_logs"
	ActionSubmitRun      Action = "submit_run"
	ActionCancelOwn      Action = "cancel_own"
	ActionCancelOther    Action = "cancel_other"
	ActionPublishConfig  Action = "publish_config"
	ActionManageMembers  Action = "manage_members"
	ActionManageTokens   Action = "manage_tokens"
	ActionManageClusters Action = "manage_clusters"
	ActionReadAudit      Action = "read_audit"
	ActionReap           Action = "reap"
	// ActionExtendRetention：no-destroy / keep-on-failure 延长现场保留（spec §12.2 破坏性操作）。
	ActionExtendRetention Action = "extend_retention"
	ActionDestroy         Action = "destroy"
)

var ranks = map[string]int{"viewer": 1, "runner": 2, "maintainer": 3, "admin": 4}

// RoleRank returns the numeric rank of a role (0 for unknown).
func RoleRank(role string) int { return ranks[role] }

var projectAllowed = map[string]map[Action]bool{
	"viewer": {ActionReadRun: true, ActionReadLogs: true},
	"runner": {ActionReadRun: true, ActionReadLogs: true, ActionSubmitRun: true, ActionCancelOwn: true},
	"maintainer": {
		ActionReadRun: true, ActionReadLogs: true, ActionSubmitRun: true, ActionCancelOwn: true,
		ActionCancelOther: true, ActionPublishConfig: true, ActionReadAudit: true,
	},
	"admin": {
		ActionReadRun: true, ActionReadLogs: true, ActionSubmitRun: true, ActionCancelOwn: true,
		ActionCancelOther: true, ActionPublishConfig: true, ActionManageMembers: true,
		ActionManageTokens: true, ActionReadAudit: true, ActionExtendRetention: true,
	},
}

// ProjectAllowed reports whether a project role may perform a.
func ProjectAllowed(projectRole string, a Action) bool {
	return projectAllowed[projectRole][a]
}

// IsOrgRole 报告 role 是否是组织级角色（viewer/runner/admin）。
// 项目级角色（maintainer）不是组织角色：用它的值建账号会得到 org 权限全为 false 的账号。
func IsOrgRole(role string) bool { return isOrgRole(role) }
