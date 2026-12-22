package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/store"
)

// SRV-P3-3：限流回 429 但既不带 Retry-After 也不写审计（spec 要求两者）。没有 Retry-After
// 客户端只能盲等；没有审计则完全看不出有人在打满额度。审计按 IP 限频，否则 429 本身
// 成了灌审计表的入口。
func TestRateLimitedSendsRetryAfterAndAudit(t *testing.T) {
	fx := newServerFx(t)
	ctx := context.Background()
	before, _ := fx.st.ListAudit(ctx, 1000)
	now := time.Now()
	fx.s.mu.Lock()
	// 必须全部落在 60 秒窗口内：滑动窗口会先把出窗的记录丢掉，间隔取 1 秒的话 120 条里
	// 只剩约 60 条，压根触发不了限流。
	active := make([]time.Time, 0, ratePerMinute)
	for i := 0; i < ratePerMinute; i++ {
		active = append(active, now.Add(-time.Duration(ratePerMinute-i)*100*time.Millisecond))
	}
	fx.s.rates["192.0.2.1"] = active
	fx.s.mu.Unlock()

	req := httptest.NewRequest("GET", "/v1/health", nil)
	req.RemoteAddr = "192.0.2.1:5555"
	rec := httptest.NewRecorder()
	fx.s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", rec.Code)
	}
	ra := rec.Header().Get("Retry-After")
	secs, perr := strconv.Atoi(ra)
	if perr != nil || secs < 1 || secs > 60 {
		t.Fatalf("Retry-After = %q, want an integer 1..60", ra)
	}
	// 窗口里最早那条记录是 0..119 秒前，剩余等待必须小于整分钟（不能谎报 60）。
	if secs >= 60 {
		t.Fatalf("Retry-After = %d, want the real remaining window, not a full minute", secs)
	}

	// 同一 IP 紧接着再撞一次：只应留一行审计。
	for i := 0; i < 3; i++ {
		rec2 := httptest.NewRecorder()
		fx.s.Handler().ServeHTTP(rec2, req)
		if rec2.Code != http.StatusTooManyRequests {
			t.Fatalf("repeat status = %d", rec2.Code)
		}
	}
	after, _ := fx.st.ListAudit(ctx, 1000)
	count := func(rows []store.AuditRow, action string) int {
		n := 0
		for _, row := range rows {
			if row.Action == action && row.Result == "denied" {
				n++
			}
		}
		return n
	}
	if got := count(after, "rate_limited") - count(before, "rate_limited"); got != 1 {
		t.Fatalf("rate_limited denied rows = %d, want exactly 1 (per-IP throttle, 不是一请求一行)", got)
	}
}

