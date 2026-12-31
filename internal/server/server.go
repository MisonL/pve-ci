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
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MisonL/pve-ci/internal/archive"
	"github.com/MisonL/pve-ci/internal/auth"
	"github.com/MisonL/pve-ci/internal/source"
	"github.com/MisonL/pve-ci/internal/store"
	"github.com/MisonL/pve-ci/internal/version"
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
	// MaxSourceBytes 是快照上传上限（config.maxSourceBytes）；<=0 时回落默认 256MiB。
	MaxSourceBytes int64
	// Log 是服务端日志出口（生产为轮转后的 server.log）；nil 时回落 os.Stderr。
	Log io.Writer
}

type Server struct {
	cfg Config
	mux *http.ServeMux
	now func() time.Time
	log *log.Logger

	mu         sync.Mutex
	rates      map[string][]time.Time
	authFailAt map[string]time.Time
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
	if cfg.Log == nil {
		cfg.Log = os.Stderr
	}
	if cfg.MaxSourceBytes <= 0 {
		cfg.MaxSourceBytes = maxSnapshot
	}
	s := &Server{cfg: cfg, now: cfg.Now, mux: http.NewServeMux(), rates: map[string][]time.Time{},
		log: log.New(cfg.Log, "pve-ci server: ", log.LstdFlags)}
	s.routes()
	return s, nil
}

func checkTLS(addr, cert, key string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	if cert != "" || key != "" {
		// 只配了一半时不能当「未启用 TLS」：回环上会静默明文，运维以为 TLS 已经开了。
		if cert == "" || key == "" {
			return fmt.Errorf("server: TLSCert and TLSKey must be set together (cert set=%t, key set=%t)", cert != "", key != "")
		}
		return nil
	}
	// 空 host（如 ":8080"）就是通配所有网卡，和 0.0.0.0 一样，必须配 TLS。
	if host == "127.0.0.1" || host == "::1" || host == "localhost" {
		return nil
	}
	return fmt.Errorf("server: plaintext listener on non-loopback address %q refused; set TLSCert/TLSKey", addr)
}

// Handler 返回带中间件的完整 handler。
func (s *Server) Handler() http.Handler { return securityHeaders(http.HandlerFunc(s.serve)) }

// NewHTTPServer 返回配置了超时的监听器；不设 WriteTimeout（wait/events 是长连接）。
// ReadTimeout 覆盖整个请求体读取（含 256MiB 快照上传），挡慢速/挂起连接。
// logW 非空时 net/http 的内部错误（握手失败、坏请求行等）经脱敏后写进同一个服务端日志，
// 不再默认落 stderr；nil 时保持 http.Server 默认行为。
func NewHTTPServer(addr string, h http.Handler, logW io.Writer) *http.Server {
	srv := &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Minute,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    1 << 20,
	}
	if logW != nil {
		srv.ErrorLog = log.New(archive.NewRedactingWriter(logW), "http: ", log.LstdFlags)
	}
	return srv
}

// securityHeaders 给所有响应加基础安全头。UI 页含内联脚本（login/index），
// script 与 style 允许 inline，但禁止外部源；TLS 下追加 HSTS。
func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy",
			"default-src 'none'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; "+
				"img-src 'self' data:; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		// TLS 直连或在反向代理上终止 TLS（X-Forwarded-Proto）时都发 HSTS。
		if servingHTTPS(r) {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000")
		}
		h.ServeHTTP(w, r)
	})
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	if isUIPath(r.URL.Path) {
		s.serveUI(w, r)
		return
	}
	if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
		s.health(w, r)
		return
	}
	if ok, retry := s.rateAllowed(clientIP(r)); !ok {
		// v3 §20.1（429 + Retry-After）/ §25.4（拒绝类留痕）：限流响应必须带 Retry-After，否则客户端只能盲等重试。
		setRetryAfter(w, retry)
		s.auditAnonDenied(r, "rate_limited")
		s.writeErr(w, http.StatusTooManyRequests, "rate_limited", "too many requests")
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
		s.writeErr(w, http.StatusBadRequest, "dual_credentials", "cookie and bearer are mutually exclusive")
		return
	}
	sub, err := s.cfg.Auth.Authenticate(ctx, tok, bearer)
	if err != nil {
		if errors.Is(err, auth.ErrUnauthenticated) {
			s.auditAuthFailure(r)
			s.writeErr(w, http.StatusUnauthorized, "unauthenticated", "login required")
		} else {
			// 存储故障不是「凭据错误」：报 500 而不是 401，也不要往 authenticate
			// 拒绝审计里灌假失败记录（运维需要看到这是后端故障）。
			s.internalErr(w, r, "authenticate", err)
		}
		return
	}
	if isUnsafe(r.Method) && bearer == "" {
		if err := s.cfg.Auth.CheckCSRF(ctx, tok, r.Header.Get("X-CSRF-Token")); err != nil {
			if errors.Is(err, auth.ErrUnauthenticated) {
				s.auditDenied(r, sub.ID, "csrf", r.URL.Path)
				s.writeErr(w, http.StatusForbidden, "csrf_required", "missing or invalid CSRF token")
			} else {
				s.internalErr(w, r, "checkCSRF", err)
			}
			return
		}
	}
	s.mux.ServeHTTP(w, r.WithContext(withSubject(ctx, sub)))
}

