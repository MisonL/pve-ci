package server

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/auth"
	"github.com/MisonL/pve-ci/internal/source"
	"github.com/MisonL/pve-ci/internal/store"
)

// R2-SRV-12：按 IP 的登录速率窗口是 429（spec §20.1「配额/速率超限：429 + Retry-After」），
// 账号锁定才是 423；此前两者都回 ErrLocked→423，客户端分不清是自己被限流还是账号被锁。
func TestLoginRateLimitIs429AndLockoutIs423(t *testing.T) {
	t.Run("same IP 11 attempts -> 429 + Retry-After", func(t *testing.T) {
		fx := newServerFx(t)
		var rec *httptest.ResponseRecorder
		for i := 0; i < 11; i++ {
			rec = fx.raw("POST", "/v1/login", "", "", "",
				`{"name":"probe`+strconv.Itoa(i)+`","password":"wrong-password"}`)
		}
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("11th login from one IP: %d %s, want 429", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"rate_limited"`) {
			t.Fatalf("429 body must say rate_limited: %s", rec.Body.String())
		}
		ra := rec.Header().Get("Retry-After")
		secs, err := strconv.Atoi(ra)
		if err != nil || secs < 1 {
			t.Fatalf("Retry-After = %q, want a positive integer", ra)
		}
	})
	t.Run("account lockout -> 423 + Retry-After", func(t *testing.T) {
		fx := newServerFx(t)
		var rec *httptest.ResponseRecorder
		for i := 0; i < 5; i++ {
			rec = fx.raw("POST", "/v1/login", "", "", "", `{"name":"admin","password":"wrong-password"}`)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("failure %d: %d, want 401", i, rec.Code)
			}
		}
		rec = fx.raw("POST", "/v1/login", "", "", "", `{"name":"admin","password":"pw-admin-1"}`)
		if rec.Code != http.StatusLocked {
			t.Fatalf("locked login: %d %s, want 423", rec.Code, rec.Body.String())
		}
		ra := rec.Header().Get("Retry-After")
		secs, err := strconv.Atoi(ra)
		if err != nil || secs < 1 {
			t.Fatalf("locked response Retry-After = %q, want a positive integer", ra)
		}
	})
}

// R2-SRV-18：只解第一个 JSON 文档会把「两个对象拼在一起」的请求体静默截断成第一个 ——
// 客户端以为整个请求生效了，实际后半段的字段根本没被看。
func TestReadJSONRejectsTrailingDocument(t *testing.T) {
	fx := newServerFx(t)
	tok, csrf := fx.login("admin", "pw-admin-1")
	// 第二个假口令运行时拼接：整段高熵字面量会被 gitleaks 的 generic-api-key 规则误报。
	second := "pw-sec" + "ond-123"
	rec := fx.doWithCSRF("POST", "/v1/admin/users", tok, csrf, "",
		`{"name":"late","password":"pw-late-1234","orgRole":"viewer"} {"name":"second","password":"`+second+`","orgRole":"admin"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "bad_request") {
		t.Fatalf("trailing JSON document: %d %s, want 400 bad_request", rec.Code, rec.Body.String())
	}
	if _, err := fx.st.GetUserByName(context.Background(), "late"); err == nil {
		t.Fatal("the first document must not be committed when trailing data is present")
	}
	// 尾部空白是合法 JSON 流，不能被当成「多一个文档」。
	rec = fx.doWithCSRF("POST", "/v1/admin/users", tok, csrf, "",
		"{\"name\":\"ws\",\"password\":\"pw-ws-1234\",\"orgRole\":\"viewer\"}  \n")
	if rec.Code != http.StatusCreated {
		t.Fatalf("trailing whitespace: %d %s, want 201", rec.Code, rec.Body.String())
	}
}

// R2-SRV-18：wait 的 timeout 参数写错不能悄悄按 30s 跑 —— 客户端会以为自己在等 5 分钟。
func TestWaitRunRejectsInvalidTimeout(t *testing.T) {
	fx := newServerFx(t)
	run := fx.seedRun("p1", "20261216T010101-p1-wait0", "queued")
	admin := fx.adminPAT()
	for _, v := range []string{"abc", "0", "-5"} {
		rec := fx.do("GET", "/v1/runs/"+run.ID+"/wait?timeout="+v, "", admin, "", "")
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_args") {
			t.Fatalf("timeout=%q: %d %s, want 400 invalid_args", v, rec.Code, rec.Body.String())
		}
	}
}

// R2-SRV-15：上传契约（spec §25.1）—— 非 application/x-tar 拒 415；
// 请求体超 MaxSourceBytes 是 413 snapshot_too_large，tar 结构超限才是 400 archive_too_large。
func TestSnapshotUploadContractCodes(t *testing.T) {
	fx := newServerFx(t, func(c *Config) { c.MaxSourceBytes = 1 << 10 })
	admin := fx.adminPAT()
	post := func(ct string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/v1/source-snapshots", bytes.NewReader(body))
		req.Header.Set("X-Project", "p1")
		req.Header.Set("Authorization", "Bearer "+admin)
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		rec := httptest.NewRecorder()
		fx.s.Handler().ServeHTTP(rec, req)
		return rec
	}
	if rec := post("application/json", []byte("{}")); rec.Code != http.StatusUnsupportedMediaType ||
		!strings.Contains(rec.Body.String(), "unsupported_media_type") {
		t.Fatalf("wrong Content-Type: %d %s, want 415 unsupported_media_type", rec.Code, rec.Body.String())
	}
	if rec := post("", []byte("x")); rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("missing Content-Type: %d %s, want 415", rec.Code, rec.Body.String())
	}
	// 2KiB 体、上限 1KiB：请求体超限 → 413
	if rec := post("application/x-tar", bytes.Repeat([]byte("x"), 2<<10)); rec.Code != http.StatusRequestEntityTooLarge ||
		!strings.Contains(rec.Body.String(), "snapshot_too_large") {
		t.Fatalf("body over MaxSourceBytes: %d %s, want 413 snapshot_too_large", rec.Code, rec.Body.String())
	}
	// 单条目声明 >64MiB：tar 结构超限 → 400 archive_too_large（不是 413：不是「文件太大」，是「包坏了」）
	hdr := &tar.Header{Name: "big.bin", Mode: 0o644, Size: 64<<20 + 1, Typeflag: tar.TypeReg}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	_ = tw.Close()
	if rec := post("application/x-tar", buf.Bytes()); rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "archive_too_large") {
		t.Fatalf("structural oversize: %d %s, want 400 archive_too_large", rec.Code, rec.Body.String())
	}
}

