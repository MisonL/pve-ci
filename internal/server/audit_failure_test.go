package server

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// R2-SRV-3：存储故障不能折叠成 401 bad_credentials，更不能往 authenticate 拒绝审计里写假记录。
func TestAuthStoreErrorIsNotUnauthenticated(t *testing.T) {
	t.Setenv("PVE_CI_FAULT_ALLOW", "1")
	fx := newServerFx(t)
	// 让 SessionByHash/TokenByHash 报错：关掉数据库后查询会失败，而不是 ErrNotFound。
	if err := fx.st.Close(); err != nil {
		t.Fatal(err)
	}
	rec := fx.do("GET", "/v1/admin/users", "t_"+strings.Repeat("a", 40), "", "", "")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("store error folded into %d (want 500), body=%s", rec.Code, rec.Body.String())
	}
	rec = fx.do("GET", "/v1/admin/users", "", "t_"+strings.Repeat("b", 40), "", "")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("token store error folded into %d (want 500), body=%s", rec.Code, rec.Body.String())
	}
}

// R2-SRV-2：审计写失败必须有可见副作用（服务端日志），不能静默吞掉。
func TestAuditFailureIsLogged(t *testing.T) {
	t.Setenv("PVE_CI_FAULT_ALLOW", "1")
	t.Setenv("PVE_CI_FAULT", "audit_fail")
	fx := newServerFx(t)
	if err := fx.s.audit(context.Background(), fx.adminID, "reap", "host", "ok", nil); err == nil {
		t.Fatal("audit_fail must produce an error")
	}
	if !strings.Contains(fx.logBuf.String(), "audit write failed") {
		t.Fatalf("audit failure not logged: %q", fx.logBuf.String())
	}
}
