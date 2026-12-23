package server

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// 64 位 hex 的 tarSha/configSha：与线上一致（sha256 摘要），也是 §25.2 要求的形状。
const (
	shaA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	shaB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// R3-1：runOrErr 是 getRun/events/logs/artifacts/cancel 的共同入口，存储故障不能写成
// 「run 不存在」——那会让客户端以为账本丢了，运维也失去后端故障信号。
func TestRunGetStoreFaultIs500(t *testing.T) {
	t.Setenv("PVE_CI_FAULT_ALLOW", "1")
	fx := newServerFx(t)
	r := fx.seedRun("p1", "20261223T010101-p1-r3get", "running")
	// 建完 run 再上钩子：CreateRun 内部也要读 runs 行，全局钩子会让夹具自己先失败。
	t.Setenv("PVE_CI_FAULT", "run_get_fail")
	if rec := fx.do("GET", "/v1/runs/"+r.ID, "", fx.adminPAT(), "", ""); rec.Code != http.StatusInternalServerError {
		t.Fatalf("GetRun store fault: %d %s, want 500", rec.Code, rec.Body.String())
	}
	// 「确实不存在」仍然是 404，两件事不能混。
	t.Setenv("PVE_CI_FAULT", "")
	if rec := fx.do("GET", "/v1/runs/20261223T010101-p1-ghost", "", fx.adminPAT(), "", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("missing run: %d, want 404", rec.Code)
	}
}

// R3-2：提交入口按 §25.2 校验摘要形状，坏输入不该走到存储层再回一个
// 「unknown_snapshot_or_config」（那会让人以为快照没传上去，其实是字段拼错）。
func TestSubmitRejectsMalformedSHAs(t *testing.T) {
	fx := newServerFx(t)
	rec := fx.do("POST", "/v1/runs", "", fx.adminPAT(), "k-bad-tar",
		`{"project":"p1","tarSha":"not-a-sha","configSha":"`+shaA+`"}`)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), `"code":"bad_snapshot_ref"`) {
		t.Fatalf("malformed tarSha: %d %s, want 422 bad_snapshot_ref", rec.Code, rec.Body.String())
	}
	rec = fx.do("POST", "/v1/runs", "", fx.adminPAT(), "k-bad-cfg",
		`{"project":"p1","tarSha":"`+shaA+`","configSha":"cfg1-short"}`)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), `"code":"bad_snapshot_ref"`) {
		t.Fatalf("malformed configSha: %d %s, want 422 bad_snapshot_ref", rec.Code, rec.Body.String())
	}
	// 形状对但没登记过：仍然是「找不到对象」。
	rec = fx.do("POST", "/v1/runs", "", fx.adminPAT(), "k-ghost-sha",
		`{"project":"p1","tarSha":"`+shaB+`","configSha":"`+shaA+`"}`)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "unknown_snapshot_or_config") {
		t.Fatalf("well-formed but unknown refs: %d %s, want 422 unknown_snapshot_or_config", rec.Code, rec.Body.String())
	}
}

// R3-3：审计写失败的日志也必须过脱敏——target 可能是攻击者可控字段（submitRun 的
// tarSha 就来自请求体），把原文直接写进 server.log 等于开了一个绕过脱敏的出口。
func TestAuditFailureLogIsRedacted(t *testing.T) {
	t.Setenv("PVE_CI_FAULT_ALLOW", "1")
	t.Setenv("PVE_CI_FAULT", "audit_fail")
	fx := newServerFx(t)
	secret := "PVEAPIToken=root@pam!ci=9f8e7d6c-5b4a-3210-fedc-ba9876543210"
	if err := fx.s.audit(context.Background(), fx.adminID, "submit_run", secret, "denied", nil); err == nil {
		t.Fatal("audit_fail must produce an error")
	}
	logged := fx.logBuf.String()
	if !strings.Contains(logged, "audit write failed") {
		t.Fatalf("audit failure not logged: %q", logged)
	}
	if strings.Contains(logged, "9f8e7d6c-5b4a-3210-fedc-ba9876543210") {
		t.Fatalf("audit failure log leaked raw target: %q", logged)
	}
}

// R3-4：spec §12.2 把「no-destroy 延长保留」列为要求 project admin 的破坏性操作。
// runner 若能随意带这面旗，就能反复把失败现场钉在 900-999 池上。
func TestNoDestroyFlagsRequireProjectAdmin(t *testing.T) {
	fx := newServerFx(t)
	runner := fx.patFor("p1", "runner")
	for _, body := range []string{
		`{"project":"p1","tarSha":"` + shaA + `","configSha":"` + shaA + `","flags":{"noDestroy":true}}`,
		`{"project":"p1","tarSha":"` + shaA + `","configSha":"` + shaA + `","flags":{"keepOnFailure":true}}`,
	} {
		rec := fx.do("POST", "/v1/runs", "", runner, "k-flag-gate-"+body[len(body)-16:], body)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("runner with retention flag: %d %s, want 403", rec.Code, rec.Body.String())
		}
	}
	// 同一个 runner 不带旗标时照常提交（走到「快照找不到」而不是被拒）。
	rec := fx.do("POST", "/v1/runs", "", runner, "k-flag-clean",
		`{"project":"p1","tarSha":"`+shaA+`","configSha":"`+shaA+`"}`)
	if rec.Code == http.StatusForbidden {
		t.Fatalf("runner without retention flags must not be denied: %s", rec.Body.String())
	}
	// admin 可以：应当越过授权关，落到对象查找。
	rec = fx.do("POST", "/v1/runs", "", fx.adminPAT(), "k-flag-admin",
		`{"project":"p1","tarSha":"`+shaA+`","configSha":"`+shaA+`","flags":{"noDestroy":true}}`)
	if rec.Code == http.StatusForbidden {
		t.Fatalf("admin retention flag denied: %s", rec.Body.String())
	}
	// 拒绝必须留痕（spec §25.4）。
	rows, err := fx.st.ListAuditForProject(context.Background(), "p1", 20)
	if err != nil {
		t.Fatal(err)
	}
	var audited bool
	for _, row := range rows {
		if row.Action == "submit_run" && row.Result == "denied" {
			audited = true
		}
	}
	if !audited {
		t.Fatal("retention-flag denial must be audited")
	}
}

