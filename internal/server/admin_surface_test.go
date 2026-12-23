package server

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// 账号管理此前只有建号/停用/改口令有 HTTP 入口，查列表只能直连数据库（运维绕过 CLI 手改库）。
// 列表不得把口令哈希带出来。
func TestAdminListUsers(t *testing.T) {
	fx := newServerFx(t)
	rec := fx.do("GET", "/v1/admin/users", "", fx.adminPAT(), "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("admin list = %d %s, want 200", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{`"name":"admin"`, `"name":"runner"`, `"orgRole":"admin"`, `"status":"active"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("body %s missing %s", body, want)
		}
	}
	for _, leak := range []string{"pbkdf2", "passwordHash", "password_hash"} {
		if strings.Contains(body, leak) {
			t.Fatalf("body leaks credential field %q: %s", leak, body)
		}
	}
	tok, _ := fx.login("runner", "pw-runner1")
	if rec := fx.do("GET", "/v1/admin/users", tok, "", "", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("runner list = %d, want 403", rec.Code)
	}
}

// run 列表写死 50 条：CLI 拿不到「只看最近 N 条」，长项目的列表输出也没法截断。
// 越界/非数字必须报错，不能静默按默认值跑。
func TestListRunsLimitParam(t *testing.T) {
	fx := newServerFx(t)
	admin := fx.adminPAT()
	for i := 1; i <= 3; i++ {
		fx.seedRun("p1", fmt.Sprintf("20261216T010101-p1-lm0%d", i), "queued")
	}
	rec := fx.do("GET", "/v1/runs?project=p1&limit=2", "", admin, "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("limit=2 = %d %s, want 200", rec.Code, rec.Body.String())
	}
	if n := strings.Count(rec.Body.String(), `"runId"`); n != 2 {
		t.Fatalf("rows = %d, want 2 (body %s)", n, rec.Body.String())
	}
	for _, bad := range []string{"abc", "0", "-1", "100000"} {
		if rec := fx.do("GET", "/v1/runs?project=p1&limit="+bad, "", admin, "", ""); rec.Code != http.StatusBadRequest {
			t.Fatalf("limit=%s = %d, want 400", bad, rec.Code)
		}
	}
}

// events 的 after 游标此前解析失败静默按 0：客户端游标写错会把整段事件重发一遍，
// 看起来像「事件流变长了」而不是「参数写错了」。
func TestEventsRejectsInvalidAfter(t *testing.T) {
	fx := newServerFx(t)
	run := fx.seedRun("p1", "20261216T010101-p1-aft1", "queued")
	for _, bad := range []string{"abc", "-1"} {
		if rec := fx.do("GET", "/v1/runs/"+run.ID+"/events?after="+bad, "", fx.adminPAT(), "", ""); rec.Code != http.StatusBadRequest {
			t.Fatalf("after=%s = %d, want 400 (body %s)", bad, rec.Code, rec.Body.String())
		}
	}
	if rec := fx.do("GET", "/v1/runs/"+run.ID+"/events?after=0", "", fx.adminPAT(), "", ""); rec.Code != http.StatusOK {
		t.Fatalf("after=0 = %d, want 200", rec.Code)
	}
}

// POST /v1/runs 用裸 json.Unmarshal：拼错的字段（tarhash）被静默丢掉，提交照样 202，
// 跑出来的却是默认值。其余路由都走 DisallowUnknownFields，这里必须同口径。
func TestSubmitRunRejectsUnknownFields(t *testing.T) {
	fx := newServerFx(t)
	rec := fx.do("POST", "/v1/runs", "", fx.adminPAT(), "k-unknown",
		fmt.Sprintf(`{"project":"p1","tarSha":%q,"configSha":%q,"tarhash":"x"}`, testSHA("tar1"), testSHA("cfg1")))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"code":"bad_request"`) {
		t.Fatalf("unknown field = %d %s, want 400 bad_request", rec.Code, rec.Body.String())
	}
	if rec := fx.do("POST", "/v1/runs", "", fx.adminPAT(), "k-unknown-ok", fx.submitBody(false)); rec.Code != http.StatusAccepted {
		t.Fatalf("valid body = %d %s, want 202", rec.Code, rec.Body.String())
	}
}

// Idempotency-Key 在令牌侧限 200、run 侧不限：超长键原样入库，唯一索引与请求哈希对比
// 都按全文算，等于用请求头给永久表灌任意大的值。
func TestSubmitRunIdempotencyKeyTooLong(t *testing.T) {
	fx := newServerFx(t)
	big := strings.Repeat("k", 201)
	rec := fx.do("POST", "/v1/runs", "", fx.adminPAT(), big,
		fmt.Sprintf(`{"project":"p1","tarSha":%q,"configSha":%q}`, testSHA("tar1"), testSHA("cfg1")))
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), `"code":"idempotency_required"`) {
		t.Fatalf("oversized key = %d %s, want 422 idempotency_required", rec.Code, rec.Body.String())
	}
}

// spec §571：取消是幂等请求，终态后取消返回 200 并说明 no-op。此前返回 409 run_finished，
// CLI 映成 exit 30（像失败），agent 会以为取消没生效而重试。
func TestCancelFinishedRunIsNoOp(t *testing.T) {
	fx := newServerFx(t)
	run := fx.seedRun("p1", "20261216T010101-p1-cncl", "done")
	rec := fx.do("POST", "/v1/runs/"+run.ID+"/cancel", "", fx.adminPAT(), "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel done run = %d %s, want 200", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"noop":true`) {
		t.Fatalf("body = %s, want noop marker", rec.Body.String())
	}
}