func (s *Server) routes() {
	s.mux.HandleFunc("POST /v1/logout", s.logout)
	// 自助身份与口令轮换（任何已认证账号，无需 org 管理员）。
	s.mux.HandleFunc("GET /v1/me", s.whoami)
	s.mux.HandleFunc("POST /v1/me/password", s.selfSetPassword)
	s.mux.HandleFunc("POST /v1/source-snapshots", s.uploadSnapshot)
	s.mux.HandleFunc("GET /v1/limits", s.limits)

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
	// 删除预览：与 delete 同一道门（org 管理员），数字对普通成员无意义。
	s.mux.HandleFunc("GET /v1/projects/{id}/impact", s.projectImpact)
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
	s.mux.HandleFunc("GET /v1/admin/users", s.adminListUsers)
	s.mux.HandleFunc("POST /v1/admin/users/{id}/disable", s.adminDisableUser)
	s.mux.HandleFunc("POST /v1/admin/users/{id}/enable", s.adminEnableUser)
	s.mux.HandleFunc("POST /v1/admin/users/{id}/password", s.adminSetPassword)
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
		host = r.RemoteAddr
	}
	// 只有本机反代（回环对端）才信 X-Forwarded-For，外部直连不能靠它换限流桶。
	// 取最右一项（反代自己追加的对端地址）：客户端可控的最左项不可采信；不是合法 IP 就回退。
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		// Header.Values 拿全部 XFF 行：反代可能用单独一行追加，最后一行最后一项才是反代看到的对端。
		vals := r.Header.Values("X-Forwarded-For")
		if len(vals) > 0 {
			parts := strings.Split(vals[len(vals)-1], ",")
			last := strings.TrimSpace(parts[len(parts)-1])
			if net.ParseIP(last) != nil {
				return last
			}
		}
	}
	return host
}

// auditAnonDenied 给「没有主体的拒绝」（认证失败、限流、跨源登录）留痕，
// 按 action+IP 限频（每分钟至多一行）：这三类都是匿名流量就能触发的，不限频的话
// 拒绝本身会变成灌审计表的入口，同时失败尝试仍可追溯。
func (s *Server) auditAnonDenied(r *http.Request, action string) {
	ip := clientIP(r)
	key := action + "|" + ip
	now := s.now()
	s.mu.Lock()
	if s.authFailAt == nil {
		s.authFailAt = map[string]time.Time{}
	}
	if last, ok := s.authFailAt[key]; ok && now.Sub(last) < time.Minute {
		s.mu.Unlock()
		return
	}
	if len(s.authFailAt) > 4096 {
		s.authFailAt = map[string]time.Time{}
	}
	s.authFailAt[key] = now
	s.mu.Unlock()
	_ = s.audit(r.Context(), "", action, ip, "denied", nil)
}

// auditAuthFailure 给认证失败留痕（按 IP 限频，见 auditAnonDenied）。
func (s *Server) auditAuthFailure(r *http.Request) {
	s.auditAnonDenied(r, "authenticate")
}

