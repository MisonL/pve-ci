// Package server 是 pve-ci 的 HTTP API：本地账号 + 会话/PAT、项目角色、
// CSRF（仅 cookie 写）、统一错误体与脱敏出口。
package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/MisonL/pve-ci/internal/auth"
	"github.com/MisonL/pve-ci/internal/source"
	"github.com/MisonL/pve-ci/internal/store"
	"github.com/MisonL/pve-ci/internal/worker"
	"github.com/MisonL/pve-ci/web"
)

const (
	sessionCookie = "pve_ci_session"
	maxSnapshot   = 256 << 20
	ratePerMinute = 120
	waitDefault   = 30 * time.Second
	waitMax       = 2 * time.Minute
)

// Config 是服务器依赖。
type Config struct {
	Addr      string
	TLSCert   string
	TLSKey    string
	StateDir  string
	Store     *store.Store
	Auth      *auth.Authenticator
	Worker    *worker.Worker
	Source    *source.Store
	Now       func() time.Time
	RateLimit int
}

type Server struct {
	cfg Config
	mux *http.ServeMux
	now func() time.Time

	mu    sync.Mutex
	rates map[string][]time.Time
}

// New 构造服务器；非回环地址必须配 TLS 证书（spec §17.1）。
func New(cfg Config) (*Server, error) {
	if cfg.Store == nil || cfg.Auth == nil {
		return nil, errors.New("server: store and auth required")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if err := checkTLS(cfg.Addr, cfg.TLSCert, cfg.TLSKey); err != nil {
		return nil, err
	}
	s := &Server{cfg: cfg, now: cfg.Now, mux: http.NewServeMux(), rates: map[string][]time.Time{}}
	s.routes()
	return s, nil
}

func checkTLS(addr, cert, key string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	if cert != "" && key != "" {
		return nil
	}
	if host == "" || host == "127.0.0.1" || host == "::1" || host == "localhost" {
		return nil
	}
	return fmt.Errorf("server: plaintext listener on non-loopback address %q refused; set TLSCert/TLSKey", addr)
}

// Handler 返回带中间件的完整 handler。
func (s *Server) Handler() http.Handler { return http.HandlerFunc(s.serve) }

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	if isUIPath(r.URL.Path) {
		s.serveUI(w, r)
		return
	}
	if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
		s.health(w, r)
		return
	}
	if !s.rateAllowed(clientIP(r)) {
		writeErr(w, http.StatusTooManyRequests, "rate_limited", "too many requests")
		return
	}
	if r.URL.Path == "/v1/login" && r.Method == http.MethodPost {
		s.login(w, r)
		return
	}
	ctx := r.Context()
	tok := ""
	if c, err := r.Cookie(sessionCookie); err == nil {
		tok = c.Value
	}
	bearer := bearerToken(r)
	if tok != "" && bearer != "" {
		writeErr(w, http.StatusBadRequest, "dual_credentials", "cookie and bearer are mutually exclusive")
		return
	}
	sub, err := s.cfg.Auth.Authenticate(ctx, tok, bearer)
	if err != nil {
		s.auditDenied(r, "", "authenticate", "")
		writeErr(w, http.StatusUnauthorized, "unauthenticated", "login required")
		return
	}
	if isUnsafe(r.Method) && bearer == "" {
		if err := s.cfg.Auth.CheckCSRF(ctx, tok, r.Header.Get("X-CSRF-Token")); err != nil {
			s.auditDenied(r, sub.ID, "csrf", r.URL.Path)
			writeErr(w, http.StatusForbidden, "csrf_required", "missing or invalid CSRF token")
			return
		}
	}
	s.mux.ServeHTTP(w, r.WithContext(withSubject(ctx, sub)))
}

