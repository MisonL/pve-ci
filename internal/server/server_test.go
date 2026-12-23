package server

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/archive"
	"github.com/MisonL/pve-ci/internal/auth"
	"github.com/MisonL/pve-ci/internal/config"
	"github.com/MisonL/pve-ci/internal/lock"
	"github.com/MisonL/pve-ci/internal/pvetransport"
	"github.com/MisonL/pve-ci/internal/runner"
	"github.com/MisonL/pve-ci/internal/secrets"
	"github.com/MisonL/pve-ci/internal/source"
	"github.com/MisonL/pve-ci/internal/store"
	"github.com/MisonL/pve-ci/internal/verdict"
	"github.com/MisonL/pve-ci/internal/worker"
)

type stubRunner struct{}

func (stubRunner) Run(_ context.Context, req runner.Request) (runner.Result, error) {
	return runner.Result{RunID: req.RunID, Verdict: &verdict.Verdict{Status: verdict.StatusPassed}}, nil
}

type svTransport struct {
	*pvetransport.Fake
}

func newSVTransport() *svTransport { return &svTransport{Fake: pvetransport.NewFake()} }

func (svTransport) QmConfig(context.Context, int) ([]byte, error) {
	return []byte("name: tpl899\n"), nil
}

type serverFx struct {
	t       *testing.T
	s       *Server
	st      *store.Store
	auth    *auth.Authenticator
	adminID string
	tokDirs string
	lockTok *lock.Token
	dir     string
	logBuf  *bytes.Buffer
	tr      *svTransport
}