// R3-5：吊销一枚已吊销的令牌是 no-op（对齐 §20.1「取消终态：200 no-op」的口径），
// 不能与「令牌不存在」混成 404——脚本化清理会把幂等重跑当成失败。
func TestRevokeAlreadyRevokedTokenIsNoop(t *testing.T) {
	fx := newServerFx(t)
	ctx := context.Background()
	fx.patFor("p1", "viewer")
	toks, err := fx.st.ListTokens(ctx, "p1")
	if err != nil {
		t.Fatal(err)
	}
	var tid string
	for _, tk := range toks {
		if tk.Role == "viewer" {
			tid = tk.ID
		}
	}
	if tid == "" {
		t.Fatal("viewer token not found")
	}
	if rec := fx.do("DELETE", "/v1/projects/p1/tokens/"+tid, "", fx.adminPAT(), "", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("first revoke: %d %s, want 204", rec.Code, rec.Body.String())
	}
	if rec := fx.do("DELETE", "/v1/projects/p1/tokens/"+tid, "", fx.adminPAT(), "", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("repeat revoke must be a no-op: %d %s, want 204", rec.Code, rec.Body.String())
	}
	// 真的不存在的那枚仍然是 404。
	if rec := fx.do("DELETE", "/v1/projects/p1/tokens/t_nosuch", "", fx.adminPAT(), "", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown token: %d, want 404", rec.Code)
	}
}

// R3-6：用 PAT（bearer）调 logout 没有任何会话可吊销，回 204 会让调用方以为凭据已失效。
func TestLogoutWithBearerOnlyIsRejected(t *testing.T) {
	fx := newServerFx(t)
	rec := fx.do("POST", "/v1/logout", "", fx.adminPAT(), "", "")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"code":"no_session"`) {
		t.Fatalf("logout with PAT only: %d %s, want 400 no_session", rec.Code, rec.Body.String())
	}
	// cookie 会话照常登出。
	tok, csrf := fx.login("admin", "pw-admin-1")
	if rec := fx.doWithCSRF("POST", "/v1/logout", tok, csrf, "", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("cookie logout: %d %s, want 204", rec.Code, rec.Body.String())
	}
}

// R3-7：cluster add 的 node 会被拼进 pvesh 路径（/nodes/<node>/...）并经 SSH stdin 发送；
// 空白/换行/路径字符此前照单全收，只要求非空。存储侧对 storage 名有 allowlist，node 必须同口径。
func TestAddClusterRejectsMalformedNode(t *testing.T) {
	fx := newServerFx(t)
	for _, bad := range []string{"pve node", "pve\nnode", "pve/node", "pve;rm", strings.Repeat("n", 200)} {
		rec := fx.do("POST", "/v1/admin/clusters", "", fx.adminPAT(), "",
			`{"id":"c1","node":"`+strings.ReplaceAll(bad, "\n", `\n`)+`"}`)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("node %q: %d %s, want 422 bad_cluster", bad, rec.Code, rec.Body.String())
		}
	}
	rec := fx.do("POST", "/v1/admin/clusters", "", fx.adminPAT(), "", `{"id":"c1","node":"pve-node-a"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("valid node: %d %s, want 201", rec.Code, rec.Body.String())
	}
}

// R3-8：预检查与插入之间的同名竞态（GetUserByName 漏看、INSERT 撞 UNIQUE）必须落到
// 同一个 409 user_exists，不能掉进 default 的 500。用故障钩子把预检查压成「没找到」
// 来稳定复现这条竞态路径——正常顺序走的是 45 行预检查的 409，这条分支此前没有测试踩到。
func TestDuplicateUserRaceStill409(t *testing.T) {
	fx := newServerFx(t)
	admin := fx.adminPAT()
	body := `{"name":"dup","password":"pw-dup-12345","orgRole":"runner"}`
	if rec := fx.do("POST", "/v1/admin/users", "", admin, "", body); rec.Code != http.StatusCreated {
		t.Fatalf("create user: %d %s", rec.Code, rec.Body.String())
	}
	t.Setenv("PVE_CI_FAULT_ALLOW", "1")
	t.Setenv("PVE_CI_FAULT", "user_lookup_notfound")
	rec := fx.do("POST", "/v1/admin/users", "", admin, "", body)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"code":"user_exists"`) {
		t.Fatalf("race duplicate: %d %s, want 409 user_exists", rec.Code, rec.Body.String())
	}
	if strings.Contains(strings.ToLower(rec.Body.String()), "constraint") {
		t.Fatalf("schema text leaked: %s", rec.Body.String())
	}
}