// 停用有 HTTP 入口，恢复没有：ChangePassword 对 disabled 账号返回 409，账号一旦停用
// 就只能直连数据库改 status。enable 必须与 disable 成对存在。
func TestAdminEnableUserRoundTrip(t *testing.T) {
	fx := newServerFx(t)
	admin := fx.adminPAT()
	runner, err := fx.st.GetUserByName(t.Context(), "runner")
	if err != nil {
		t.Fatal(err)
	}
	if rec := fx.do("POST", "/v1/admin/users/"+runner.ID+"/disable", "", admin, "", ""); rec.Code != http.StatusOK {
		t.Fatalf("disable = %d %s", rec.Code, rec.Body.String())
	}
	if rec := fx.do("POST", "/v1/login", "", "", "", `{"name":"runner","password":"pw-runner1"}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("login while disabled = %d, want 401", rec.Code)
	}
	if rec := fx.do("POST", "/v1/admin/users/"+runner.ID+"/enable", "", admin, "", ""); rec.Code != http.StatusOK {
		t.Fatalf("enable = %d %s", rec.Code, rec.Body.String())
	}
	if rec := fx.do("POST", "/v1/login", "", "", "", `{"name":"runner","password":"pw-runner1"}`); rec.Code != http.StatusOK {
		t.Fatalf("login after enable = %d %s, want 200", rec.Code, rec.Body.String())
	}
	if rec := fx.do("POST", "/v1/admin/users/no-such-user/enable", "", admin, "", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("enable unknown = %d, want 404", rec.Code)
	}
	runnerTok, _ := fx.login("runner", "pw-runner1")
	if rec := fx.do("POST", "/v1/admin/users/"+runner.ID+"/enable", runnerTok, "", "", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("enable as runner = %d, want 403", rec.Code)
	}
}

// CLI 要在上传前知道服务端的快照上限（超限的流式上传在半路被断开时，客户端只会看到
// 一个网络错误）。上限来自服务端配置，不能写死在客户端，所以给一个认证后可读的入口。
func TestLimitsEndpointReportsSourceBytes(t *testing.T) {
	fx := newServerFx(t, func(cfg *Config) { cfg.MaxSourceBytes = 1234 })
	rec := fx.do("GET", "/v1/limits", "", fx.adminPAT(), "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("limits = %d %s, want 200", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"sourceBytes":1234`) {
		t.Fatalf("body = %s, want the configured limit", rec.Body.String())
	}
	if rec := fx.raw("GET", "/v1/limits", "", "", "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated limits = %d, want 401", rec.Code)
	}
}

// R2-CLI-7：排队中的 run 只有 createdAt。startedAt/finishedAt 必须是 null，
// 预渲染的 started 列不能出现 0001 年（JS 版已按 startedAt 为空显示 "-"）。
func TestQueuedRunTimesRenderAsAbsent(t *testing.T) {
	fx := newServerFx(t)
	fx.seedRun("p1", "20261216T010101-p1-nul1", "queued")

	body := fx.do("GET", "/v1/runs?project=p1", "", fx.adminPAT(), "", "").Body.String()
	if !strings.Contains(body, `"startedAt":null`) || !strings.Contains(body, `"finishedAt":null`) {
		t.Fatalf("body = %s, want null startedAt/finishedAt", body)
	}
	if strings.Contains(body, "0001-01-01") {
		t.Fatalf("body leaks zero time: %s", body)
	}
	page := fx.uiBody(fx.loginCookie())
	if strings.Contains(page, "0001-01-01") {
		t.Fatalf("pre-rendered page leaks zero started time")
	}
	if !strings.Contains(page, `每个项目最近 50 条`) {
		t.Fatalf("page header must state the per-project window")
	}
}