func newServerFx(t *testing.T, opts ...func(*Config)) *serverFx {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "ci.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	authr := auth.NewLocal(st, nil)
	adminID, err := authr.CreateUser(ctx, "admin", "pw-admin-1", "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := authr.CreateUser(ctx, "runner", "pw-runner1", "runner"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"p1", "p2"} {
		if err := st.CreateProject(ctx, p, strings.ToUpper(p)); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.CreateCluster(ctx, "c1", "pve-node-1"); err != nil {
		t.Fatal(err)
	}
	_ = st.PutSnapshot(ctx, store.SnapshotRow{Project: "p1", TarSHA: testSHA("tar1"), ContentSHA: "content1", Actor: adminID, CreatedAt: time.Now()})
	_ = st.PutCIConfig(ctx, "p1", testSHA("cfg1"), "2", []byte(`{"schemaVersion":2}`))

	key, err := secrets.LoadOrCreate(filepath.Join(dir, "hmac.key"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	cfg.VMID.Template = 899
	cfg.VMID.CIStart = 900
	cfg.VMID.CIEnd = 999
	tr := newSVTransport()
	wk := worker.New(worker.Deps{
		Store: st, Runner: stubRunner{}, Transport: tr, Key: key, Cfg: cfg,
		Now: time.Now, Sleep: func(context.Context, time.Duration) error { return nil },
	}, worker.Config{Cluster: "c1", InstanceID: "test", QueueDeadline: time.Hour, RunDeadline: time.Hour})

	logBuf := &bytes.Buffer{}
	scfg := Config{Addr: "127.0.0.1:0", StateDir: dir, Store: st, Auth: authr,
		Worker: wk, Source: source.NewStore(dir, st), Now: time.Now, Log: logBuf}
	for _, o := range opts {
		o(&scfg)
	}
	s, err := New(scfg)
	if err != nil {
		t.Fatal(err)
	}
	lockTok, err := lock.Acquire(dir, lock.LeaseSpec{PID: os.Getpid(), TTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lockTok.Release() })
	return &serverFx{t: t, s: s, st: st, auth: authr, adminID: adminID, dir: dir, lockTok: lockTok, logBuf: logBuf, tr: tr}
}

func (fx *serverFx) login(name, pw string) (string, string) {
	fx.t.Helper()
	body := fmt.Sprintf(`{"name":%q,"password":%q}`, name, pw)
	req := httptest.NewRequest("POST", "/v1/login", strings.NewReader(body))
	req.Header.Set("X-PVE-CI-Client", "cli")
	rec := httptest.NewRecorder()
	fx.s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		fx.t.Fatalf("login: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Token string `json:"token"`
		CSRF  string `json:"csrf"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return out.Token, out.CSRF
}

func (fx *serverFx) raw(method, path, tok, bearer, csrf, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if tok != "" {
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if csrf != "" {
		req.Header.Set("X-CSRF-Token", csrf)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	fx.s.Handler().ServeHTTP(rec, req)
	return rec
}

func (fx *serverFx) do(method, path, tok, bearer, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if tok != "" {
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	rec := httptest.NewRecorder()
	fx.s.Handler().ServeHTTP(rec, req)
	return rec
}

func (fx *serverFx) doWithCSRF(method, path, tok, csrf, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if tok != "" {
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
	}
	if csrf != "" {
		req.Header.Set("X-CSRF-Token", csrf)
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	rec := httptest.NewRecorder()
	fx.s.Handler().ServeHTTP(rec, req)
	return rec
}

func (fx *serverFx) doWithBoth(method, path, tok, bearer, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Idempotency-Key", key)
	rec := httptest.NewRecorder()
	fx.s.Handler().ServeHTTP(rec, req)
	return rec
}

func (fx *serverFx) adminSubject() *auth.Subject {
	return &auth.Subject{ID: fx.adminID, Name: "admin", OrgRole: "admin"}
}

func (fx *serverFx) patFor(project, role string) string {
	fx.t.Helper()
	_, plain, err := fx.auth.CreateToken(context.Background(), fx.adminSubject(), project, role, time.Hour)
	if err != nil {
		fx.t.Fatal(err)
	}
	return plain
}

func (fx *serverFx) adminPAT() string {
	fx.t.Helper()
	_, plain, err := fx.auth.CreateToken(context.Background(), fx.adminSubject(), "", "admin", time.Hour)
	if err != nil {
		fx.t.Fatal(err)
	}
	return plain
}

func (fx *serverFx) projectAdminPAT(p string) string { return fx.patFor(p, "admin") }

// testSHA 返回一个 shape 合法的 64 位 sha256 假值（spec §25.2：tarSha/configSha 必须
// 是 64 位小写 hex，否则 handler 在入口 422 bad_snapshot_ref，走不到存储层）。
func testSHA(tag string) string {
	h := sha256.Sum256([]byte(tag))
	return hex.EncodeToString(h[:])
}

func (fx *serverFx) submitBody(force bool) string {
	flags := "{}"
	if force {
		flags = `{"force":true}`
	}
	return fmt.Sprintf(`{"project":"p1","tarSha":%q,"configSha":%q,"flags":%s}`, testSHA("tar1"), testSHA("cfg1"), flags)
}

func runIDOf(rec *httptest.ResponseRecorder) string {
	var out struct {
		RunID string `json:"runId"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return out.RunID
}

func (fx *serverFx) uploadOversize(tok, csrf string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/v1/source-snapshots", bytes.NewReader([]byte("x")))
	req.Header.Set("Content-Type", "application/x-tar")
	req.Header.Set("X-Project", "p1")
	req.Header.Set("X-CSRF-Token", csrf)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
	req.ContentLength = maxSnapshot + 1
	rec := httptest.NewRecorder()
	fx.s.Handler().ServeHTTP(rec, req)
	return rec
}

func (fx *serverFx) seedRun(project, id, state string) *store.Run {
	fx.t.Helper()
	ctx := context.Background()
	run, _, err := fx.st.CreateRun(ctx, store.CreateRunParams{
		ID: id, Project: project, Actor: fx.adminID, Cluster: "c1", PreKey: "pk-" + id,
		TarSHA: testSHA("tar1"), ConfigSHA: testSHA("cfg1"), FlagsJSON: "{}", IdempotencyKey: id, RequestHash: "rh-" + id,
	})
	if err != nil {
		fx.t.Fatal(err)
	}
	if state != "queued" {
		if _, err := fx.st.TransitionRun(ctx, id, "queued", state, run.Epoch); err != nil {
			fx.t.Fatal(err)
		}
	}
	return run
}

func (fx *serverFx) completedRunWithArchive(secret string) string {
	fx.t.Helper()
	run := fx.seedRun("p1", "20261216T010101-p1-eeee", "queued")
	// 直接落一条 running→done 的终态，并写 verdict/归档。
	ctx := context.Background()
	if _, err := fx.st.TransitionRun(ctx, run.ID, "queued", "running", run.Epoch); err != nil {
		fx.t.Fatal(err)
	}
	rel := "p1/2026/12/16/" + run.ID
	if err := os.MkdirAll(filepath.Join(fx.dir, filepath.FromSlash(rel), "steps"), 0o700); err != nil {
		fx.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fx.dir, filepath.FromSlash(rel), "steps", "s1.log"), []byte("line\n"+secret+"\n"), 0o600); err != nil {
		fx.t.Fatal(err)
	}
	if err := archive.Seal(filepath.Join(fx.dir, filepath.FromSlash(rel))); err != nil {
		fx.t.Fatal(err)
	}
	v := verdict.Verdict{Status: verdict.StatusFailed, Archive: rel}
	vb, _ := json.Marshal(v)
	_ = fx.st.SetVerdict(ctx, run.ID, vb)
	cur, _ := fx.st.GetRun(ctx, run.ID)
	if _, err := fx.st.TransitionRun(ctx, run.ID, "running", "done", cur.Epoch); err != nil {
		fx.t.Fatal(err)
	}
	_, _ = fx.st.AppendEvent(ctx, store.Event{RunID: run.ID, Type: "log", Data: []byte(`{"note":"` + secret + `"}`)})
	return run.ID
}

func (fx *serverFx) archiveSHA(runID string) string {
	fx.t.Helper()
	run, err := fx.st.GetRun(context.Background(), runID)
	if err != nil {
		fx.t.Fatal(err)
	}
	dir, ok := fx.s.archiveDir(run)
	if !ok {
		fx.t.Fatal("archive missing")
	}
	f, err := os.CreateTemp("", "sha-*.tar")
	if err != nil {
		fx.t.Fatal(err)
	}
	defer os.Remove(f.Name())
	sha, err := writeArchiveTar(dir, f)
	if err != nil {
		fx.t.Fatal(err)
	}
	return sha
}

func (fx *serverFx) eventsBody(runID string) string {
	return fx.do("GET", "/v1/runs/"+runID+"/events", "", fx.adminPAT(), "", "").Body.String()
}

func (fx *serverFx) logsBody(runID string) string {
	return fx.do("GET", "/v1/runs/"+runID+"/logs/s1", "", fx.adminPAT(), "", "").Body.String()
}

func (fx *serverFx) startSecondInstance() error {
	_, err := lock.Acquire(fx.dir, lock.LeaseSpec{PID: os.Getpid() + 1, TTL: time.Minute})
	return err
}

func TestSubmitContract(t *testing.T) {
	fx := newServerFx(t)
	tok, csrf := fx.login("admin", "pw-admin-1")
	if fx.doWithCSRF("POST", "/v1/runs", tok, csrf, "", `{}`).Code != http.StatusUnprocessableEntity {
		t.Fatal("idempotency key required")
	}
	r1 := fx.doWithCSRF("POST", "/v1/runs", tok, csrf, "idem-1", fx.submitBody(false))
	r2 := fx.doWithCSRF("POST", "/v1/runs", tok, csrf, "idem-1", fx.submitBody(false))
	if r1.Code != http.StatusAccepted || r2.Code != http.StatusOK || runIDOf(r1) != runIDOf(r2) {
		t.Fatalf("202 first, 200 replay: %d %d %s %s", r1.Code, r2.Code, r1.Body.String(), r2.Body.String())
	}
	if fx.doWithCSRF("POST", "/v1/runs", tok, csrf, "idem-1", fx.submitBody(true)).Code != http.StatusConflict {
		t.Fatal("body change must conflict")
	}
	if fx.uploadOversize(tok, csrf).Code != http.StatusRequestEntityTooLarge {
		t.Fatal("oversize snapshot must 413")
	}
}

func TestCSRFCookieOnlyDualCredAndHealth(t *testing.T) {
	fx := newServerFx(t)
	tok, csrf := fx.login("admin", "pw-admin-1")
	if fx.do("POST", "/v1/runs", tok, "", "k", fx.submitBody(false)).Code != http.StatusForbidden {
		t.Fatal("cookie write must require CSRF")
	}
	if fx.do("GET", "/healthz", "", "", "", "").Code != http.StatusOK ||
		fx.do("GET", "/readyz", "", "", "", "").Code != http.StatusOK {
		t.Fatal("health endpoints")
	}
	pat := fx.patFor("p1", "runner")
	if fx.do("POST", "/v1/runs", "", pat, "k2", fx.submitBody(false)).Code != http.StatusAccepted {
		t.Fatal("pat submit must succeed")
	}
	if fx.doWithBoth("POST", "/v1/runs", tok, pat, "k3", fx.submitBody(false)).Code != http.StatusBadRequest {
		t.Fatal("dual credentials must 400")
	}
	_ = csrf
}

func TestProjectScopedReadsAuditTokensAndSecondInstance(t *testing.T) {
	fx := newServerFx(t)
	_ = fx.seedRun("p1", "20261216T010101-p1-ffff", "queued")
	runnerB := fx.patFor("p2", "runner")
	// 与「不存在」同形（404）：403/404 的差异会暴露 run id 是否存在。
	if got := fx.do("GET", "/v1/runs/20261216T010101-p1-ffff", "", runnerB, "", "").Code; got != http.StatusNotFound {
		t.Fatalf("cross-project read must 404 (existence must not leak), got %d", got)
	}
	if fx.do("GET", "/v1/audit", "", runnerB, "", "").Code != http.StatusForbidden {
		t.Fatal("audit gate")
	}
	if fx.do("GET", "/v1/audit", "", fx.adminPAT(), "", "").Code != http.StatusOK {
		t.Fatal("admin audit")
	}
	rec := fx.do("POST", "/v1/projects/p2/tokens", "", fx.projectAdminPAT("p2"), "k-tok-p2", `{"role":"viewer"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("project token: %d %s", rec.Code, rec.Body.String())
	}
	var held *lock.ErrHeld
	if err := fx.startSecondInstance(); !errors.As(err, &held) {
		t.Fatalf("single writer lock: %v", err)
	}
}

func TestRevokeTokenScopedToProject(t *testing.T) {
	fx := newServerFx(t)
	rec := fx.do("POST", "/v1/projects/p1/tokens", "", fx.projectAdminPAT("p1"), "k-tok-p1", `{"role":"runner"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var tok struct{ ID, Token string }
	if err := json.Unmarshal(rec.Body.Bytes(), &tok); err != nil {
		t.Fatal(err)
	}
	// 别的项目管理员不能撤销它。
	if got := fx.do("DELETE", "/v1/projects/p2/tokens/"+tok.ID, "", fx.projectAdminPAT("p2"), "", "").Code; got != http.StatusNotFound {
		t.Fatalf("cross-project revoke must 404, got %d", got)
	}
	if got := fx.do("GET", "/v1/runs?project=p1", "", tok.Token, "", "").Code; got != http.StatusOK {
		t.Fatalf("token must stay usable, got %d", got)
	}
	// 本项目管理员可以撤销。
	if got := fx.do("DELETE", "/v1/projects/p1/tokens/"+tok.ID, "", fx.projectAdminPAT("p1"), "", "").Code; got != http.StatusNoContent {
		t.Fatalf("own-project revoke: %d", got)
	}
	if got := fx.do("GET", "/v1/runs?project=p1", "", tok.Token, "", "").Code; got != http.StatusUnauthorized {
		t.Fatalf("revoked token must 401, got %d", got)
	}
}

func TestArtifactsHeaderAndRedaction(t *testing.T) {
	fx := newServerFx(t)
	r := fx.completedRunWithArchive("PVEAPIToken=root@pam!t=s3cr3t")
	resp := fx.do("GET", "/v1/runs/"+r+"/artifacts/1", "", fx.adminPAT(), "", "")
	if resp.Code != http.StatusOK {
		t.Fatalf("artifact: %d %s", resp.Code, resp.Body.String())
	}
	if got := resp.Header().Get("X-Archive-SHA256"); got != fx.archiveSHA(r) {
		t.Fatalf("archive sha = %q, want %q", got, fx.archiveSHA(r))
	}
	body := resp.Body.String()
	if strings.Contains(body, "s3cr3t") {
		t.Fatal("artifact leaked secret")
	}
	if strings.Contains(fx.eventsBody(r), "s3cr3t") || strings.Contains(fx.logsBody(r), "s3cr3t") {
		t.Fatal("egress leak")
	}
}

func TestTLSPolicy(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "x.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	a := auth.NewLocal(st, nil)
	if _, err := New(Config{Addr: "0.0.0.0:8080", Store: st, Auth: a}); err == nil {
		t.Fatal("non-loopback plaintext must fail")
	}
	for _, plain := range []string{":8080", "0.0.0.0:8080", "[::]:8080"} {
		if _, err := New(Config{Addr: plain, Store: st, Auth: a}); err == nil {
			t.Fatalf("plaintext wildcard listener %q must fail", plain)
		}
	}
	for _, loop := range []string{"127.0.0.1:8080", "localhost:8080", "[::1]:8080"} {
		if _, err := New(Config{Addr: loop, Store: st, Auth: a}); err != nil {
			t.Fatalf("loopback %q: %v", loop, err)
		}
	}
}

func TestWaitTimeoutLogoutAndProjectDeleteGate(t *testing.T) {
	fx := newServerFx(t)
	tok, csrf := fx.login("admin", "pw-admin-1")
	run := fx.seedRun("p1", "20261216T010101-p1-gggg", "running")
	if rec := fx.do("GET", "/v1/runs/"+run.ID+"/wait?timeout=1", "", fx.adminPAT(), "", ""); rec.Code != http.StatusRequestTimeout {
		t.Fatalf("wait timeout: %d %s", rec.Code, rec.Body.String())
	}
	if rec := fx.doWithCSRF("POST", "/v1/logout", tok, csrf, "", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("logout: %d", rec.Code)
	}
	if rec := fx.do("GET", "/v1/runs?project=p1", tok, "", "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("after logout must be 401, got %d", rec.Code)
	}
	runnerPAT := fx.patFor("p2", "runner")
	if rec := fx.do("DELETE", "/v1/projects/p2", "", runnerPAT, "", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("project delete gate: %d", rec.Code)
	}
	tok2, csrf2 := fx.login("admin", "pw-admin-1")
	if rec := fx.doWithCSRF("DELETE", "/v1/projects/p2", tok2, csrf2, "", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("org admin delete: %d %s", rec.Code, rec.Body.String())
	}
}

func (fx *serverFx) loginCookie() string {
	fx.t.Helper()
	tok, _ := fx.login("admin", "pw-admin-1")
	return tok
}

func (fx *serverFx) seedRunSimple(id, state, status string) {
	fx.t.Helper()
	ctx := context.Background()
	run, _, err := fx.st.CreateRun(ctx, store.CreateRunParams{
		ID: id, Project: "p1", Actor: fx.adminID, Cluster: "c1", PreKey: "pk-" + id,
		TarSHA: testSHA("tar1"), ConfigSHA: testSHA("cfg1"), FlagsJSON: "{}", IdempotencyKey: id, RequestHash: "rh-" + id,
	})
	if err != nil {
		fx.t.Fatal(err)
	}
	if state != "queued" {
		if _, err := fx.st.TransitionRun(ctx, id, "queued", state, run.Epoch); err != nil {
			fx.t.Fatal(err)
		}
	}
	if status != "" {
		_ = fx.st.SetVerdict(ctx, id, []byte(`{"status":"`+status+`"}`))
	}
}

func (fx *serverFx) uiBody(tok string) string {
	fx.t.Helper()
	req := httptest.NewRequest("GET", "/", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
	rec := httptest.NewRecorder()
	fx.s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		fx.t.Fatalf("ui: %d %s", rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

func TestUIRequiresSessionAndShowsRuns(t *testing.T) {
	fx := newServerFx(t)
	id := "20261216T010203-p1-abcd"
	fx.seedRunSimple(id, "done", "passed")
	if rec := fx.do("GET", "/", "", "", "", ""); rec.Code != http.StatusFound {
		t.Fatalf("anon / must redirect, got %d", rec.Code)
	}
	if rec := fx.do("GET", "/static/app.css", "", "", "", ""); rec.Code != http.StatusFound {
		t.Fatalf("anon static must redirect, got %d", rec.Code)
	}
	body := fx.uiBody(fx.loginCookie())
	if !strings.Contains(body, id) || !strings.Contains(body, "passed") {
		t.Fatalf("missing %s or passed in UI body", id)
	}
}

// 登录页是自包含静态页：带样式、有可聚焦表单、不依赖会话；未登录访问必须 200。
// 它不能再退化成裸表单（2026-12-21 之前就是一个没有样式的 <form>）。
func TestLoginPageIsSelfContained(t *testing.T) {
	fx := newServerFx(t)
	rec := fx.do("GET", "/login", "", "", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("login page: %d %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("login content type = %q", ct)
	}
	body := rec.Body.String()
	for _, want := range []string{`<style>`, `id="f"`, `type="password"`, `autocomplete="username"`, `role="alert"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("login page missing %q", want)
		}
	}
	if strings.Contains(body, sessionCookie) {
		t.Fatal("login page must not mention the session cookie")
	}
}

// 组织级 PAT 必须受签发角色上限约束：签发者即使是 admin，viewer token 也只能只读。
func TestOrgPATRoleCeiling(t *testing.T) {
	fx := newServerFx(t)
	_, viewerPAT, err := fx.auth.CreateToken(context.Background(), fx.adminSubject(), "", "viewer", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if rec := fx.do("POST", "/v1/admin/users", "", viewerPAT, "", `{"name":"x","password":"pw12345678","orgRole":"runner"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer org PAT must not create users, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := fx.do("GET", "/v1/audit", "", viewerPAT, "", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer org PAT must not read audit, got %d", rec.Code)
	}
}

// 项目成员被移除后，其已签发的项目 PAT 立即失效。
func TestProjectPATRevokedWhenMemberRemoved(t *testing.T) {
	fx := newServerFx(t)
	ctx := context.Background()
	uid, err := fx.auth.CreateUser(ctx, "dev", "pw-dev-1234", "runner")
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.st.AddMember(ctx, "p1", uid, "admin"); err != nil {
		t.Fatal(err)
	}
	devSub := &auth.Subject{ID: uid, Name: "dev", OrgRole: "runner"}
	_, pat, err := fx.auth.CreateToken(ctx, devSub, "p1", "runner", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if rec := fx.do("GET", "/v1/runs?project=p1", "", pat, "", ""); rec.Code != http.StatusOK {
		t.Fatalf("member token must work, got %d %s", rec.Code, rec.Body.String())
	}
	if err := fx.st.RemoveMember(ctx, "p1", uid); err != nil {
		t.Fatal(err)
	}
	if rec := fx.do("GET", "/v1/runs?project=p1", "", pat, "", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("token must die with membership, got %d", rec.Code)
	}
}

// UI 预渲染必须按项目过滤：viewer(p1) 不得看到 p2 的 run。
func TestUIPrerenderScopedToMembership(t *testing.T) {
	fx := newServerFx(t)
	ctx := context.Background()
	uid, err := fx.auth.CreateUser(ctx, "viewer1", "pw-viewer1", "runner")
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.st.AddMember(ctx, "p1", uid, "viewer"); err != nil {
		t.Fatal(err)
	}
	p1Run := "20261216T010203-p1-iiii"
	p2Run := "20261216T010203-p2-jjjj"
	fx.seedRunSimple(p1Run, "done", "passed")
	// p2 run: seedRunSimple always uses p1; create directly.
	run, _, err := fx.st.CreateRun(ctx, store.CreateRunParams{ID: p2Run, Project: "p2", Actor: fx.adminID,
		Cluster: "c1", PreKey: "pk2", TarSHA: testSHA("tar1"), ConfigSHA: testSHA("cfg1"), FlagsJSON: "{}",
		IdempotencyKey: p2Run, RequestHash: "rh2"})
	if err != nil {
		t.Fatal(err)
	}
	_ = run
	_ = fx.st.SetVerdict(ctx, p2Run, []byte(`{"status":"passed"}`))
	tok, _ := fx.login("viewer1", "pw-viewer1")
	body := fx.uiBody(tok)
	if !strings.Contains(body, p1Run) {
		t.Fatal("viewer must see own project run")
	}
	if strings.Contains(body, p2Run) {
		t.Fatal("viewer must not see other project run")
	}
}

// 匿名认证失败要留痕，但不能被匿名流量无限写库：每个 IP 每分钟至多一行。
func TestAnonymousAuthFailuresAuditRateLimited(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "a.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1781000000, 0)
	s, err := New(Config{Addr: "127.0.0.1:8080", Store: st, Auth: auth.NewLocal(st, nil), Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	hit := func(remote string) {
		req := httptest.NewRequest("GET", "/v1/runs?project=p1", nil)
		req.RemoteAddr = remote
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("want 401, got %d", rec.Code)
		}
	}
	for i := 0; i < 5; i++ {
		hit("203.0.113.9:1111")
	}
	if n, _ := st.CountAudit(ctx, "authenticate"); n != 1 {
		t.Fatalf("5 anonymous hits in one minute must write 1 audit row, got %d", n)
	}
	now = now.Add(2 * time.Minute)
	hit("203.0.113.10:2222")
	if n, _ := st.CountAudit(ctx, "authenticate"); n != 2 {
		t.Fatalf("another IP after the window must add a row, got %d", n)
	}
}

// 只有回环对端（本机反代）才信 X-Forwarded-For，外部直连不能用它换桶。
func TestClientIPTrustsForwardedOnlyFromLoopback(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "203.0.113.5:1234"
	r.Header.Set("X-Forwarded-For", "198.51.100.7")
	if got := clientIP(r); got != "203.0.113.5" {
		t.Fatalf("external peer must ignore XFF, got %q", got)
	}
	// 反代追加模式下最右一项才是反代看到的对端；客户端可控的最左项不能采信。
	r2 := httptest.NewRequest("GET", "/", nil)
	r2.RemoteAddr = "127.0.0.1:1234"
	r2.Header.Set("X-Forwarded-For", "198.51.100.7, 203.0.113.20")
	if got := clientIP(r2); got != "203.0.113.20" {
		t.Fatalf("loopback peer should use the rightmost XFF entry, got %q", got)
	}
	// 最右项不是合法 IP 时不采信 XFF，回退到对端地址。
	r3 := httptest.NewRequest("GET", "/", nil)
	r3.RemoteAddr = "127.0.0.1:1234"
	r3.Header.Set("X-Forwarded-For", "198.51.100.7, not-an-ip")
	if got := clientIP(r3); got != "127.0.0.1" {
		t.Fatalf("invalid rightmost XFF must fall back to peer, got %q", got)
	}
	// 反代用第二行 header 追加时，取最后一行 header 的最后一项（Header.Get 只看第一行）。
	r4 := httptest.NewRequest("GET", "/", nil)
	r4.RemoteAddr = "127.0.0.1:1234"
	r4.Header.Add("X-Forwarded-For", "198.51.100.7")
	r4.Header.Add("X-Forwarded-For", "203.0.113.20")
	if got := clientIP(r4); got != "203.0.113.20" {
		t.Fatalf("must use last XFF header's last entry, got %q", got)
	}
}

// 限流表超限时只淘汰过期/最旧桶，不能把活跃客户端的窗口一起清空。
func TestRateLimiterEvictionKeepsActiveBuckets(t *testing.T) {
	fx := newServerFx(t)
	now := time.Now()
	fx.s.mu.Lock()
	fx.s.rates = map[string][]time.Time{}
	for i := 0; i < 4097; i++ {
		fx.s.rates[fmt.Sprintf("198.51.%d.%d", i/256, i%256)] = []time.Time{now.Add(-2 * time.Minute)}
	}
	active := []time.Time{}
	for i := 0; i < ratePerMinute; i++ {
		active = append(active, now)
	}
	fx.s.rates["203.0.113.9"] = active
	fx.s.mu.Unlock()
	if ok, _ := fx.s.rateAllowed("203.0.113.9"); ok {
		t.Fatal("active client's window was wiped by eviction")
	}
}

// 发布 ci.json 必须校验内容：schemaVersion 不合法、项目不存在都要明确拒绝。
func TestPublishConfigValidates(t *testing.T) {
	fx := newServerFx(t)
	post := func(project, body string) *httptest.ResponseRecorder {
		return fx.do("POST", "/v1/projects/"+project+"/ci-configs", "", fx.projectAdminPAT(project), "", body)
	}
	if rec := post("p1", `{"schemaVersion":1}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad schemaVersion must 400, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := post("p1", `not json`); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid json must 400, got %d", rec.Code)
	}
	if rec := post("nope", validPublishCIConfig()); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown project must 404, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := post("p1", validPublishCIConfig()); rec.Code != http.StatusCreated {
		t.Fatalf("valid config: %d %s", rec.Code, rec.Body.String())
	}
}

func TestPublishConfigRejectsUnrunnableCiJSON(t *testing.T) {
	fx := newServerFx(t)
	rec := fx.do("POST", "/v1/projects/p1/ci-configs", "", fx.projectAdminPAT("p1"), "", `{"schemaVersion":2,"project":"p1"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("incomplete ci.json must 400, got %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "project/repoDir") || !strings.Contains(rec.Body.String(), `"code":"config_rejected"`) {
		t.Fatalf("response must identify the invalid config field: %s", rec.Body.String())
	}
}

func validPublishCIConfig() string {
	return `{"schemaVersion":2,"project":"p1","repoDir":".","source":{"requireClean":false,"allowedDirty":[]},"build":[],"buildGuards":[],"stage":[],"vm":{"template":899,"clone":"linked","network":"default-dhcp","cpu":2,"memoryMiB":4096,"startupTimeout":"8m","stabilityWindow":"60s","vmAgeDeadline":"90m"},"policy":{"maxParallel":1,"keepOnFailure":false,"failureRetain":{"workWindow":"08:00-22:00","workRetain":"60m","idleRetain":"30m"},"retainHardTtl":"2h","runDeadline":"90m","artifactsDir":".","reuse":{"resultCache":true,"maxCacheAgeHours":72,"warmSpare":1,"spareMaxAgeHours":24}},"steps":[]}`
}

func TestDeleteProjectPrunesExpiredUnreferencedSnapshots(t *testing.T) {
	fx := newServerFx(t)
	ctx := context.Background()
	now := time.Now().UTC()
	sourcesDir := filepath.Join(fx.dir, "sources")
	if err := os.MkdirAll(sourcesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	oldUnique := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	youngUnique := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	shared := "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	for _, tc := range []struct {
		sha string
		age time.Duration
	}{
		{oldUnique, 8 * 24 * time.Hour}, {youngUnique, 2 * 24 * time.Hour}, {shared, 8 * 24 * time.Hour},
	} {
		path := filepath.Join(sourcesDir, tc.sha+".tar")
		if err := os.WriteFile(path, []byte("snapshot"), 0o600); err != nil {
			t.Fatal(err)
		}
		mt := now.Add(-tc.age)
		if err := os.Chtimes(path, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range []store.SnapshotRow{
		{Project: "p1", TarSHA: oldUnique, ContentSHA: "c1", Actor: fx.adminID},
		{Project: "p1", TarSHA: youngUnique, ContentSHA: "c2", Actor: fx.adminID},
		{Project: "p1", TarSHA: shared, ContentSHA: "c3", Actor: fx.adminID},
		{Project: "p2", TarSHA: shared, ContentSHA: "c3", Actor: fx.adminID},
	} {
		if err := fx.st.PutSnapshot(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	if rec := fx.do("DELETE", "/v1/projects/p1", "", fx.adminPAT(), "", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete project: %d %s", rec.Code, rec.Body.String())
	}
	for _, tc := range []struct {
		sha  string
		want bool
	}{
		{oldUnique, false}, {youngUnique, true}, {shared, true},
	} {
		_, err := os.Stat(filepath.Join(sourcesDir, tc.sha+".tar"))
		if (err == nil) != tc.want {
			t.Fatalf("snapshot %s exists=%v, want %v (err=%v)", tc.sha, err == nil, tc.want, err)
		}
	}
}

// spec §12.2：容量对全部项目角色可见；§12.1：跨项目默认不可见 ——
// 非组织管理员只能看到自己可读项目的分配行，org admin 看全集群。
func TestCapacityScopedToVisibleProjects(t *testing.T) {
	fx := newServerFx(t)
	ctx := context.Background()
	r1 := fx.seedRun("p1", "20261216T010101-p1-cap1", "running")
	r2 := fx.seedRun("p2", "20261216T010101-p2-cap2", "running")
	if _, err := fx.st.AllocateVMID(ctx, "c1", r1.ID, 900, 999); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.st.AllocateVMID(ctx, "c1", r2.ID, 900, 999); err != nil {
		t.Fatal(err)
	}
	rec := fx.do("GET", "/v1/capacity", "", fx.patFor("p1", "admin"), "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("project admin capacity: %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), r1.ID) {
		t.Fatalf("own-project allocation missing: %s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), r2.ID) {
		t.Fatalf("cross-project allocation leaked: %s", rec.Body.String())
	}
	if rec := fx.do("GET", "/v1/capacity", "", fx.adminPAT(), "", ""); rec.Code != http.StatusOK {
		t.Fatalf("org admin capacity: %d %s", rec.Code, rec.Body.String())
	} else if !strings.Contains(rec.Body.String(), r1.ID) || !strings.Contains(rec.Body.String(), r2.ID) {
		t.Fatalf("org admin must see all allocations: %s", rec.Body.String())
	}
}

func TestHTTPServerTimeoutsAndHeaders(t *testing.T) {
	srv := NewHTTPServer("127.0.0.1:0", http.NotFoundHandler(), nil)
	if srv.ReadHeaderTimeout <= 0 || srv.IdleTimeout <= 0 || srv.ReadTimeout <= 0 {
		t.Fatalf("timeouts unset: %+v", srv)
	}
	fx := newServerFx(t)
	rec := fx.do("GET", "/healthz", "", "", "", "")
	for _, h := range []string{"X-Content-Type-Options", "Referrer-Policy", "X-Frame-Options"} {
		if rec.Header().Get(h) == "" {
			t.Fatalf("missing security header %s", h)
		}
	}
}

// 浏览器登录只拿 HttpOnly cookie；会话令牌不回显到响应体，CLI 通过请求头声明才给。
func TestLoginBodyTokenOnlyForCLI(t *testing.T) {
	fx := newServerFx(t)
	body := `{"name":"admin","password":"pw-admin-1"}`
	rec := fx.raw("POST", "/v1/login", "", "", "", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("login: %d %s", rec.Code, rec.Body.String())
	}
	var out struct{ Token, CSRF string }
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Token != "" {
		t.Fatal("browser login must not echo the session token in the body")
	}
	if out.CSRF == "" {
		t.Fatal("csrf still required in body")
	}
	req := httptest.NewRequest("POST", "/v1/login", strings.NewReader(body))
	req.Header.Set("X-PVE-CI-Client", "cli")
	rec2 := httptest.NewRecorder()
	fx.s.Handler().ServeHTTP(rec2, req)
	var out2 struct{ Token string }
	_ = json.Unmarshal(rec2.Body.Bytes(), &out2)
	if out2.Token == "" {
		t.Fatalf("CLI login needs the token: %d %s", rec2.Code, rec2.Body.String())
	}
}

// 事件出口脱敏后仍必须是合法 JSON（Redact 不能吃掉结构字符）。
func TestEventsStayValidJSONAfterRedaction(t *testing.T) {
	fx := newServerFx(t)
	run := fx.seedRun("p1", "20261216T010101-p1-hhhh", "queued")
	if _, err := fx.st.AppendEvent(context.Background(), store.Event{
		RunID: run.ID, Epoch: run.Epoch, Type: "step",
		Data: []byte(`{"password":"x y","token":"t0k","note":"ok"}`),
	}); err != nil {
		t.Fatal(err)
	}
	rec := fx.do("GET", "/v1/runs/"+run.ID+"/events", "", fx.adminPAT(), "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("events: %d %s", rec.Code, rec.Body.String())
	}
	var out []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("events body is not valid JSON: %v\n%s", err, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, "x y") || strings.Contains(body, "t0k") {
		t.Fatalf("secret leaked: %s", body)
	}
}

// run 摘要里的 verdict 也是出口：错误文本里带的凭据必须同样脱敏。
func TestRunVerdictRedactedAtEgress(t *testing.T) {
	fx := newServerFx(t)
	run := fx.seedRun("p1", "20261216T010101-p1-vvvv", "queued")
	raw := []byte(`{"status":"failed","failureClass":"build_failed","errorKind":"build: PVEAPIToken=root@pam!x=topsecret password=\"hunter2\""}`)
	if err := fx.st.SetVerdict(context.Background(), run.ID, raw); err != nil {
		t.Fatal(err)
	}
	rec := fx.do("GET", "/v1/runs/"+run.ID, "", fx.adminPAT(), "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("get run: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "topsecret") || strings.Contains(rec.Body.String(), "hunter2") {
		t.Fatalf("verdict leaked secret: %s", rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("verdict response invalid JSON: %v\n%s", err, rec.Body.String())
	}
}

// 组织级 PAT 的角色以用户当前组织角色为上限：runner 用户签出的 admin PAT 不能当管理员用。
func TestOrgPATRoleCappedByCurrentOrgRole(t *testing.T) {
	fx := newServerFx(t)
	ctx := context.Background()
	if err := fx.st.CreateUserRow(ctx, "ua", "UA", "h", "admin"); err != nil {
		t.Fatal(err)
	}
	sub := &auth.Subject{ID: "ua", Name: "UA", OrgRole: "admin"}
	_, plain, err := fx.auth.CreateToken(ctx, sub, "", "admin", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if rec := fx.do("GET", "/v1/audit", "", plain, "", ""); rec.Code != http.StatusOK {
		t.Fatalf("admin org PAT must pass admin gate, got %d", rec.Code)
	}
	// 用户被降为 runner 后，旧的组织级 admin PAT 立即降权。
	if err := fx.st.SetUserOrgRole(ctx, "ua", "runner"); err != nil {
		t.Fatal(err)
	}
	if rec := fx.do("GET", "/v1/audit", "", plain, "", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("demoted user's org PAT must not pass admin gate, got %d", rec.Code)
	}
	// 项目级动作同样受限：降级后不能发布配置、管理成员。
	if rec := fx.do("POST", "/v1/projects/p1/ci-configs", "", plain, "", `{"schemaVersion":2}`); rec.Code != http.StatusForbidden {
		t.Fatalf("demoted org PAT must not publish config, got %d", rec.Code)
	}
	if rec := fx.do("POST", "/v1/projects/p1/members", "", plain, "", `{"userId":"x","role":"admin"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("demoted org PAT must not manage members, got %d", rec.Code)
	}
}

func TestSnapshotPathEscapeCode(t *testing.T) {
	fx := newServerFx(t)
	tok, csrf := fx.login("admin", "pw-admin-1")
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Name: "../evil.txt", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg})
	_, _ = tw.Write([]byte("x"))
	_ = tw.Close()
	req := httptest.NewRequest("POST", "/v1/source-snapshots", bytes.NewReader(buf.Bytes()))
	req.Header.Set("Content-Type", "application/x-tar")
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
	req.Header.Set("X-CSRF-Token", csrf)
	req.Header.Set("X-Project", "p1")
	rec := httptest.NewRecorder()
	fx.s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"code":"path_escape"`) {
		t.Fatalf("path escape: %d %s", rec.Code, rec.Body.String())
	}
}

// 项目级 PAT 的角色是硬上限：admin 签发的 viewer 项目 PAT 不得写配置/加成员/签令牌/提 run。
func TestProjectPATRoleIsHardCeiling(t *testing.T) {
	fx := newServerFx(t)
	viewer := fx.patFor("p1", "viewer")
	cases := []struct {
		method, path, body string
	}{
		{"POST", "/v1/projects/p1/ci-configs", `{"schemaVersion":2,"project":"p1","repoDir":".","build":[],"stage":[]}`},
		{"POST", "/v1/projects/p1/members", `{"userId":"u_x","role":"admin"}`},
		{"POST", "/v1/projects/p1/tokens", `{"role":"admin"}`},
		{"POST", "/v1/runs", fx.submitBody(false)},
	}
	for _, c := range cases {
		rec := fx.do(c.method, c.path, "", viewer, "k-"+c.path, c.body)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s with viewer PAT: %d %s", c.method, c.path, rec.Code, rec.Body.String())
		}
	}
}

// 出口 JSON 必须是 camelCase（UI 与 CLI 都按 id/projectId/role 读），
// 且令牌哈希绝不能出现在任何响应里。
func TestAPIJSONIsCamelCaseAndHidesSecrets(t *testing.T) {
	fx := newServerFx(t)
	admin := fx.adminPAT()
	_ = fx.patFor("p1", "runner")
	if err := fx.st.AddMember(context.Background(), "p1", fx.adminID, "admin"); err != nil {
		t.Fatal(err)
	}

	rec := fx.do("GET", "/v1/admin/tokens", "", admin, "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("tokens: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, "SecretHash") || strings.Contains(body, "secretHash") || strings.Contains(body, "Sha256") {
		t.Fatalf("token response must not expose hashes: %s", body)
	}
	var toks []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &toks); err != nil || len(toks) == 0 {
		t.Fatalf("tokens json: %v %s", err, body)
	}
	for _, k := range []string{"id", "projectId", "subject", "role"} {
		if _, ok := toks[0][k]; !ok {
			t.Fatalf("token field %q missing (camelCase required): %s", k, body)
		}
	}

	rec = fx.do("GET", "/v1/projects", "", admin, "", "")
	var projects []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &projects); err != nil || len(projects) == 0 {
		t.Fatalf("projects json: %v %s", err, rec.Body.String())
	}
	if _, ok := projects[0]["id"]; !ok {
		t.Fatalf("project must use camelCase id: %s", rec.Body.String())
	}

	rec = fx.do("GET", "/v1/projects/p1/members", "", admin, "", "")
	var members []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &members); err != nil || len(members) == 0 {
		t.Fatalf("members json: %v %s", err, rec.Body.String())
	}
	if _, ok := members[0]["userId"]; !ok {
		t.Fatalf("member must use camelCase userId: %s", rec.Body.String())
	}

	rec = fx.do("GET", "/v1/clusters", "", admin, "", "")
	var clusters []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &clusters); err != nil || len(clusters) == 0 {
		t.Fatalf("clusters json: %v %s", err, rec.Body.String())
	}
	if _, ok := clusters[0]["node"]; !ok {
		t.Fatalf("cluster must use camelCase node: %s", rec.Body.String())
	}

	rec = fx.do("GET", "/v1/audit", "", admin, "", "")
	var audit []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &audit); err != nil || len(audit) == 0 {
		t.Fatalf("audit json: %v %s", err, rec.Body.String())
	}
	for _, k := range []string{"at", "actor", "action", "target", "result"} {
		if _, ok := audit[0][k]; !ok {
			t.Fatalf("audit field %q missing: %s", k, rec.Body.String())
		}
	}
}

// epoch 2 的 seq 从 1 重新开始：after 游标必须携带 epoch，否则接管后的事件永远读不到。
func TestEventsCursorIncludesEpoch(t *testing.T) {
	fx := newServerFx(t)
	run := fx.seedRun("p1", "20261216T010101-p1-epoc", "queued")
	ctx := context.Background()
	if _, err := fx.st.AppendEvent(ctx, store.Event{RunID: run.ID, Epoch: run.Epoch,
		Type: "step", Data: []byte(`{"phase":"before"}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.st.AppendEvent(ctx, store.Event{RunID: run.ID, Epoch: run.Epoch + 1,
		Type: "step", Data: []byte(`{"phase":"after"}`)}); err != nil {
		t.Fatal(err)
	}
	rec := fx.do("GET", "/v1/runs/"+run.ID+"/events?epoch="+strconv.Itoa(int(run.Epoch))+"&after=1", "", fx.adminPAT(), "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("events: %d %s", rec.Code, rec.Body.String())
	}
	var out []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || out[0]["epoch"] != float64(run.Epoch+1) {
		t.Fatalf("cursor must return epoch-2 event: %s", rec.Body.String())
	}
}

// 活动 run 尚在的 project 不能删除：删除会留下无主 run，队列/恢复都失去项目配置来源。
func TestDeleteProjectWithActiveRunRefused(t *testing.T) {
	fx := newServerFx(t)
	run := fx.seedRun("p1", "20261216T010101-p1-delp", "running")
	rec := fx.do("DELETE", "/v1/projects/p1", "", fx.adminPAT(), "", "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("delete with active run = %d %s, want 409", rec.Code, rec.Body.String())
	}
	if _, err := fx.st.GetRun(context.Background(), run.ID); err != nil {
		t.Fatalf("run must remain: %v", err)
	}
	if _, err := fx.st.GetProject(context.Background(), "p1"); err != nil {
		t.Fatalf("project must remain: %v", err)
	}
}

// 归档读取也要守住 namespace：verdict.archive 必须落在 StateDir 内且符合 GC 认的
// 归档叶子布局（<project>/<YYYY>/<MM>/<DD>/<runID>）；".." 或形状不对一律视为无归档，
// 否则 artifacts 接口会把状态目录外的树打包出去。
func TestArchiveDirRejectsNonCanonicalArchive(t *testing.T) {
	fx := newServerFx(t)
	run := &store.Run{ID: "20261216T010101-p1-eeee", Project: "p1", VerdictJSON: []byte(`{"archive":".."}`)}
	if dir, ok := fx.s.archiveDir(run); ok {
		t.Fatalf("archive \"..\" must be rejected, got %q", dir)
	}
	// 形状不对（缺日期段）的已存在目录同样不认。
	shortRel := "p1/20261216/" + run.ID
	if err := os.MkdirAll(filepath.Join(fx.dir, filepath.FromSlash(shortRel), "steps"), 0o700); err != nil {
		t.Fatal(err)
	}
	run2 := &store.Run{ID: run.ID, Project: "p1", VerdictJSON: []byte(`{"archive":"` + shortRel + `"}`)}
	if dir, ok := fx.s.archiveDir(run2); ok {
		t.Fatalf("non-canonical archive must be rejected, got %q", dir)
	}
	// 合法布局且已封存仍要认得（未封存目录可能正在写入，checksums 不完整）。
	goodRel := "p1/2026/12/16/" + run.ID
	if err := os.MkdirAll(filepath.Join(fx.dir, filepath.FromSlash(goodRel), "steps"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := archive.Seal(filepath.Join(fx.dir, filepath.FromSlash(goodRel))); err != nil {
		t.Fatal(err)
	}
	run3 := &store.Run{ID: run.ID, Project: "p1", VerdictJSON: []byte(`{"archive":"` + goodRel + `"}`)}
	if dir, ok := fx.s.archiveDir(run3); !ok || !strings.HasSuffix(filepath.ToSlash(dir), goodRel) {
		t.Fatalf("canonical archive must be accepted, got %q ok=%v", dir, ok)
	}
}

// 归档首段必须是 run 自己的项目：同一 run id 出现在别的项目目录下也不认（跨项目读证据）。
func TestArchiveDirRejectsForeignProjectSegment(t *testing.T) {
	fx := newServerFx(t)
	run := &store.Run{ID: "20261216T010101-p1-eeee", Project: "p1"}
	foreignRel := "p2/2026/12/16/" + run.ID
	if err := os.MkdirAll(filepath.Join(fx.dir, filepath.FromSlash(foreignRel), "steps"), 0o700); err != nil {
		t.Fatal(err)
	}
	run.VerdictJSON = []byte(`{"archive":"` + foreignRel + `"}`)
	if dir, ok := fx.s.archiveDir(run); ok {
		t.Fatalf("foreign project archive must be rejected, got %q", dir)
	}
}

// HTTP 日志/归档出口必须与 CLI logs 同口径校验 checksums：归档被篡改时
// 不能照常 200 把内容发出去（此前只有 CLI 校验）。
func TestArchiveEndpointsVerifyChecksums(t *testing.T) {
	fx := newServerFx(t)
	r := fx.completedRunWithArchive("hello")
	run, err := fx.st.GetRun(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	dir, ok := fx.s.archiveDir(run)
	if !ok {
		t.Fatal("archive missing")
	}
	if err := os.WriteFile(filepath.Join(dir, "steps", "s1.log"), []byte("tampered\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if rec := fx.do("GET", "/v1/runs/"+r+"/logs/s1", "", fx.adminPAT(), "", ""); rec.Code != http.StatusConflict {
		t.Fatalf("tampered log must be 409, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := fx.do("GET", "/v1/runs/"+r+"/artifacts/1", "", fx.adminPAT(), "", ""); rec.Code != http.StatusConflict {
		t.Fatalf("tampered archive must be 409, got %d %s", rec.Code, rec.Body.String())
	}
}

// 请求一个归档里从未写过的步骤日志是 404，不是 409：把"没找到"报成"归档损坏"
// 会让排障的人去查篡改，方向完全错了。
func TestMissingLogStepIsNotFound(t *testing.T) {
	fx := newServerFx(t)
	r := fx.completedRunWithArchive("hello")
	if rec := fx.do("GET", "/v1/runs/"+r+"/logs/nosuch", "", fx.adminPAT(), "", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("missing log step must be 404, got %d %s", rec.Code, rec.Body.String())
	}
}

// 500 响应不得回显存储层/文件系统原始错误文本（路径、权限、SQL 片段等实现细节）。
func TestInternalErrorDoesNotLeakStoreDetails(t *testing.T) {
	fx := newServerFx(t)
	r := fx.completedRunWithArchive("x")
	run, err := fx.st.GetRun(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	dir, ok := fx.s.archiveDir(run)
	if !ok {
		t.Fatal("archive missing")
	}
	logPath := filepath.Join(dir, "steps", "s1.log")
	if err := os.Chmod(logPath, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(logPath, 0o600) })
	rec := fx.do("GET", "/v1/runs/"+r+"/artifacts/1", "", fx.adminPAT(), "", "")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("want 500, got %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, leak := range []string{"permission denied", "s1.log", dir, "open"} {
		if strings.Contains(strings.ToLower(body), strings.ToLower(leak)) {
			t.Fatalf("500 response leaks raw error detail %q: %s", leak, body)
		}
	}
	var out struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Code != "internal" || out.Message != "internal error" {
		t.Fatalf("unexpected error body: %+v", out)
	}
}

// 登录接口防 login CSRF：跨站 Origin/Referer 一律 403 且不发 Set-Cookie；同源与无头 CLI 放行。
func TestLoginRejectsCrossOrigin(t *testing.T) {
	fx := newServerFx(t)
	body := `{"name":"admin","password":"pw-admin-1"}`
	post := func(origin, referer string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/v1/login", strings.NewReader(body))
		req.Host = "ci.example.test"
		req.TLS = &tls.ConnectionState{} // 模拟 https 部署：Origin/Referer 的 https 才与之同协议
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if referer != "" {
			req.Header.Set("Referer", referer)
		}
		rec := httptest.NewRecorder()
		fx.s.Handler().ServeHTTP(rec, req)
		return rec
	}
	for _, tc := range []struct{ name, origin, referer string }{
		{"cross-origin", "https://evil.example", ""},
		{"null-origin", "null", ""},
		{"cross-referer", "", "https://evil.example/form"},
	} {
		rec := post(tc.origin, tc.referer)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s: want 403, got %d %s", tc.name, rec.Code, rec.Body.String())
		}
		if sc := rec.Header().Get("Set-Cookie"); sc != "" {
			t.Fatalf("%s: rejected login must not set cookie: %s", tc.name, sc)
		}
	}
	if rec := post("https://ci.example.test", ""); rec.Code != http.StatusOK {
		t.Fatalf("same-origin login must pass: %d %s", rec.Code, rec.Body.String())
	}
	if rec := post("", "https://ci.example.test/login"); rec.Code != http.StatusOK {
		t.Fatalf("same-host referer login must pass: %d %s", rec.Code, rec.Body.String())
	}
	if rec := post("", ""); rec.Code != http.StatusOK {
		t.Fatalf("headerless cli login must pass: %d %s", rec.Code, rec.Body.String())
	}
}

// 项目成员关系是权限的唯一事实来源（spec §12.1）：org runner 被显式降为该项目 viewer 后，
// 项目内提交必须被拒；成员角色升回 runner 才恢复。组织角色不得越过成员关系授权。
func TestProjectMembershipIsPermissionCeiling(t *testing.T) {
	fx := newServerFx(t)
	ctx := context.Background()
	u, err := fx.st.GetUserByName(ctx, "runner")
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.st.PutSnapshot(ctx, store.SnapshotRow{Project: "p1", TarSHA: testSHA("tar2"), ContentSHA: "content2", Actor: u.ID, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := fx.st.AddMember(ctx, "p1", u.ID, "viewer"); err != nil {
		t.Fatal(err)
	}
	tok, csrf := fx.login("runner", "pw-runner1")
	if rec := fx.doWithCSRF("GET", "/v1/runs?project=p1", tok, csrf, "", ""); rec.Code != http.StatusOK {
		t.Fatalf("viewer must read runs: %d %s", rec.Code, rec.Body.String())
	}
	body := fmt.Sprintf(`{"project":"p1","tarSha":%q,"configSha":%q,"flags":{}}`, testSHA("tar2"), testSHA("cfg1"))
	rec := fx.doWithCSRF("POST", "/v1/runs", tok, csrf, "k-ceiling", body)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "submit_run role required") {
		t.Fatalf("project viewer must be denied submit despite org runner: %d %s", rec.Code, rec.Body.String())
	}
	if err := fx.st.AddMember(ctx, "p1", u.ID, "runner"); err != nil {
		t.Fatal(err)
	}
	if rec := fx.doWithCSRF("POST", "/v1/runs", tok, csrf, "k-ceiling-2", body); rec.Code != http.StatusAccepted {
		t.Fatalf("project runner must submit: %d %s", rec.Code, rec.Body.String())
	}
}

// 组织级 PAT 不是成员关系的豁免：非 admin 的组织级 PAT 仍以项目成员关系为准（spec §12.1）。
func TestOrgPATRequiresProjectMembership(t *testing.T) {
	fx := newServerFx(t)
	ctx := context.Background()
	if err := fx.st.CreateUserRow(ctx, "urunner", "UR", "h", "admin"); err != nil {
		t.Fatal(err)
	}
	sub := &auth.Subject{ID: "urunner", Name: "UR", OrgRole: "admin"}
	_, orgPAT, err := fx.auth.CreateToken(ctx, sub, "", "runner", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	// 用户被降为 runner：此时它持有的是一枚 runner 组织级 PAT，且不是 p1/p2 成员。
	if err := fx.st.SetUserOrgRole(ctx, "urunner", "runner"); err != nil {
		t.Fatal(err)
	}
	if rec := fx.do("GET", "/v1/runs?project=p1", "", orgPAT, "", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("org PAT without membership must be denied: %d %s", rec.Code, rec.Body.String())
	}
	if rec := fx.do("GET", "/v1/projects", "", orgPAT, "", ""); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"p1"`) {
		t.Fatalf("org PAT without membership must not list p1: %d %s", rec.Code, rec.Body.String())
	}
	if err := fx.st.AddMember(ctx, "p1", "urunner", "runner"); err != nil {
		t.Fatal(err)
	}
	if rec := fx.do("GET", "/v1/runs?project=p1", "", orgPAT, "", ""); rec.Code != http.StatusOK {
		t.Fatalf("org PAT with membership must work: %d %s", rec.Code, rec.Body.String())
	}
	if rec := fx.do("GET", "/v1/runs?project=p2", "", orgPAT, "", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("org PAT must stay scoped to member projects: %d %s", rec.Code, rec.Body.String())
	}
}

// 最后一名项目 admin 不能直接移除或降级（spec §12.4），org admin 可强制接管。
func TestLastProjectAdminProtected(t *testing.T) {
	fx := newServerFx(t)
	ctx := context.Background()
	solo, err := fx.auth.CreateUser(ctx, "solo", "pw-solo-1234", "runner")
	if err != nil {
		t.Fatal(err)
	}
	helper, err := fx.auth.CreateUser(ctx, "helper", "pw-helper-123", "runner")
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.st.AddMember(ctx, "p1", solo, "admin"); err != nil {
		t.Fatal(err)
	}
	soloSub := &auth.Subject{ID: solo, Name: "solo", OrgRole: "runner"}
	_, soloPAT, err := fx.auth.CreateToken(ctx, soloSub, "p1", "admin", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if rec := fx.do("DELETE", "/v1/projects/p1/members/"+solo, "", soloPAT, "", ""); rec.Code != http.StatusConflict {
		t.Fatalf("last admin removal must be refused with 409: %d %s", rec.Code, rec.Body.String())
	}
	if rec := fx.do("POST", "/v1/projects/p1/members", "", soloPAT, "", fmt.Sprintf(`{"userId":%q,"role":"viewer"}`, solo)); rec.Code != http.StatusConflict {
		t.Fatalf("last admin demotion must be refused with 409: %d %s", rec.Code, rec.Body.String())
	}
	// 先转移：加第二名 admin 后可移除自己。
	if rec := fx.do("POST", "/v1/projects/p1/members", "", soloPAT, "", fmt.Sprintf(`{"userId":%q,"role":"admin"}`, helper)); rec.Code != http.StatusOK {
		t.Fatalf("add admin: %d %s", rec.Code, rec.Body.String())
	}
	if rec := fx.do("DELETE", "/v1/projects/p1/members/"+solo, "", soloPAT, "", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("removing admin after transfer must succeed: %d %s", rec.Code, rec.Body.String())
	}
	// 剩下 helper 是最后一名 admin：org admin 可强制接管移除。
	if rec := fx.do("DELETE", "/v1/projects/p1/members/"+helper, "", fx.adminPAT(), "", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("org admin force removal must succeed: %d %s", rec.Code, rec.Body.String())
	}
}

// 项目 PAT 的成员关系被移除后，GET /v1/projects 不得再列出该项目。
func TestProjectPATListsOnlyMemberProjects(t *testing.T) {
	fx := newServerFx(t)
	ctx := context.Background()
	uid, err := fx.auth.CreateUser(ctx, "devp", "pw-devp-1234", "runner")
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.st.AddMember(ctx, "p1", uid, "admin"); err != nil {
		t.Fatal(err)
	}
	devSub := &auth.Subject{ID: uid, Name: "devp", OrgRole: "runner"}
	_, pat, err := fx.auth.CreateToken(ctx, devSub, "p1", "admin", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if rec := fx.do("GET", "/v1/projects", "", pat, "", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"p1"`) {
		t.Fatalf("member project PAT must list p1: %d %s", rec.Code, rec.Body.String())
	}
	if err := fx.st.RemoveMember(ctx, "p1", uid); err != nil {
		t.Fatal(err)
	}
	if rec := fx.do("GET", "/v1/projects", "", pat, "", ""); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"p1"`) {
		t.Fatalf("detached project PAT must not list p1: %d %s", rec.Code, rec.Body.String())
	}
}

// 上传含固定模式密钥的快照必须返回 spec §1291 规定的 400 secret_detected，而不是 invalid_snapshot。
func TestSnapshotSecretDetectedCode(t *testing.T) {
	fx := newServerFx(t)
	tok, csrf := fx.login("admin", "pw-admin-1")
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	body := []byte("PVEAPIToken=root@pam!ci=01234567-89ab-cdef-0123-456789abcdef\n")
	_ = tw.WriteHeader(&tar.Header{Name: "deploy/secret.txt", Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg})
	_, _ = tw.Write(body)
	_ = tw.Close()
	req := httptest.NewRequest("POST", "/v1/source-snapshots", bytes.NewReader(buf.Bytes()))
	req.Header.Set("Content-Type", "application/x-tar")
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
	req.Header.Set("X-CSRF-Token", csrf)
	req.Header.Set("X-Project", "p1")
	rec := httptest.NewRecorder()
	fx.s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"code":"secret_detected"`) {
		t.Fatalf("secret upload: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "01234567-89ab") {
		t.Fatalf("secret echoed back: %s", rec.Body.String())
	}
}

// 未创建的项目不能写成员/令牌，也不能被静默 204 删除：一律 404，且不留下孤儿行。
func TestUnknownProjectRejected(t *testing.T) {
	fx := newServerFx(t)
	ctx := context.Background()
	admin := fx.adminPAT()
	if rec := fx.do("POST", "/v1/projects/ghost/members", "", admin, "", `{"userId":"u_x","role":"admin"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("addMember on unknown project: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := fx.st.ProjectRole(ctx, "u_x", "ghost"); err == nil {
		t.Fatal("orphan member row created for unknown project")
	}
	if rec := fx.do("POST", "/v1/projects/ghost/tokens", "", admin, "", `{"role":"admin"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("create token on unknown project: %d %s", rec.Code, rec.Body.String())
	}
	if rec := fx.do("GET", "/v1/projects/ghost/tokens", "", admin, "", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("list tokens on unknown project: %d %s", rec.Code, rec.Body.String())
	}
	if rec := fx.do("DELETE", "/v1/projects/ghost", "", admin, "", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("delete unknown project: %d %s", rec.Code, rec.Body.String())
	}
}

// 客户端错误不得回显 worker/store 内部错误文本；非法项目 slug 在入口被拦下。
func TestSubmitBadProjectNoRawError(t *testing.T) {
	fx := newServerFx(t)
	admin := fx.adminPAT()
	rec := fx.do("POST", "/v1/runs", "", admin, "k-bad-slug", fmt.Sprintf(`{"project":"Bad Slug!","tarSha":%q,"configSha":%q}`, testSHA("tar1"), testSHA("cfg1")))
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), `"code":"bad_project"`) {
		t.Fatalf("bad project slug: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "worker:") {
		t.Fatalf("internal worker text leaked: %s", rec.Body.String())
	}
}

// ci.json 模板与控制面配置不一致 → 422 config_template_mismatch（别等 clone 期才 ErrTokenInvalid）。
func TestSubmitConfigTemplateMismatchIs422(t *testing.T) {
	fx := newServerFx(t)
	ctx := context.Background()
	if err := fx.st.PutCIConfig(ctx, "p1", testSHA("cfg-mismatch"), "2", []byte(`{"schemaVersion":2,"vm":{"template":950}}`)); err != nil {
		t.Fatal(err)
	}
	admin := fx.adminPAT()
	rec := fx.do("POST", "/v1/runs", "", admin, "k-tpl",
		fmt.Sprintf(`{"project":"p1","tarSha":%q,"configSha":%q,"flags":{}}`, testSHA("tar1"), testSHA("cfg-mismatch")))
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), `"code":"config_template_mismatch"`) {
		t.Fatalf("template mismatch: %d %s", rec.Code, rec.Body.String())
	}
}

// flags 是外部输入：未知键/坏 JSON 是客户端错误（422），不能折成 500 submit_failed，
// 也不能把 worker 的原始错误文本回显。
func TestSubmitBadFlagsIs422(t *testing.T) {
	fx := newServerFx(t)
	admin := fx.adminPAT()
	rec := fx.do("POST", "/v1/runs", "", admin, "k-bad-flags", fmt.Sprintf(`{"project":"p1","tarSha":%q,"configSha":%q,"flags":{"norestart":true}}`, testSHA("tar1"), testSHA("cfg1")))
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), `"code":"bad_flags"`) {
		t.Fatalf("bad flags: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "worker:") {
		t.Fatalf("internal worker text leaked: %s", rec.Body.String())
	}
}

// 重名用户必须 409 user_exists，不泄露 SQLite 约束文本。
func TestDuplicateUserNoSchemaLeak(t *testing.T) {
	fx := newServerFx(t)
	admin := fx.adminPAT()
	body := `{"name":"dup","password":"pw-dup-12345","orgRole":"runner"}`
	if rec := fx.do("POST", "/v1/admin/users", "", admin, "", body); rec.Code != http.StatusCreated {
		t.Fatalf("create user: %d %s", rec.Code, rec.Body.String())
	}
	rec := fx.do("POST", "/v1/admin/users", "", admin, "", body)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"code":"user_exists"`) {
		t.Fatalf("duplicate user: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(strings.ToLower(rec.Body.String()), "constraint") {
		t.Fatalf("schema text leaked: %s", rec.Body.String())
	}
}

// login CSRF 校验对默认端口等价：Origin 带 :443 与 Host 不带端口视为同源。
func TestLoginOriginDefaultPortMatches(t *testing.T) {
	fx := newServerFx(t)
	post := func(origin, referer string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "https://ci.example.test/v1/login", strings.NewReader(`{"name":"admin","password":"pw-admin-1"}`))
		req.Host = "ci.example.test"
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if referer != "" {
			req.Header.Set("Referer", referer)
		}
		rec := httptest.NewRecorder()
		fx.s.Handler().ServeHTTP(rec, req)
		return rec
	}
	if rec := post("https://ci.example.test:443", ""); rec.Code != http.StatusOK {
		t.Fatalf("default-port origin must match host: %d %s", rec.Code, rec.Body.String())
	}
	if rec := post("https://ci.example.test", ""); rec.Code != http.StatusOK {
		t.Fatalf("plain origin must match host: %d %s", rec.Code, rec.Body.String())
	}
	if rec := post("https://ci.example.test:8443", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("other port origin must be rejected: %d %s", rec.Code, rec.Body.String())
	}
	if rec := post("https://evil.example.test", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin must be rejected: %d %s", rec.Code, rec.Body.String())
	}
}

// 500 详情脱敏后写进可注入的轮转日志 writer（生产为 server.log），响应体固定 internal error。
func TestInternalErrLoggedRedactedToConfiguredWriter(t *testing.T) {
	fx := newServerFx(t)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/v1/runs?token=PVEAPIToken=root@pam!leak=abc", nil)
	req.Host = "ci.example.test"
	fx.s.internalErrCode(rec, req, "listRuns", "internal", errors.New("open /var/lib/pve-ci/state.db: PVEAPIToken=root@pam!leak=abc"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status: %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "state.db") || strings.Contains(rec.Body.String(), "root@pam") {
		t.Fatalf("response leaked internals: %s", rec.Body.String())
	}
	line := fx.logBuf.String()
	if !strings.Contains(line, "listRuns") {
		t.Fatalf("op not logged to configured writer: %q", line)
	}
	if strings.Contains(line, "root@pam!leak") {
		t.Fatalf("secret not redacted in log: %q", line)
	}
}

// P2-1：maxSourceBytes 来自配置（此前写死 256MiB 常量，config 里改了不生效）。
func TestSnapshotLimitFromConfig(t *testing.T) {
	const limit = int64(1 << 20)
	fx := newServerFx(t, func(c *Config) { c.MaxSourceBytes = limit })
	tok, csrf := fx.login("admin", "pw-admin-1")
	req := httptest.NewRequest("POST", "/v1/source-snapshots", bytes.NewReader([]byte("x")))
	req.Header.Set("Content-Type", "application/x-tar")
	req.Header.Set("X-Project", "p1")
	req.Header.Set("X-CSRF-Token", csrf)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
	req.ContentLength = limit + 1
	rec := httptest.NewRecorder()
	fx.s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("upload %d bytes with limit %d: %d %s, want 413", req.ContentLength, limit, rec.Code, rec.Body.String())
	}
}

// 超限请求体必须 413（不是静默截断后报 "invalid JSON"）：截断的 ci.json/请求体
// 会被当成格式错误，客户端修错方向。
func TestOversizedBodiesAre413(t *testing.T) {
	fx := newServerFx(t)
	admin := fx.adminPAT()
	big := strings.Repeat("x", (1<<20)+10)
	rec := fx.do("POST", "/v1/projects/p1/ci-configs", "", fx.projectAdminPAT("p1"), "", big)
	if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "config_too_large") {
		t.Fatalf("oversized ci.json: %d %s", rec.Code, rec.Body.String())
	}
	bigRun := strings.Repeat("x", (4<<20)+10)
	rec = fx.do("POST", "/v1/runs", "", admin, "k-big", bigRun)
	if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "body_too_large") {
		t.Fatalf("oversized submit body: %d %s", rec.Code, rec.Body.String())
	}
	rec = fx.do("POST", "/v1/admin/users", "", admin, "", `{"name":"`+strings.Repeat("x", (4<<20)+10))
	if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "body_too_large") {
		t.Fatalf("oversized JSON body: %d %s", rec.Code, rec.Body.String())
	}
}

// events 必须有分页上限：无上限时一个事件很多的 run 会把整段事件流读进内存并原样下发。
func TestEventsPagination(t *testing.T) {
	fx := newServerFx(t)
	ctx := context.Background()
	run := fx.seedRun("p1", "20261216T010101-p1-evt1", "running")
	for i := 1; i <= 5; i++ {
		if _, err := fx.st.AppendEvent(ctx, store.Event{RunID: run.ID, Epoch: 1, Type: "log", Data: []byte(`{"i":` + strconv.Itoa(i) + `}`)}); err != nil {
			t.Fatal(err)
		}
	}
	admin := fx.adminPAT()
	rec := fx.do("GET", "/v1/runs/"+run.ID+"/events?limit=2", "", admin, "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("events: %d %s", rec.Code, rec.Body.String())
	}
	var evs []struct {
		Seq int64 `json:"seq"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &evs); err != nil || len(evs) != 2 {
		t.Fatalf("page 1: %d events %v (%s)", len(evs), err, rec.Body.String())
	}
	if next := rec.Header().Get("X-Next-After"); next != strconv.FormatInt(evs[1].Seq, 10) {
		t.Fatalf("X-Next-After = %q, want %d", next, evs[1].Seq)
	}
	rec = fx.do("GET", "/v1/runs/"+run.ID+"/events?limit=2&after="+rec.Header().Get("X-Next-After"), "", admin, "", "")
	if err := json.Unmarshal(rec.Body.Bytes(), &evs); err != nil || len(evs) != 2 {
		t.Fatalf("page 2: %d events (%s)", len(evs), rec.Body.String())
	}
	// 最后一页没有更多：不带 X-Next-After。
	rec = fx.do("GET", "/v1/runs/"+run.ID+"/events?limit=2&after="+rec.Header().Get("X-Next-After"), "", admin, "", "")
	if err := json.Unmarshal(rec.Body.Bytes(), &evs); err != nil || len(evs) != 1 {
		t.Fatalf("page 3: %d events (%s)", len(evs), rec.Body.String())
	}
	if next := rec.Header().Get("X-Next-After"); next != "" {
		t.Fatalf("last page must not advertise a next cursor: %q", next)
	}
	if rec := fx.do("GET", "/v1/runs/"+run.ID+"/events?limit=0", "", admin, "", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("limit=0 must be 400, got %d", rec.Code)
	}
	if rec := fx.do("GET", "/v1/runs/"+run.ID+"/events?limit=999999", "", admin, "", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("limit over max must be 400, got %d", rec.Code)
	}
}

// 大文件（>4MiB）走临时文件流式脱敏：内容仍脱敏、摘要仍与目录一致。
func TestArtifactLargeFileStreamedRedacted(t *testing.T) {
	fx := newServerFx(t)
	r := fx.completedRunWithArchive("small")
	run, err := fx.st.GetRun(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	dir, ok := fx.s.archiveDir(run)
	if !ok {
		t.Fatal("archive missing")
	}
	// 追加一个 5MiB 日志（含内网地址），重新封存。
	// 调小内存阈值，让这个文件走临时文件流式路径（词边界要留空格，否则 IP 粘在字里不构成独立 token）。
	oldCap := artifactMemoryCap
	artifactMemoryCap = 1024
	t.Cleanup(func() { artifactMemoryCap = oldCap })
	big := strings.Repeat("payload 192.0.2.19 line\n", 100)
	if err := os.WriteFile(filepath.Join(dir, "steps", "big.log"), []byte(big), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := archive.Seal(dir); err != nil {
		t.Fatal(err)
	}
	resp := fx.do("GET", "/v1/runs/"+r+"/artifacts/1", "", fx.adminPAT(), "", "")
	if resp.Code != http.StatusOK {
		t.Fatalf("artifact: %d %s", resp.Code, resp.Body.String())
	}
	body := resp.Body.String()
	if strings.Contains(body, "192.0.2.19") {
		t.Fatal("large file leaked internal address")
	}
	if got := resp.Header().Get("X-Archive-SHA256"); got != fx.archiveSHA(r) {
		t.Fatalf("archive sha = %q, want %q", got, fx.archiveSHA(r))
	}
}

// 集群清单是全局基础设施元数据：非组织管理员不能读。
func TestClustersRequireOrgAdmin(t *testing.T) {
	fx := newServerFx(t)
	runner := fx.patFor("p1", "runner")
	if rec := fx.do("GET", "/v1/clusters", "", runner, "", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("runner clusters: %d %s", rec.Code, rec.Body.String())
	}
	if rec := fx.do("GET", "/v1/clusters", "", fx.adminPAT(), "", ""); rec.Code != http.StatusOK {
		t.Fatalf("admin clusters: %d", rec.Code)
	}
}

// 项目管理员可以看本项目的审计；全局审计仍只对 org admin。
func TestAuditProjectScope(t *testing.T) {
	fx := newServerFx(t)
	ctx := context.Background()
	r1 := fx.seedRun("p1", "20261216T010101-p1-aud1", "queued")
	_ = fx.seedRun("p2", "20261216T010101-p2-aud2", "queued")
	_ = fx.st.AppendAudit(ctx, "u1", "submit_run", r1.ID, "ok", nil)
	_ = fx.st.AppendAudit(ctx, "u1", "submit_run", "20261216T010101-p2-aud2", "ok", nil)
	p1admin := fx.patFor("p1", "admin")
	rec := fx.do("GET", "/v1/audit?project=p1", "", p1admin, "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("project audit: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "20261216T010101-p2-aud2") {
		t.Fatalf("project audit leaked another project's rows: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "20261216T010101-p1-aud1") {
		t.Fatalf("project audit missing own rows: %s", rec.Body.String())
	}
	if rec := fx.do("GET", "/v1/audit", "", p1admin, "", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("global audit must stay org-admin only: %d", rec.Code)
	}
}

// ci-configs 列表必须有分页上限（每份带 raw 原文）。
func TestListConfigsPagination(t *testing.T) {
	fx := newServerFx(t)
	ctx := context.Background()
	for _, sha := range []string{"cfg2", "cfg3"} {
		if err := fx.st.PutCIConfig(ctx, "p1", sha, "2", []byte(`{"schemaVersion":2}`)); err != nil {
			t.Fatal(err)
		}
	}
	admin := fx.projectAdminPAT("p1")
	if rec := fx.do("GET", "/v1/projects/p1/ci-configs?limit=2", "", admin, "", ""); rec.Code != http.StatusOK {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	var out []map[string]any
	rec := fx.do("GET", "/v1/projects/p1/ci-configs?limit=2", "", admin, "", "")
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || len(out) != 2 {
		t.Fatalf("limit=2 -> %d rows (%v)", len(out), err)
	}
	if rec := fx.do("GET", "/v1/projects/p1/ci-configs?limit=0", "", admin, "", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("limit=0 must be 400, got %d", rec.Code)
	}
}

// 会话 cookie 的 Secure 只在 HTTPS 下设置：恒为 true 时本机/内网 HTTP 调试永远登录不上。
func TestSessionCookieSecureOnlyOverTLS(t *testing.T) {
	fx := newServerFx(t)
	req := httptest.NewRequest("POST", "/v1/login", strings.NewReader(`{"name":"admin","password":"pw-admin-1"}`))
	req.Header.Set("X-PVE-CI-Client", "cli")
	rec := httptest.NewRecorder()
	fx.s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("login: %d %s", rec.Code, rec.Body.String())
	}
	var found bool
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie {
			found = true
			if c.Secure {
				t.Fatal("plaintext HTTP login must not set Secure (cookie would be dropped)")
			}
		}
	}
	if !found {
		t.Fatal("session cookie missing")
	}
	// HTTPS（TLS 已终止）下必须带 Secure。
	req = httptest.NewRequest("POST", "/v1/login", strings.NewReader(`{"name":"admin","password":"pw-admin-1"}`))
	req.Header.Set("X-Forwarded-Proto", "https")
	rec = httptest.NewRecorder()
	fx.s.Handler().ServeHTTP(rec, req)
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie && !c.Secure {
			t.Fatal("https login must set Secure")
		}
	}
}

// 安全响应头：CSP 必须存在（含默认拒绝与 frame-ancestors）；TLS 下带 HSTS。
func TestSecurityHeaders(t *testing.T) {
	fx := newServerFx(t)
	rec := fx.do("GET", "/healthz", "", "", "", "")
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'none'") || !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Fatalf("CSP = %q", csp)
	}
	if rec.Header().Get("Strict-Transport-Security") != "" {
		t.Fatal("plaintext response must not advertise HSTS")
	}
	req := httptest.NewRequest("GET", "/healthz", nil)
	req.TLS = &tls.ConnectionState{}
	rec2 := httptest.NewRecorder()
	fx.s.Handler().ServeHTTP(rec2, req)
	if rec2.Header().Get("Strict-Transport-Security") == "" {
		t.Fatal("TLS response must set HSTS")
	}
}

// 用户管理补两个 HTTP 入口：停用（连带吊销会话/PAT）与重置口令。
func TestAdminDisableUserAndSetPassword(t *testing.T) {
	fx := newServerFx(t)
	ctx := context.Background()
	admin := fx.adminPAT()
	bob, err := fx.st.GetUserByName(ctx, "runner")
	if err != nil {
		t.Fatal(err)
	}
	// 非组织管理员（项目 admin）不能动用户。
	if rec := fx.do("POST", "/v1/admin/users/"+bob.ID+"/disable", "", fx.projectAdminPAT("p1"), "", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("project admin disable: %d", rec.Code)
	}
	// 重置口令：旧口令失效、新口令可登录。
	rec := fx.do("POST", "/v1/admin/users/"+bob.ID+"/password", "", admin, "", `{"password":"newpw-12345"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("set password: %d %s", rec.Code, rec.Body.String())
	}
	if _, _, err := fx.auth.Login(ctx, "runner", "pw-runner1", "ua", "192.0.2.9"); err == nil {
		t.Fatal("old password must fail after reset")
	}
	if _, _, err := fx.auth.Login(ctx, "runner", "newpw-12345", "ua", "192.0.2.9"); err != nil {
		t.Fatalf("new password must work: %v", err)
	}
	// 停用：账号不可再登录。
	if rec := fx.do("POST", "/v1/admin/users/"+bob.ID+"/disable", "", admin, "", ""); rec.Code != http.StatusOK {
		t.Fatalf("disable: %d %s", rec.Code, rec.Body.String())
	}
	if _, _, err := fx.auth.Login(ctx, "runner", "newpw-12345", "ua", "192.0.2.9"); err == nil {
		t.Fatal("disabled user must not log in")
	}
	// 管理员不能停用自己（会把最后一个管理员踢出去）。
	adminUser, err := fx.st.GetUserByName(ctx, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if rec := fx.do("POST", "/v1/admin/users/"+adminUser.ID+"/disable", "", admin, "", ""); rec.Code != http.StatusConflict {
		t.Fatalf("self disable: %d %s", rec.Code, rec.Body.String())
	}
}

// 建令牌必须带幂等键：同一 key 重放 409（同一枚 PAT 不会被铸两次），缺 key 422。
func TestCreateTokenIsIdempotent(t *testing.T) {
	fx := newServerFx(t)
	admin := fx.projectAdminPAT("p1")
	if rec := fx.do("POST", "/v1/projects/p1/tokens", "", admin, "", `{"role":"runner"}`); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("missing idempotency key: %d %s", rec.Code, rec.Body.String())
	}
	rec := fx.do("POST", "/v1/projects/p1/tokens", "", admin, "k-token-1", `{"role":"runner"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("first: %d %s", rec.Code, rec.Body.String())
	}
	var first struct{ ID, Token string }
	if err := json.Unmarshal(rec.Body.Bytes(), &first); err != nil || first.Token == "" {
		t.Fatalf("first token: %v %s", err, rec.Body.String())
	}
	rec = fx.do("POST", "/v1/projects/p1/tokens", "", admin, "k-token-1", `{"role":"runner"}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "token_already_issued") {
		t.Fatalf("replay must 409, got %d %s", rec.Code, rec.Body.String())
	}
	// 不同 key 才能再铸一枚。
	rec = fx.do("POST", "/v1/projects/p1/tokens", "", admin, "k-token-2", `{"role":"runner"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("different key: %d %s", rec.Code, rec.Body.String())
	}
}

// R2-CLI-12：只配 tlsCert 或只配 tlsKey 不能退化成「明文监听」——回环上会静默明文，
// 运维以为 TLS 已启用；必须两边都配或都不配。
func TestCheckTLSRequiresBothOrNeither(t *testing.T) {
	if err := checkTLS("127.0.0.1:8443", "cert.pem", ""); err == nil {
		t.Fatal("cert without key must be refused even on loopback")
	}
	if err := checkTLS("0.0.0.0:8443", "", "key.pem"); err == nil {
		t.Fatal("key without cert must be refused")
	}
	if err := checkTLS("0.0.0.0:8443", "cert.pem", "key.pem"); err != nil {
		t.Fatalf("cert+key must be accepted: %v", err)
	}
	if err := checkTLS("0.0.0.0:8443", "", ""); err == nil {
		t.Fatal("plaintext on a non-loopback address must be refused")
	}
}
