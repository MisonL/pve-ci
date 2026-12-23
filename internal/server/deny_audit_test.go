package server

import (
	"context"
	"github.com/MisonL/pve-ci/internal/store"
	"net/http"
	"testing"
)

// SRV-P2-2：spec §25.4 要求拒绝类事件可追责，但这个服务里有二十多处 403 直接 writeErr，
// 不写审计。结果是「谁在探测自己无权访问的接口」在 audit_log 里完全看不见 —— 而看得见的那
// 几处（add_member、publish_config）证明这本就是设计意图，只是漏了。
//
// 本例把每个拒绝点当作契约来钉：状态码、以及同一次调用必须留下一条 denied 审计行。
func TestPermissionDenialsAreAudited(t *testing.T) {
	fx := newServerFx(t)
	ctx := context.Background()
	tok, csrf := fx.login("runner", "pw-runner1")
	fx.seedRun("p1", "r-deny-audit", "running")

	cases := []struct {
		method, path, action string
		csrf                 bool
		status               int // 0 = 403
	}{
		{"POST", "/v1/projects", "create_project", true, 0},
		{"DELETE", "/v1/projects/p1", "delete_project", true, 0},
		{"GET", "/v1/projects/p1/members", "list_members", false, 0},
		{"POST", "/v1/projects/p1/members", "add_member", true, 0},
		{"DELETE", "/v1/projects/p1/members/u_admin", "remove_member", true, 0},
		{"POST", "/v1/projects/p1/tokens", "create_token", true, 0},
		{"GET", "/v1/projects/p1/tokens", "list_tokens", false, 0},
		{"DELETE", "/v1/projects/p1/tokens/t_missing", "revoke_token", true, 0},
		{"POST", "/v1/admin/clusters", "add_cluster", true, 0},
		{"GET", "/v1/admin/tokens", "list_tokens", false, 0},
		{"POST", "/v1/admin/reap", "reap", true, 0},
		// /v1/capacity 不在这里：spec §12.2 把容量列为所有项目角色可读，跨项目部分由
		// 处理器按可读项目过滤（见 TestCapacityScopedToVisibleProjects），不再是拒绝点。
		{"GET", "/v1/audit", "list_audit", false, 0},
		{"GET", "/v1/audit?project=p1", "list_audit", false, 0},
		{"POST", "/v1/admin/users", "create_user", true, 0},
		{"POST", "/v1/admin/users/u_admin/disable", "disable_user", true, 0},
		{"POST", "/v1/admin/users/u_admin/password", "change_password", true, 0},
		{"GET", "/v1/clusters", "list_clusters", false, 0},
		// run 作用域的路径不返回 403：无权看到的 run 一律伪装成 404（防枚举），
		// 留痕在 runOrErr 的 read_run denied 上，这里按真实契约断言。
		{"GET", "/v1/runs/r-deny-audit/logs/pre-checks", "read_run", false, http.StatusNotFound},
		{"POST", "/v1/runs/r-deny-audit/cancel", "read_run", true, http.StatusNotFound},
	}
	seen := map[string]int{}
	rowsBefore, err := fx.st.ListAudit(ctx, 500)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		rr := fx.doWithCSRF(c.method, c.path, tok, boolCSRF(c.csrf, csrf), "", `{"userId":"u_admin","role":"admin","name":"x","password":"pw-long-enough","node":"n1","id":"c9","tid":"t_missing"}`)
		want := c.status
		if want == 0 {
			want = http.StatusForbidden
		}
		if rr.Code != want {
			t.Errorf("%s %s: status = %d, want %d", c.method, c.path, rr.Code, want)
			continue
		}
		seen[c.action]++
	}
	rowsAfter, err := fx.st.ListAudit(ctx, 1000)
	if err != nil {
		t.Fatal(err)
	}
	// ListAudit 是 ORDER BY id DESC：不能按位置切片，只按 action 计数取差值。
	denied := func(rows []store.AuditRow) map[string]int {
		m := map[string]int{}
		for _, row := range rows {
			if row.Result == "denied" {
				m[row.Action]++
			}
		}
		return m
	}
	before, after := denied(rowsBefore), denied(rowsAfter)
	for action, want := range seen {
		if got := after[action] - before[action]; got < want {
			t.Errorf("action %q: %d new denied audit rows, want at least %d", action, got, want)
		}
	}
}

func boolCSRF(need bool, csrf string) string {
	if need {
		return csrf
	}
	return ""
}