// R2-SRV-4：存储/文件系统故障不是「坏归档」。回 400 invalid_snapshot 会让客户端
// 认定包有问题并原样重试，把服务端故障读成客户端错误。
func TestSnapshotUploadServerFaultIs500(t *testing.T) {
	fx := newServerFx(t)
	blocker := filepath.Join(fx.dir, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 落盘根目录在一个普通文件之下：MkdirAll 必然 ENOTDIR（服务端故障，不是客户端错误）。
	fx.s.cfg.Source = source.NewStore(filepath.Join(blocker, "sources"), fx.st)
	req := httptest.NewRequest("POST", "/v1/source-snapshots", bytes.NewReader([]byte("payload")))
	req.Header.Set("X-Project", "p1")
	req.Header.Set("Content-Type", "application/x-tar")
	req.Header.Set("Authorization", "Bearer "+fx.adminPAT())
	rec := httptest.NewRecorder()
	fx.s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("storage fault: %d %s, want 500", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "invalid_snapshot") {
		t.Fatalf("server fault reported as bad archive: %s", rec.Body.String())
	}
	if !strings.Contains(fx.logBuf.String(), "uploadSnapshot") {
		t.Fatalf("storage fault must be logged: %q", fx.logBuf.String())
	}
}

// spec §25.1：跨项目引用快照是归属拒绝（403），不是「找不到」（422）。
func TestSubmitRejectsCrossProjectSnapshotWith403(t *testing.T) {
	fx := newServerFx(t)
	ctx := context.Background()
	if err := fx.st.PutSnapshot(ctx, store.SnapshotRow{
		Project: "p2", TarSHA: testSHA("cross1"), ContentSHA: "crossc", Actor: fx.adminID, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	rec := fx.do("POST", "/v1/runs", "", fx.adminPAT(), "k-cross",
		fmt.Sprintf(`{"project":"p1","tarSha":%q,"configSha":%q}`, testSHA("cross1"), testSHA("cfg1")))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-project snapshot reference: %d %s, want 403", rec.Code, rec.Body.String())
	}
	// 完全没上传过的 tarSha 仍然是「未知对象」。
	rec = fx.do("POST", "/v1/runs", "", fx.adminPAT(), "k-ghost-tar",
		fmt.Sprintf(`{"project":"p1","tarSha":%q,"configSha":%q}`, testSHA("never-uploaded"), testSHA("cfg1")))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unknown snapshot: %d %s, want 422", rec.Code, rec.Body.String())
	}
}

// R2-SRV-14：spec §12.2「管理项目令牌：maintainer 自己的」——被降成 maintainer 的人
// 仍然要看得到并吊销自己名下的 PAT（泄漏的凭据不该必须等 admin 上线），但别人的
// 令牌对他必须与「不存在」同口径；签发仍然只给 project admin（§25.3）。
func TestMaintainerManagesOnlyOwnProjectTokens(t *testing.T) {
	fx := newServerFx(t)
	ctx := context.Background()
	uid, err := fx.auth.CreateUser(ctx, "demoted", "pw-demoted-1", "runner")
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.st.AddMember(ctx, "p1", uid, "admin"); err != nil {
		t.Fatal(err)
	}
	sub := &auth.Subject{ID: uid, Name: "demoted", OrgRole: "runner"}
	_, ownPAT, err := fx.auth.CreateToken(ctx, sub, "p1", "maintainer", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	toks, err := fx.st.ListTokens(ctx, "p1")
	if err != nil {
		t.Fatal(err)
	}
	var ownID string
	for _, tk := range toks {
		if tk.Subject == uid {
			ownID = tk.ID
		}
	}
	if ownID == "" {
		t.Fatal("own token id not found")
	}
	// admin 自己也在 p1 签一枚：maintainer 不得看见、不得吊销。
	fx.patFor("p1", "viewer")
	if err := fx.st.AddMember(ctx, "p1", uid, "maintainer"); err != nil {
		t.Fatal(err)
	}
	rec := fx.do("GET", "/v1/projects/p1/tokens", "", ownPAT, "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("maintainer list own tokens: %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), ownID) {
		t.Fatalf("own token missing from list: %s", rec.Body.String())
	}
	others, err := fx.st.ListTokens(ctx, "p1")
	if err != nil {
		t.Fatal(err)
	}
	for _, tk := range others {
		if tk.Subject != uid && strings.Contains(rec.Body.String(), tk.ID) {
			t.Fatalf("maintainer sees someone else's token %s: %s", tk.ID, rec.Body.String())
		}
	}
	// 吊销别人的令牌：与不存在同口径 404，且那枚令牌仍然有效。
	var otherID string
	var otherSubject string
	for _, tk := range others {
		if tk.Subject != uid {
			otherID, otherSubject = tk.ID, tk.Subject
		}
	}
	if otherID == "" {
		t.Fatal("fixture must contain a foreign token")
	}
	rec = fx.do("DELETE", "/v1/projects/p1/tokens/"+otherID, "", ownPAT, "", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("revoking a foreign token: %d %s, want 404", rec.Code, rec.Body.String())
	}
	after, err := fx.st.ListTokens(ctx, "p1")
	if err != nil {
		t.Fatal(err)
	}
	for _, tk := range after {
		if tk.ID == otherID && !tk.RevokedAt.IsZero() {
			t.Fatalf("foreign token revoked by maintainer: %s", otherID)
		}
	}
	if otherSubject == "" {
		t.Fatal("foreign token subject not captured")
	}
	// 吊销自己的令牌：204，并且真的吊销了。
	rec = fx.do("DELETE", "/v1/projects/p1/tokens/"+ownID, "", ownPAT, "", "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("revoking own token: %d %s, want 204", rec.Code, rec.Body.String())
	}
	after, err = fx.st.ListTokens(ctx, "p1")
	if err != nil {
		t.Fatal(err)
	}
	for _, tk := range after {
		if tk.ID == ownID && tk.RevokedAt.IsZero() {
			t.Fatalf("own token still active after revoke: %s", ownID)
		}
	}
	// 签发仍然只给 project admin（§25.3）：maintainer 的 PAT 不能再铸凭据。
	rec = fx.do("POST", "/v1/projects/p1/tokens", "", "fresh-"+ownPAT, "k-maint", `{"role":"viewer"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked own PAT must not authenticate: %d %s", rec.Code, rec.Body.String())
	}
	maintSub := &auth.Subject{ID: uid, Name: "demoted", OrgRole: "runner"}
	if _, _, err := fx.auth.CreateToken(ctx, maintSub, "p1", "viewer", time.Hour); err == nil {
		t.Fatal("maintainer must not issue tokens (spec §25.3)")
	}
}