// SRV-P3-1：Token.RevokedAt 是 time.Time，omitempty 对结构体无效 —— 每一枚有效令牌的
// JSON 都带 "revokedAt":"0001-01-01T00:00:00Z"。读的人无法区分「没吊销」和「公元 1 年吊销」，
// 而不设过期时间的令牌同理带 "expiresAt" 零值。
func TestTokenResponseOmitsZeroTimestamps(t *testing.T) {
	fx := newServerFx(t)
	tok, csrf := fx.login("admin", "pw-admin-1")
	rec := fx.doWithCSRF("POST", "/v1/projects/p1/tokens", tok, csrf, "k-zero-1", `{"role":"runner"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("create token: %d %s", rec.Code, rec.Body.String())
	}
	rec = fx.do("GET", "/v1/projects/p1/tokens", tok, "", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list: %d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "0001-01-01") {
		t.Fatalf("zero timestamps must be omitted from the token view: %s", body)
	}
	var out []map[string]any
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 {
		t.Fatalf("tokens = %d, want 1", len(out))
	}
	if _, ok := out[0]["revokedAt"]; ok {
		t.Fatalf("an active token must not carry revokedAt: %v", out[0])
	}
	if out[0]["createdAt"] == nil || out[0]["createdAt"] == "" {
		t.Fatalf("createdAt must stay: %v", out[0])
	}
	// 吊销之后 revokedAt 必须出现（不能因为改成可省略就一起丢掉）
	tid, _ := out[0]["id"].(string)
	if tid == "" {
		t.Fatalf("token id missing: %v", out[0])
	}
	rec = fx.doWithCSRF("DELETE", "/v1/projects/p1/tokens/"+tid, tok, csrf, "", "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("revoke: %d %s", rec.Code, rec.Body.String())
	}
	rec = fx.do("GET", "/v1/projects/p1/tokens", tok, "", "", "")
	if !strings.Contains(rec.Body.String(), `"revokedAt"`) {
		t.Fatalf("a revoked token must report revokedAt: %s", rec.Body.String())
	}
}

// SRV-P3-5：revokeProjectToken 把任何 store 错误都映射成 404「token not found」——
// 数据库故障会被读成「这枚令牌不存在」，运维据此放弃回收孤儿凭据。审计也只用项目 id
// 作 target，看不出吊销的是哪一枚。
func TestRevokeTokenErrorMappingAndAuditDetail(t *testing.T) {
	fx := newServerFx(t)
	ctx := context.Background()
	tok, csrf := fx.login("admin", "pw-admin-1")
	rec := fx.doWithCSRF("POST", "/v1/projects/p1/tokens", tok, csrf, "k-map-1", `{"role":"runner"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("create token: %d", rec.Code)
	}
	var made map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &made)
	tid, _ := made["id"].(string)
	if tid == "" {
		t.Fatalf("no token id in %s", rec.Body.String())
	}
	// ok 审计必须能定位到具体令牌
	rows, _ := fx.st.ListAudit(ctx, 200)
	found := false
	for _, row := range rows {
		if row.Action == "create_token" && row.Result == "ok" && strings.Contains(row.DetailJSON, tid) {
			found = true
		}
	}
	if !found {
		t.Fatalf("create_token audit must carry the token id (%s) to be joinable", tid)
	}

	// 映射本身是缺陷点：只有「确实找不到」才是 404，其它存储错误必须是 500。
	for _, err := range []error{errors.New("database is locked"), context.DeadlineExceeded, fmt.Errorf("revoke: %w", sql.ErrConnDone)} {
		if got := tokenWriteStatus(err); got != http.StatusInternalServerError {
			t.Errorf("tokenWriteStatus(%v) = %d, want 500", err, got)
		}
	}
	if got := tokenWriteStatus(store.ErrNotFound); got != http.StatusNotFound {
		t.Errorf("tokenWriteStatus(ErrNotFound) = %d, want 404", got)
	}
	// 不存在/别人的 tid → 404（与「不存在」同形，不泄露 tid 是否存在）
	rec = fx.doWithCSRF("DELETE", "/v1/projects/p1/tokens/t-does-not-exist", tok, csrf, "", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown tid: %d %s, want 404", rec.Code, rec.Body.String())
	}
	_ = tid
}