// rateAllowed 报告该 IP 是否放行；拒绝时第二个返回值是「最早那条记录出窗还需多久」，
// 供 Retry-After 使用（返回整分钟会让客户端多等近一倍）。
func (s *Server) rateAllowed(ip string) (bool, time.Duration) {
	limit := s.cfg.RateLimit
	if limit <= 0 {
		limit = ratePerMinute
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	cut := now.Add(-time.Minute)
	if len(s.rates) > 4096 {
		// 先淘汰已过期的桶；仍超限再淘汰最旧的，不能一把清空把活跃客户端的窗口也抹掉。
		for k, ts := range s.rates {
			if len(ts) == 0 || !ts[len(ts)-1].After(cut) {
				delete(s.rates, k)
			}
		}
		for len(s.rates) > 4096 {
			oldestKey, oldest := "", time.Time{}
			for k, ts := range s.rates {
				last := ts[len(ts)-1]
				if oldestKey == "" || last.Before(oldest) {
					oldestKey, oldest = k, last
				}
			}
			delete(s.rates, oldestKey)
		}
	}
	kept := s.rates[ip][:0]
	for _, t := range s.rates[ip] {
		if t.After(cut) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= limit {
		s.rates[ip] = kept
		return false, time.Minute - now.Sub(kept[0])
	}
	s.rates[ip] = append(kept, now)
	return true, 0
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
		// 每次请求重算成员角色：成员被移除或降级后 token 立即失效/降权。
		// 组织管理员不因“不是项目成员”而降权，他们本就拥有全部项目权限；
		// 这里看真实组织角色，token 自身仍以签发角色为上限。
		cur, err := s.cfg.Store.ProjectRole(ctx, sub.ID, project)
		if err != nil {
			s.logProjectRoleErr(sub, project, err)
			if sub.OrgRole == "admin" {
				return sub.TokenRole, true
			}
			return "", false
		}
		role := sub.TokenRole
		if auth.RoleRank(cur) < auth.RoleRank(role) {
			role = cur
		}
		return role, true
	}
	if sub.TokenRole != "" && sub.TokenProject == "" {
		// 组织级 PAT 同样不是成员关系的豁免（spec §12.1）：只有 org admin 全局覆盖，
		// 其余仍按项目成员角色与有效组织角色（已按当前组织角色封顶）取较小者。
		if effectiveOrgRole(sub) == "admin" {
			return "admin", true
		}
		cur, err := s.cfg.Store.ProjectRole(ctx, sub.ID, project)
		if err != nil {
			s.logProjectRoleErr(sub, project, err)
			return "", false
		}
		role := effectiveOrgRole(sub)
		if auth.RoleRank(cur) < auth.RoleRank(role) {
			role = cur
		}
		return role, true
	}
	role, err := s.cfg.Store.ProjectRole(ctx, sub.ID, project)
	if err != nil {
		s.logProjectRoleErr(sub, project, err)
		return "", false
	}
	return role, true
}

// logProjectRoleErr：成员查询失败对外一律 fail-closed（不可见/无权），但「库读不动」
// 与「不是成员」对运维是两件不同的事，前者必须留下痕迹，否则排障只能靠猜。
func (s *Server) logProjectRoleErr(sub *auth.Subject, project string, err error) {
	if errors.Is(err, store.ErrNotFound) {
		return // 项目或成员不存在是正常拒绝，不是故障
	}
	s.logf("projectRole actor=%s project=%s: %v", sub.ID, project, err)
}

// effectiveOrgRole：任何 PAT 的使用角色都以签发时登记的角色为硬上限，
// 并再以用户当前组织角色为上限（降级后旧 PAT 立即降权）。
// 项目级 PAT 绝不能再回落到用户的真实 OrgRole（否则 admin 签发的 viewer token 可写一切）。
func effectiveOrgRole(sub *auth.Subject) string {
	if sub == nil {
		return ""
	}
	if sub.TokenRole != "" {
		if auth.RoleRank(sub.OrgRole) < auth.RoleRank(sub.TokenRole) {
			return sub.OrgRole
		}
		return sub.TokenRole
	}
	return sub.OrgRole
}

// can 判定项目内动作：org admin 覆盖一切，其余一律按「有效项目角色」判定。
// 项目成员关系是权限的唯一事实来源（spec §12.1）：org runner 被显式降为项目 viewer 时，
// 提交/取消等动作必须跟着降下来，不能回落到组织角色。
// 组织级 PAT 只在成员项目内生效：角色取成员角色与（已封顶的）组织角色的较小者，org admin 除外。
func (s *Server) can(ctx context.Context, sub *auth.Subject, project string, a auth.Action) bool {
	if sub == nil {
		return false
	}
	if s.isOrgAdmin(sub) {
		return true
	}
	pr, ok := s.projectRole(ctx, sub, project)
	if !ok {
		return false
	}
	return auth.ProjectAllowed(pr, a)
}

// actorGrantsOrgAdmin 给出 store 侧事务复核该用的「组织管理员」口径：看用户当前的
// 组织角色（subject.OrgRole 每次鉴权都从 users 表重读），与 projectRole 的 org-admin 分支同源——
// 组织管理员无论凭据是 session、组织级 PAT 还是带更小角色上限的项目 PAT，HTTP 层都已授权，
// store 复核不能反而收紧；TokenRole 的更小上限与项目范围由 HTTP 层的 can/projectRole 负责。
// store 事务里还会再确认该账号此刻仍是 active 且 org_role=admin。
func actorGrantsOrgAdmin(sub *auth.Subject) bool {
	return sub != nil && sub.OrgRole == "admin"
}

func (s *Server) isOrgAdmin(sub *auth.Subject) bool {
	return sub != nil && effectiveOrgRole(sub) == "admin" && sub.TokenProject == ""
}

// ---------- responses ----------

func (s *Server) writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	// Encode 写失败（客户端断开、连接重置）此前静默丢弃：记一行日志，别让响应截断无迹可查。
	if err := json.NewEncoder(w).Encode(v); err != nil {
		s.logf("writeJSON %d: %v", status, err)
	}
}

