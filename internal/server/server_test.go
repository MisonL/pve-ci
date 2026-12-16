package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
}

func newServerFx(t *testing.T) *serverFx {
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
	_ = st.PutSnapshot(ctx, store.SnapshotRow{Project: "p1", TarSHA: "tar1", ContentSHA: "content1", Actor: adminID, CreatedAt: time.Now()})
	_ = st.PutCIConfig(ctx, "p1", "cfg1", "2", []byte(`{"schemaVersion":2}`))

	key, err := secrets.LoadOrCreate(filepath.Join(dir, "hmac.key"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	cfg.VMID.Template = 899
	cfg.VMID.CIStart = 900
	cfg.VMID.CIEnd = 999
	wk := worker.New(worker.Deps{
		Store: st, Runner: stubRunner{}, Transport: newSVTransport(), Key: key, Cfg: cfg,
		Now: time.Now, Sleep: func(context.Context, time.Duration) error { return nil },
	}, worker.Config{Cluster: "c1", InstanceID: "test", QueueDeadline: time.Hour, RunDeadline: time.Hour})

	s, err := New(Config{Addr: "127.0.0.1:0", StateDir: dir, Store: st, Auth: authr,
		Worker: wk, Source: source.NewStore(dir, st), Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	lockTok, err := lock.Acquire(dir, lock.LeaseSpec{PID: os.Getpid(), TTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lockTok.Release() })
	return &serverFx{t: t, s: s, st: st, auth: authr, adminID: adminID, dir: dir, lockTok: lockTok}
}

func (fx *serverFx) login(name, pw string) (string, string) {
	fx.t.Helper()
	body := fmt.Sprintf(`{"name":%q,"password":%q}`, name, pw)
	rec := fx.raw("POST", "/v1/login", "", "", "", body)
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

func (fx *serverFx) submitBody(force bool) string {
	flags := "{}"
	if force {
		flags = `{"force":true}`
	}
	return fmt.Sprintf(`{"project":"p1","tarSha":"tar1","configSha":"cfg1","flags":%s}`, flags)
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
		TarSHA: "tar1", ConfigSHA: "cfg1", FlagsJSON: "{}", IdempotencyKey: id, RequestHash: "rh-" + id,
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
	rel := "archive/p1/20261216/" + run.ID
	if err := os.MkdirAll(filepath.Join(fx.dir, filepath.FromSlash(rel), "steps"), 0o700); err != nil {
		fx.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fx.dir, filepath.FromSlash(rel), "steps", "s1.log"), []byte("line\n"+secret+"\n"), 0o600); err != nil {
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
	if fx.do("GET", "/v1/runs/20261216T010101-p1-ffff", "", runnerB, "", "").Code != http.StatusForbidden {
		t.Fatal("cross-project read must 403")
	}
	if fx.do("GET", "/v1/audit", "", runnerB, "", "").Code != http.StatusForbidden {
		t.Fatal("audit gate")
	}
	if fx.do("GET", "/v1/audit", "", fx.adminPAT(), "", "").Code != http.StatusOK {
		t.Fatal("admin audit")
	}
	rec := fx.do("POST", "/v1/projects/p2/tokens", "", fx.projectAdminPAT("p2"), "", `{"role":"viewer"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("project token: %d %s", rec.Code, rec.Body.String())
	}
	var held *lock.ErrHeld
	if err := fx.startSecondInstance(); !errors.As(err, &held) {
		t.Fatalf("single writer lock: %v", err)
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
	if _, err := New(Config{Addr: "127.0.0.1:8080", Store: st, Auth: a}); err != nil {
		t.Fatal(err)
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
		TarSHA: "tar1", ConfigSHA: "cfg1", FlagsJSON: "{}", IdempotencyKey: id, RequestHash: "rh-" + id,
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