// SRV-P3-6：令牌铸出之后幂等记录/审计都走 r.Context()。客户端在响应到达前断开时，
// 这些写会随 ctx 取消而失败：pending 占位留在库里（同一 key 一小时内只能拿到
// 「仍在进行」），而 PAT 已经发出去了 —— 一枚审计上看不见的孤儿凭据。
func TestTokenIssueSideEffectsSurviveClientDisconnect(t *testing.T) {
	fx := newServerFx(t)
	ctx := context.Background()
	tok, csrf := fx.login("admin", "pw-admin-1")
	// 角色超出签发者权限 → CreateToken 失败 → 必须回滚幂等占位（否则同 key 永久 409）
	rec := fx.doWithCSRF("POST", "/v1/projects/p1/tokens", tok, csrf, "k-abort-1", `{"role":"wizard"}`)
	if rec.Code == http.StatusOK {
		t.Fatalf("bogus role must not issue a token: %s", rec.Body.String())
	}
	// 占位没清的话，这里会拿到 409 token_already_issued（"still in progress"）
	rec = fx.doWithCSRF("POST", "/v1/projects/p1/tokens", tok, csrf, "k-abort-1", `{"role":"runner"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("retry with the same key after a refused issue: %d %s", rec.Code, rec.Body.String())
	}
	// 成功签发要留一条能定位到该 token 的审计
	var made map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &made)
	tid, _ := made["id"].(string)
	rows, _ := fx.st.ListAudit(ctx, 200)
	oks := 0
	for _, row := range rows {
		if row.Action == "create_token" && row.Result == "ok" && strings.Contains(row.DetailJSON, tid) {
			oks++
		}
	}
	if oks != 1 {
		t.Fatalf("expected exactly one create_token ok row for %s, got %d", tid, oks)
	}
}

// SRV-P3-9：getLogs 里的 read_logs 判定永远不可能为假 —— runOrErr 已经要求 read_run，
// 而角色表里每个有 read_run 的角色都有 read_logs（roles.go）。留着一个不可能进入的
// 授权分支，读代码的人会以为日志有独立的权限维度。
func TestLogsAuthorizationIsReadRun(t *testing.T) {
	fx := newServerFx(t)
	ctx := context.Background()
	if err := fx.st.AddMember(ctx, "p1", "runner", "viewer"); err != nil {
		t.Fatal(err)
	}
	tok, _ := fx.login("runner", "pw-runner1")
	fx.seedRun("p1", "r-logs-gate", "done")
	rec := fx.do("GET", "/v1/runs/r-logs-gate/logs/pre-checks", tok, "", "", "")
	// 有 read_run 就读得到日志：不存在第二道门
	if rec.Code == http.StatusForbidden {
		t.Fatalf("a read_run holder must not be blocked by a separate read_logs gate: %s", rec.Body.String())
	}
}

// SRV-P2-1：集群注册是资源拓扑变更，成功与改指向都必须可追责（spec §25.4）；
// 同一 id 换 node 走的是 UPSERT，静默改完，事后看不出是谁把 c1 挪到别的节点的。
func TestClusterRegistrationIsAudited(t *testing.T) {
	fx := newServerFx(t)
	ctx := context.Background()
	tok, csrf := fx.login("admin", "pw-admin-1")
	rec := fx.doWithCSRF("POST", "/v1/admin/clusters", tok, csrf, "", `{"id":"c9","node":"pve-node-1"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("add cluster: %d %s", rec.Code, rec.Body.String())
	}
	rec = fx.doWithCSRF("POST", "/v1/admin/clusters", tok, csrf, "", `{"id":"c9","node":"pve-node-2"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("re-point cluster: %d %s", rec.Code, rec.Body.String())
	}
	rows, _ := fx.st.ListAudit(ctx, 200)
	var hits []store.AuditRow
	for _, row := range rows {
		if row.Action == "add_cluster" && row.Result == "ok" {
			hits = append(hits, row)
		}
	}
	if len(hits) != 2 {
		t.Fatalf("add_cluster ok rows = %d, want 2 (%+v)", len(hits), rows)
	}
	joined := hits[0].DetailJSON + "|" + hits[1].DetailJSON
	if !strings.Contains(joined, "pve-node-1") || !strings.Contains(joined, "pve-node-2") {
		t.Fatalf("audit detail must record which node the cluster points at: %s", joined)
	}
	if !strings.Contains(joined, "previous") && !strings.Contains(joined, "replaced") {
		t.Fatalf("改指向的那条审计必须说明替换了什么： %s", joined)
	}
}

// SRV-P3-2（spec §25.3）：PAT 必须带 last_used，否则轮换密钥时分不清「仍在用」和「半年
// 没用」的孤儿凭据，install.md 的回收步骤只能靠人猜。
func TestPATAuthRecordsLastUsed(t *testing.T) {
	fx := newServerFx(t)
	tok, csrf := fx.login("admin", "pw-admin-1")
	rec := fx.doWithCSRF("POST", "/v1/projects/p1/tokens", tok, csrf, "k-lu-1", `{"role":"runner"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("create token: %d %s", rec.Code, rec.Body.String())
	}
	var made map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &made)
	plain, _ := made["token"].(string)
	if plain == "" {
		t.Fatal("no plaintext token in response")
	}
	// 签发后还没被用过：不得出现 lastUsed（也不能出现零值时间戳）
	rec = fx.do("GET", "/v1/projects/p1/tokens", tok, "", "", "")
	if strings.Contains(rec.Body.String(), "lastUsed") {
		t.Fatalf("an unused token must not report lastUsed: %s", rec.Body.String())
	}
	// 用一次 PAT
	if rec = fx.do("GET", "/v1/limits", "", plain, "", ""); rec.Code != http.StatusOK {
		t.Fatalf("PAT request: %d %s", rec.Code, rec.Body.String())
	}
	rec = fx.do("GET", "/v1/projects/p1/tokens", tok, "", "", "")
	if !strings.Contains(rec.Body.String(), `"lastUsed"`) {
		t.Fatalf("after one PAT call the token must report lastUsed: %s", rec.Body.String())
	}
}