func (s *Server) writeErr(w http.ResponseWriter, status int, code, msg string) {
	s.writeJSON(w, status, map[string]string{"code": code, "message": msg})
}

// internalErr 是 500 的统一出口：原始错误（可能含存储路径、SQL 片段等实现细节）
// 脱敏后只写服务端日志，响应体固定为 "internal error"。
func (s *Server) internalErr(w http.ResponseWriter, r *http.Request, op string, err error) {
	s.internalErrCode(w, r, op, "internal", err)
}

func (s *Server) internalErrCode(w http.ResponseWriter, r *http.Request, op, code string, err error) {
	s.logf("%s %s: %v", op, r.URL.Path, err)
	s.writeErr(w, http.StatusInternalServerError, code, "internal error")
}

// logf 是服务端日志唯一出口：写 cfg.Log（生产为轮转后的 server.log），并且一律先脱敏，
// 免得错误文本里的 PVE token / 口令进日志。
func (s *Server) logf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	red := archive.Redact([]byte(strings.TrimSpace(msg)))
	s.log.Println(string(red))
}

func (s *Server) readJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	defer r.Body.Close()
	// MaxBytesReader 在超限时报 MaxBytesError：此前 LimitReader 静默截断，
	// 一个超限请求会以 "invalid JSON" 收场，客户端以为体是坏的。
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return s.rejectJSON(w, err)
	}
	// 尾部多一个 JSON 文档也是坏请求：此前只解第一个对象，后面的内容静默丢弃。
	// 第二段若因超过 4 MiB 而读失败，同样报 413 而不是笼统的 400。
	var extra any
	if derr := dec.Decode(&extra); !errors.Is(derr, io.EOF) {
		return s.rejectJSON(w, derr)
	}
	return true
}

// rejectJSON 把解码失败写成对客户端有用的码：超过读取上限是 413（不是「你的 JSON 坏了」），
// 其余统一 400。固定文案：解码器错误串带偏移与原始片段，属于实现细节，不能进响应。
func (s *Server) rejectJSON(w http.ResponseWriter, err error) bool {
	if isMaxBytesError(err) {
		s.writeErr(w, http.StatusRequestEntityTooLarge, "body_too_large", "request body exceeds 4 MiB")
		return false
	}
	s.writeErr(w, http.StatusBadRequest, "bad_request", "invalid JSON body")
	return false
}

// deny 把「权限不足」的两个动作绑在一起：留 denied 审计 + 回 403。
// 此前每个 handler 手写这两步，漏掉审计的分支就是越权探测的空白区（spec §25.4）。
func (s *Server) deny(w http.ResponseWriter, r *http.Request, actor, action, target, msg string) {
	s.auditDenied(r, actor, action, target)
	s.writeErr(w, http.StatusForbidden, "forbidden", msg)
}

func (s *Server) auditDenied(r *http.Request, actor, action, target string) {
	_ = s.audit(r.Context(), actor, action, target, "denied", map[string]any{"path": r.URL.Path})
}