func (s *Server) routes() {
	s.mux.HandleFunc("POST /v1/logout", s.logout)
	s.mux.HandleFunc("POST /v1/source-snapshots", s.uploadSnapshot)

	s.mux.HandleFunc("POST /v1/runs", s.submitRun)
	s.mux.HandleFunc("GET /v1/runs", s.listRuns)
	s.mux.HandleFunc("GET /v1/runs/{id}", s.getRun)
	s.mux.HandleFunc("GET /v1/runs/{id}/events", s.getEvents)
	s.mux.HandleFunc("GET /v1/runs/{id}/logs/{step}", s.getLogs)
	s.mux.HandleFunc("GET /v1/runs/{id}/artifacts/{n}", s.getArtifact)
	s.mux.HandleFunc("POST /v1/runs/{id}/cancel", s.cancelRun)
	s.mux.HandleFunc("GET /v1/runs/{id}/wait", s.waitRun)
	s.mux.HandleFunc("GET /v1/clusters", s.listClusters)

	s.mux.HandleFunc("GET /v1/projects", s.listProjects)
	s.mux.HandleFunc("POST /v1/projects", s.createProject)
	s.mux.HandleFunc("DELETE /v1/projects/{id}", s.deleteProject)
	s.mux.HandleFunc("GET /v1/projects/{id}/members", s.listMembers)
	s.mux.HandleFunc("POST /v1/projects/{id}/members", s.addMember)
	s.mux.HandleFunc("DELETE /v1/projects/{id}/members/{uid}", s.removeMember)
	s.mux.HandleFunc("POST /v1/projects/{id}/ci-configs", s.publishConfig)
	s.mux.HandleFunc("GET /v1/projects/{id}/ci-configs", s.listConfigs)
	s.mux.HandleFunc("DELETE /v1/projects/{id}/tokens/{tid}", s.revokeProjectToken)
	s.mux.HandleFunc("POST /v1/projects/{id}/tokens", s.createProjectToken)
	s.mux.HandleFunc("GET /v1/projects/{id}/tokens", s.listProjectTokens)

	s.mux.HandleFunc("POST /v1/admin/clusters", s.adminAddCluster)
	s.mux.HandleFunc("POST /v1/admin/users", s.adminCreateUser)
	s.mux.HandleFunc("GET /v1/admin/tokens", s.adminListTokens)
	s.mux.HandleFunc("POST /v1/admin/reap", s.adminReap)
	s.mux.HandleFunc("GET /v1/capacity", s.capacity)
	s.mux.HandleFunc("GET /v1/audit", s.listAudit)
}

// ---------- middleware helpers ----------

type subjectKey struct{}

func withSubject(ctx context.Context, s *auth.Subject) context.Context {
	return context.WithValue(ctx, subjectKey{}, s)
}

func subject(ctx context.Context) *auth.Subject {
	s, _ := ctx.Value(subjectKey{}).(*auth.Subject)
	return s
}

func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if strings.HasPrefix(h, "Bearer ") {
		return strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
	}
	return ""
}