// audit 写一条审计并返回存储错误。调用方可以忽略返回值（多数读路径无所谓），
// 但「已经发生的副作用」那类事件（铸凭据、改拓扑、删项目）必须检查：审计写失败一次，
// 该事件在追责视图里就不存在了。
func (s *Server) audit(ctx context.Context, actor, action, target, result string, detail map[string]any) error {
	// 审计记的是「已经发生」的事实：客户端在响应前断开不该让证据消失，也不能
	// 因为请求 ctx 取消而写失败。写失败至少落一条服务端日志，不能静默。
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err := s.cfg.Store.AppendAudit(actx, actor, action, target, result, detail)
	if err != nil {
		// 走 logf：target 可能是攻击者可控字段（如 submitRun 的 tarSha），
		// 直接 s.log.Printf 会绕开脱敏出口，把敏感串原样写进 server.log。
		s.logf("audit write failed: action=%s target=%s result=%s: %v", action, target, result, err)
	}
	return err
}

// ---------- health ----------

// degradedReason 取 worker 的降级原因并按出口口径脱敏、限长（400 rune 足够一句 ssh 报错，
// 又不至于把一次超时栈整个塞进探针响应）。
func (s *Server) degradedReason() string {
	if s.cfg.Worker == nil {
		return ""
	}
	raw := s.cfg.Worker.DegradedReason()
	if raw == "" {
		return ""
	}
	out := string(archive.Redact([]byte(raw)))
	if r := []rune(out); len(r) > 400 {
		out = string(r[:400]) + "…"
	}
	return out
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	// degraded：最近一轮收敛因基础设施错误失败（宿主不可达），worker 暂停认领新 run。
	// server 仍在线、仍能收 run（只是排队等收敛恢复），所以就绪判定不变，
	// 但状态必须显式可见——此前它只活在 worker 进程内，运维看不到。
	degraded := s.cfg.Worker != nil && s.cfg.Worker.Degraded()
	// version/contract 必须公开可查：CLI 与服务端是分别升级的（本机 CLI 与 CT 里的 server
	// 常来自不同提交），此前版本错配只会以 4xx 或 JSON 解析失败出现，运维无从判断该升哪一侧。
	meta := map[string]any{"version": version.Version, "contract": version.ContractVersion}
	// 降级原因一起给：只有 bool 时运维知道「坏了」却不知道坏在哪，而这个出口正是
	// 没配告警通道时唯一能从机器外面看到的状态。/readyz 不需要凭据，所以按仓库统一
	// 口径脱敏后再输出（宿主地址在 clusters 里对 org 管理员可见，这里不新增暴露面）。
	if degraded {
		if reason := s.degradedReason(); reason != "" {
			meta["degradedReason"] = reason
		}
	}
	if r.URL.Path == "/healthz" {
		meta["status"] = "ok"
		meta["degraded"] = degraded
		s.writeJSON(w, http.StatusOK, meta)
		return
	}
	// readyz 要求 store 可查询。
	if _, err := s.cfg.Store.ListProjects(r.Context()); err != nil {
		s.writeErr(w, http.StatusServiceUnavailable, "not_ready", "store unavailable")
		return
	}
	meta["status"] = "ready"
	meta["degraded"] = degraded
	s.writeJSON(w, http.StatusOK, meta)
}