func isUnsafe(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	return true
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (s *Server) rateAllowed(ip string) bool {
	limit := s.cfg.RateLimit
	if limit <= 0 {
		limit = ratePerMinute
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	cut := now.Add(-time.Minute)
	kept := s.rates[ip][:0]
	for _, t := range s.rates[ip] {
		if t.After(cut) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= limit {
		s.rates[ip] = kept
		return false
	}
	s.rates[ip] = append(kept, now)
	return true
}

// projectRole 返回主体在项目上的有效角色：PAT 只在自己的项目内生效。
func (s *Server) projectRole(ctx context.Context, sub *auth.Subject, project string) (string, bool) {
	if sub == nil {
		return "", false
	}
	if sub.TokenProject != "" {
		if project != sub.TokenProject {
			return "", false
		}
		return sub.TokenRole, true
	}
	if sub.TokenRole != "" && sub.TokenProject == "" {
		return sub.TokenRole, true // 组织级 PAT
	}
	role, err := s.cfg.Store.ProjectRole(ctx, sub.ID, project)
	if err != nil {
		return "", false
	}
	return role, true
}

func (s *Server) can(ctx context.Context, sub *auth.Subject, project string, a auth.Action) bool {
	if sub == nil {
		return false
	}
	if sub.OrgRole == "admin" && sub.TokenProject == "" {
		return true
	}
	role, ok := s.projectRole(ctx, sub, project)
	if !ok {
		return false
	}
	if auth.ProjectAllowed(role, a) {
		return true
	}
	return auth.Allowed(sub.OrgRole, a)
}

func (s *Server) isOrgAdmin(sub *auth.Subject) bool {
	return sub != nil && sub.OrgRole == "admin" && sub.TokenProject == ""
}

// ---------- responses ----------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{"code": code, "message": msg})
}

func readJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	defer r.Body.Close()
	dec := json.NewDecoder(io.LimitReader(r.Body, 4<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

func (s *Server) auditDenied(r *http.Request, actor, action, target string) {
	_ = s.cfg.Store.AppendAudit(r.Context(), actor, action, target, "denied", map[string]any{"path": r.URL.Path})
}

func (s *Server) audit(ctx context.Context, actor, action, target, result string, detail map[string]any) {
	_ = s.cfg.Store.AppendAudit(ctx, actor, action, target, result, detail)
}

// ---------- health ----------

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		return
	}
	// readyz 要求 store 可查询。
	if _, err := s.cfg.Store.ListProjects(r.Context()); err != nil {
		writeErr(w, http.StatusServiceUnavailable, "not_ready", "store unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

// ---------- login / logout ----------

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name     string `json:"name"`
		Password string `json:"password"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	tok, csrf, err := s.cfg.Auth.Login(r.Context(), body.Name, body.Password, r.UserAgent(), clientIP(r))
	switch {
	case errors.Is(err, auth.ErrLocked):
		writeErr(w, http.StatusLocked, "locked", "too many attempts; try later")
		return
	case err != nil:
		writeErr(w, http.StatusUnauthorized, "bad_credentials", "invalid credentials")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: tok, Path: "/", HttpOnly: true, Secure: true,
		SameSite: http.SameSiteStrictMode, MaxAge: int((12 * time.Hour).Seconds()),
	})
	sub, _ := s.cfg.Auth.Authenticate(r.Context(), tok, "")
	resp := map[string]any{"token": tok, "csrf": csrf}
	if sub != nil {
		resp["user"] = map[string]string{"id": sub.ID, "name": sub.Name, "orgRole": sub.OrgRole}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		_ = s.cfg.Auth.Logout(r.Context(), c.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: true})
	w.WriteHeader(http.StatusNoContent)
}

// ---------- common lookups ----------

// runOrErr 取 run 并鉴权：不存在写 404，无权写 403；成功返回 (run, true)。
func (s *Server) runOrErr(w http.ResponseWriter, r *http.Request, sub *auth.Subject) (*store.Run, bool) {
	run, err := s.cfg.Store.GetRun(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, "not_found", "run not found")
		return nil, false
	}
	if !s.can(r.Context(), sub, run.Project, auth.ActionReadRun) {
		s.auditDenied(r, sub.ID, "read_run", run.ID)
		writeErr(w, http.StatusForbidden, "forbidden", "read_run role required")
		return nil, false
	}
	return run, true
}

func (s *Server) archiveDir(run *store.Run) (string, bool) {
	if len(run.VerdictJSON) == 0 {
		return "", false
	}
	var v struct {
		Archive string `json:"archive"`
	}
	if err := json.Unmarshal(run.VerdictJSON, &v); err != nil || v.Archive == "" {
		return "", false
	}
	dir := filepath.Join(s.cfg.StateDir, filepath.FromSlash(v.Archive))
	if _, err := os.Stat(dir); err != nil {
		return "", false
	}
	return dir, true
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ---------- embedded UI ----------

func isUIPath(p string) bool {
	return p == "/" || p == "/login" || strings.HasPrefix(p, "/static/")
}

func (s *Server) serveUI(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/login" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html lang="zh-CN"><meta charset="utf-8"><title>pve-ci login</title>
<form id="f"><input name="name" placeholder="name"><input name="password" type="password" placeholder="password"><button>login</button></form>
<script>document.querySelector('#f').onsubmit=async e=>{e.preventDefault();const b=await fetch('/v1/login',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({name:f.name.value,password:f.password.value})});if(b.ok)location.href='/';else alert('login failed');};</script></html>`))
		return
	}
	if r.URL.Path != "/" && !strings.HasPrefix(r.URL.Path, "/static/") {
		http.NotFound(w, r)
		return
	}
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		http.Redirect(w, r, "/login", http.StatusFound)
		return
	}
	if _, err := s.cfg.Auth.Authenticate(r.Context(), c.Value, ""); err != nil {
		http.Redirect(w, r, "/login", http.StatusFound)
		return
	}
	asset := "index.html"
	if strings.HasPrefix(r.URL.Path, "/static/") {
		asset = strings.TrimPrefix(r.URL.Path, "/")
	}
	b, err := web.FS.ReadFile(asset)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if strings.HasSuffix(asset, ".css") {
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		_, _ = w.Write(b)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// 服务端预渲染首屏（JS 随后刷新），保证未执行 JS 的只读客户端也能看到 run 清单。
	rows := s.renderRunRows(r.Context())
	html := strings.Replace(string(b), "  <tbody></tbody>", "  <tbody>"+rows+"</tbody>", 1)
	_, _ = w.Write([]byte(html))
}

func (s *Server) renderRunRows(ctx context.Context) string {
	projects, err := s.cfg.Store.ListProjects(ctx)
	if err != nil {
		return ""
	}
	var b strings.Builder
	for _, p := range projects {
		runs, err := s.cfg.Store.ListRuns(ctx, p.ID, 50)
		if err != nil {
			continue
		}
		for _, run := range runs {
			var v struct {
				Status string `json:"status"`
			}
			_ = json.Unmarshal(run.VerdictJSON, &v)
			status := v.Status
			if status == "" {
				status = "-"
			}
			b.WriteString("<tr>")
			for _, cell := range []string{run.ID, run.Project, run.State, status, run.CreatedAt.Format(time.RFC3339)} {
				b.WriteString("<td>")
				b.WriteString(html.EscapeString(cell))
				b.WriteString("</td>")
			}
			b.WriteString("</tr>")
		}
	}
	return b.String()
}