// ---------- login / logout ----------

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	if !loginOriginAllowed(r) {
		// 跨源登录没有主体（认证之前），所以不走 deny()：按 action+IP 限频留痕后回 403。
		s.auditAnonDenied(r, "login_origin_denied")
		s.writeErr(w, http.StatusForbidden, "forbidden", "cross-origin login rejected")
		return
	}
	var body struct {
		Name     string `json:"name"`
		Password string `json:"password"`
	}
	if !s.readJSON(w, r, &body) {
		return
	}
	tok, csrf, err := s.cfg.Auth.Login(r.Context(), body.Name, body.Password, r.UserAgent(), clientIP(r))
	switch {
	case errors.Is(err, auth.ErrRateLimited):
		// 按 IP 的速率窗口是 429（spec §20.1），不是账号锁定 423。
		setRetryAfter(w, s.cfg.Auth.RateRetryAfter(clientIP(r)))
		s.writeErr(w, http.StatusTooManyRequests, "rate_limited", "too many login attempts; try later")
		return
	case errors.Is(err, auth.ErrLocked):
		// 423 与 429 同口径给出最早可重试时刻：否则客户端只能等固定退避或猜锁多久。
		setRetryAfter(w, s.cfg.Auth.LockRetryAfter(body.Name, clientIP(r)))
		s.writeErr(w, http.StatusLocked, "locked", "too many attempts; try later")
		return
	case err != nil:
		if errors.Is(err, auth.ErrBadCredentials) {
			s.writeErr(w, http.StatusUnauthorized, "bad_credentials", "invalid credentials")
		} else {
			s.internalErr(w, r, "login", err)
		}
		return
	}
	// Secure 只在 HTTPS 下设置：恒为 true 时，http://127.0.0.1 的本机/内网调试场景
	// 浏览器不会回传 cookie，登录永远"成功但未登录"。
	secure := servingHTTPS(r)
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: tok, Path: "/", HttpOnly: true, Secure: secure,
		SameSite: http.SameSiteStrictMode, MaxAge: int((12 * time.Hour).Seconds()),
	})
	sub, _ := s.cfg.Auth.Authenticate(r.Context(), tok, "")
	// 浏览器用 cookie 会话，响应体不再回显令牌；命令行客户端通过请求头声明。
	resp := map[string]any{"csrf": csrf}
	if r.Header.Get("X-PVE-CI-Client") == "cli" {
		resp["token"] = tok
	}
	if sub != nil {
		resp["user"] = map[string]string{"id": sub.ID, "name": sub.Name, "orgRole": sub.OrgRole}
	}
	s.writeJSON(w, http.StatusOK, resp)
}

// loginOriginAllowed 防 login CSRF：浏览器跨站 POST 必带 Origin（或至少 Referer）。
//   - 协议必须与本次请求一致（http 侧页面不能登录 https 服务，反之亦然）；
//   - host 与本请求 Host 不一致（含 "null"）即拒绝；
//   - Origin 必须是纯 scheme://host[:port]：带 userinfo/路径/查询/片段一律拒绝
//     （Referer 允许带路径/查询，那是浏览器导航头的正常形态）；
//   - 无头 CLI 两者都不带，放行。
func loginOriginAllowed(r *http.Request) bool {
	want := requestScheme(r)
	check := func(raw string, strict bool) bool {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" || u.User != nil || u.Scheme != want {
			return false
		}
		if strict && (u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery) {
			return false
		}
		return sameHost(want, u.Host, r.Host)
	}
	if o := r.Header.Get("Origin"); o != "" {
		return check(o, true)
	}
	if ref := r.Header.Get("Referer"); ref != "" {
		return check(ref, false)
	}
	return true
}

// setRetryAfter 给出最早可重试时刻（向上取整秒）；剩余时间未知就不发这个头，
// 尤其不能发 0——那是叫客户端立刻重试，与限流相反。
func setRetryAfter(w http.ResponseWriter, d time.Duration) {
	if d <= 0 {
		return
	}
	w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(d.Seconds()))))
}

// servingHTTPS 判定「这次请求等效于 HTTPS」：TLS 直连，或在反向代理上终止 TLS。
// 反代之后 r.TLS 为空而浏览器看到的是 https Origin，不认 X-Forwarded-Proto 就会把
// 合法登录判成跨源；反过来，某一处漏掉该判定则会在明文连接上下发 Secure cookie
// （浏览器丢弃 → 登录「成功但未登录」）。HSTS、会话 cookie 的 Secure 与 Origin
// 同 Host 比较都走这里，判定只有一份。
func servingHTTPS(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// requestScheme 是 servingHTTPS 的协议名形式，另认 r.URL.Scheme：真实入站请求里它为空，
// 只有测试或内部构造的请求可能标着 https。
func requestScheme(r *http.Request) string {
	if servingHTTPS(r) || strings.EqualFold(r.URL.Scheme, "https") {
		return "https"
	}
	return "http"
}

// sameHost 比较 Origin 的 host[:port] 与请求 Host：省略默认端口时等价
// （https 的 :443 / http 的 :80），其他端口必须逐字相等。
func sameHost(scheme, originHost, reqHost string) bool {
	def := "80"
	if scheme == "https" {
		def = "443"
	}
	return normalizeHost(originHost, def) == normalizeHost(reqHost, def)
}

// normalizeHost 归一成 host:port（小写）；IPv6 字面量用方括号标准形式，
// 因此 "[::1]" 与 "[::1]:443"、"::1" 在默认端口下比较相等。
func normalizeHost(host, defaultPort string) string {
	if h, port, err := net.SplitHostPort(host); err == nil {
		return net.JoinHostPort(strings.ToLower(h), port)
	}
	h := strings.Trim(host, "[]")
	return net.JoinHostPort(strings.ToLower(h), defaultPort)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		// 只有 bearer 凭据时这里没有任何会话可吊销：回 204 等于谎报「已退出」，
		// 那枚 PAT 仍然有效。吊销 PAT 走 DELETE /v1/projects/{id}/tokens/{tid}。
		s.writeErr(w, http.StatusBadRequest, "no_session",
			"logout only revokes cookie sessions; revoke a PAT via the tokens endpoint")
		return
	}
	if lerr := s.cfg.Auth.Logout(r.Context(), c.Value); lerr != nil {
		// 会话没删掉却回 204，客户端会以为已经退出。
		s.internalErr(w, r, "logout", lerr)
		return
	}
	// Secure 与登录同口径：明文回环部署下浏览器会丢弃带 Secure 的删除 cookie，
	// 会话虽已服务端吊销，但客户端状态不即时清。
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: servingHTTPS(r)})
	w.WriteHeader(http.StatusNoContent)
}

// ---------- common lookups ----------

// runOrErr 取 run 并鉴权：不存在写 404，无权写 403；成功返回 (run, true)。
func (s *Server) runOrErr(w http.ResponseWriter, r *http.Request, sub *auth.Subject) (*store.Run, bool) {
	run, err := s.cfg.Store.GetRun(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		s.writeErr(w, http.StatusNotFound, "not_found", "run not found")
		return nil, false
	}
	if err != nil {
		// 读不动库不是「这个 run 不存在」：那样说会把后端故障伪装成账本丢失。
		s.internalErr(w, r, "getRun", err)
		return nil, false
	}
	if !s.can(r.Context(), sub, run.Project, auth.ActionReadRun) {
		s.auditDenied(r, sub.ID, "read_run", run.ID)
		// 与「不存在」同形：403/404 的差异会暴露 run id 是否存在。
		s.writeErr(w, http.StatusNotFound, "not_found", "run not found")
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
	// 归档路径必须符合归档 namespace 的叶子布局且属于这个 run 自己：
	// 首段必须是 run 自己的项目（否则跨项目读证据）、末段必须是 run id；
	// ".." 或形状不对的 archive 一律当作没有归档（否则 artifacts 接口会按它整树打包）。
	if !archive.ValidRelPath(v.Archive) || strings.SplitN(v.Archive, "/", 2)[0] != run.Project ||
		!strings.HasSuffix(v.Archive, "/"+run.ID) {
		return "", false
	}
	dir := filepath.Join(s.cfg.StateDir, filepath.FromSlash(v.Archive))
	if _, err := os.Stat(dir); err != nil {
		return "", false
	}
	// 只认封存归档：未封存的目录可能正在写入，checksums 不完整，读出去就是半份证据。
	if !archive.Sealed(dir) {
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
		b, err := web.FS.ReadFile("login.html")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(b)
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
	sub, err := s.cfg.Auth.Authenticate(r.Context(), c.Value, "")
	if err != nil {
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
	rows := s.renderRunRows(r.Context(), sub)
	html := strings.Replace(string(b), "  <tbody></tbody>", "  <tbody>"+rows+"</tbody>", 1)
	_, _ = w.Write([]byte(html))
}

func (s *Server) renderRunRows(ctx context.Context, sub *auth.Subject) string {
	projects, err := s.cfg.Store.ListProjects(ctx)
	if err != nil {
		return ""
	}
	var b strings.Builder
	for _, p := range projects {
		if !s.can(ctx, sub, p.ID, auth.ActionReadRun) {
			continue
		}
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
			// 表头是 started：排队中的 run 还没开始，不能拿 createdAt 顶替。
			started := "-"
			if !run.StartedAt.IsZero() {
				started = run.StartedAt.Format(time.RFC3339)
			}
			b.WriteString("<tr>")
			for _, cell := range []string{run.ID, run.Project, run.State, status, started} {
				b.WriteString("<td>")
				b.WriteString(html.EscapeString(cell))
				b.WriteString("</td>")
			}
			b.WriteString("</tr>")
		}
	}
	return b.String()
}
