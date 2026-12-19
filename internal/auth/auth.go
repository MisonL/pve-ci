// Package auth provides local accounts, cookie sessions, project tokens,
// roles and audit entries.
package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MisonL/pve-ci/internal/store"
)

var (
	ErrUnauthenticated      = errors.New("auth: unauthenticated")
	ErrForbidden            = errors.New("auth: forbidden")
	ErrLocked               = errors.New("auth: locked")
	ErrBadCredentials       = errors.New("auth: bad credentials")
	ErrAmbiguousCredentials = errors.New("auth: cookie and bearer both present")
)

const (
	sessionTTL    = 12 * time.Hour
	idleTTL       = 2 * time.Hour
	defaultPATTTL = 90 * 24 * time.Hour
	lockWindow    = 5 * time.Minute
	maxFailures   = 5
	rateWindow    = time.Minute
	rateMax       = 10
	pbkdf2Iter    = 600000
	pbkdf2KeyLen  = 32
)

// Subject is an authenticated principal.
type Subject struct {
	ID, Name, OrgRole string
	// TokenProject/TokenRole are set only for PAT authentication and scope
	// the credential to one project.
	TokenProject, TokenRole string
}

// Authenticator owns local accounts and tokens.
type Authenticator struct {
	st  *store.Store
	now func() time.Time

	mu       sync.Mutex
	fails    map[string]failRec
	lockedAt map[string]time.Time
	rates    map[string][]time.Time
	auditAt  map[string]time.Time // 登录失败/限流审计按 IP 节流
}

// NewLocal builds an Authenticator over st.
func NewLocal(st *store.Store, now func() time.Time) *Authenticator {
	if now == nil {
		now = time.Now
	}
	return &Authenticator{st: st, now: now, fails: map[string]failRec{}, lockedAt: map[string]time.Time{}, rates: map[string][]time.Time{}}
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func pbkdf2SHA256(password, salt []byte, iter, keyLen int) []byte {
	prf := hmac.New(sha256.New, password)
	blocks := (keyLen + sha256.Size - 1) / sha256.Size
	out := make([]byte, 0, blocks*sha256.Size)
	for block := 1; block <= blocks; block++ {
		prf.Reset()
		prf.Write(salt)
		prf.Write([]byte{byte(block >> 24), byte(block >> 16), byte(block >> 8), byte(block)})
		u := prf.Sum(nil)
		t := append([]byte(nil), u...)
		for i := 1; i < iter; i++ {
			prf.Reset()
			prf.Write(u)
			u = prf.Sum(u[:0])
			for j := range t {
				t[j] ^= u[j]
			}
		}
		out = append(out, t...)
	}
	return out[:keyLen]
}

// HashPassword returns a pbkdf2-sha256 encoded hash.
func HashPassword(pw string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	dk := pbkdf2SHA256([]byte(pw), salt, pbkdf2Iter, pbkdf2KeyLen)
	return fmt.Sprintf("pbkdf2$sha256$%d$%s$%s", pbkdf2Iter, hex.EncodeToString(salt), hex.EncodeToString(dk)), nil
}

// VerifyPassword checks pw against a stored hash.
func VerifyPassword(stored, pw string) error {
	parts := strings.Split(stored, "$")
	if len(parts) != 5 || parts[0] != "pbkdf2" || parts[1] != "sha256" {
		return ErrUnauthenticated
	}
	iter, err := strconv.Atoi(parts[2])
	if err != nil || iter <= 0 {
		return ErrUnauthenticated
	}
	salt, err := hex.DecodeString(parts[3])
	if err != nil {
		return ErrUnauthenticated
	}
	want, err := hex.DecodeString(parts[4])
	if err != nil {
		return ErrUnauthenticated
	}
	got := pbkdf2SHA256([]byte(pw), salt, iter, len(want))
	if subtle.ConstantTimeCompare(got, want) != 1 {
		return ErrUnauthenticated
	}
	return nil
}

// CreateUser creates a local account; the id is "u_<name>".
func (a *Authenticator) CreateUser(ctx context.Context, name, pw, orgRole string) (string, error) {
	// 必须是组织级角色：RoleRank 认得 maintainer（项目角色），用它建出来的账号
	// org 权限全为 false，登进去什么都干不了。
	if !isOrgRole(orgRole) {
		return "", ErrForbidden
	}
	hash, err := HashPassword(pw)
	if err != nil {
		return "", err
	}
	id := "u_" + name
	if err := a.st.CreateUserRow(ctx, id, name, hash, orgRole); err != nil {
		return "", err
	}
	return id, nil
}

// DisableUser disables an account and revokes all of its credentials.
func (a *Authenticator) DisableUser(ctx context.Context, id string) error {
	if err := a.st.SetUserStatus(ctx, id, "disabled"); err != nil {
		return err
	}
	if err := a.st.DeleteUserSessions(ctx, id); err != nil {
		return err
	}
	return a.st.RevokeTokensForSubject(ctx, id)
}

// ChangePassword rotates a password and revokes existing credentials.
func (a *Authenticator) ChangePassword(ctx context.Context, id, pw string) error {
	u, err := a.st.GetUserByID(ctx, id)
	if err != nil {
		return err
	}
	if u.Status != "active" {
		return ErrForbidden
	}
	hash, err := HashPassword(pw)
	if err != nil {
		return err
	}
	if err := a.st.UpdatePasswordHash(ctx, id, hash); err != nil {
		return err
	}
	if err := a.st.DeleteUserSessions(ctx, id); err != nil {
		return err
	}
	return a.st.RevokeTokensForSubject(ctx, id)
}

func (a *Authenticator) rateOK(ip string) bool {
	now := a.now()
	cut := now.Add(-rateWindow)
	// 清理过期桶，防止换 IP 无限撑大内存。
	for k, ts := range a.rates {
		if len(ts) == 0 || !ts[len(ts)-1].After(cut) {
			delete(a.rates, k)
		}
	}
	if _, exists := a.rates[ip]; !exists {
		// 仍有大量活跃桶时按最后活动时间淘汰最旧的，保留活跃客户端的窗口（插入后不超过 4096）。
		for len(a.rates) >= 4096 {
			oldestKey, oldest := "", time.Time{}
			for k, ts := range a.rates {
				last := ts[len(ts)-1]
				if oldestKey == "" || last.Before(oldest) {
					oldestKey, oldest = k, last
				}
			}
			delete(a.rates, oldestKey)
		}
	}
	list := a.rates[ip]
	kept := list[:0]
	for _, at := range list {
		if at.After(cut) {
			kept = append(kept, at)
		}
	}
	if len(kept) >= rateMax {
		a.rates[ip] = kept
		return false
	}
	a.rates[ip] = append(kept, now)
	return true
}

// Login verifies credentials and creates a cookie session.
func (a *Authenticator) Login(ctx context.Context, name, pw, ua, ip string) (token, csrf string, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	if until, ok := a.lockedAt[name]; ok {
		if now.Before(until) {
			return "", "", ErrLocked
		}
		delete(a.lockedAt, name) // 过期锁顺手清掉
	}
	if !a.rateOK(ip) {
		a.auditLogin(ctx, ip, name, "login_rate_limited")
		return "", "", ErrLocked
	}
	u, err := a.st.GetUserByName(ctx, name)
	if err != nil || u.Status != "active" {
		a.recordFailure(ctx, name, ip)
		return "", "", ErrBadCredentials
	}
	if err := VerifyPassword(u.PasswordHash, pw); err != nil {
		a.recordFailure(ctx, name, ip)
		return "", "", ErrBadCredentials
	}
	delete(a.fails, name)
	delete(a.lockedAt, name)
	token, err = randomHex(32)
	if err != nil {
		return "", "", err
	}
	csrf, err = randomHex(32)
	if err != nil {
		return "", "", err
	}
	sess := store.Session{
		ID: "s_" + mustRandom(8), UserID: u.ID, TokenHash: sha256Hex(token), CSRFHash: sha256Hex(csrf),
		CreatedAt: now, LastSeen: now, ExpiresAt: now.Add(sessionTTL), UA: ua, IP: ip,
	}
	if err := a.st.InsertSession(ctx, sess); err != nil {
		return "", "", err
	}
	_ = a.st.AppendAudit(ctx, u.ID, "login", ip, "ok", nil)
	return token, csrf, nil
}

func mustRandom(n int) string {
	s, err := randomHex(n)
	if err != nil {
		panic(err)
	}
	return s
}

// failRec 是一个用户名的连续失败计数与最近失败时间（超过 lockWindow 视为过期）。
type failRec struct {
	n  int
	at time.Time
}

func (a *Authenticator) recordFailure(ctx context.Context, name, ip string) {
	now := a.now()
	// 失败计数/锁定表按攻击者可控用户名增长：超限先清过期项，
	// 再按最早到期/最旧淘汰，绝不清空整表（否则真实账户的失败计数被洗掉、锁定被绕过）。
	if _, exists := a.fails[name]; !exists {
		if len(a.fails)+len(a.lockedAt) >= 4096 {
			a.pruneAuthState(now)
			// 只淘汰最旧的失败计数，绝不驱逐未过期的锁定（否则刷量能解掉真实账户的锁）。
			for len(a.fails)+len(a.lockedAt) >= 4096 && a.evictOldestFail() {
			}
		}
		if _, locked := a.lockedAt[name]; !locked && len(a.fails)+len(a.lockedAt) >= 4096 {
			// 表满且全是未过期锁定：本窗口不再为新用户名记计数（等锁定过期自然腾出）。
			a.auditLogin(ctx, ip, name, "login_failed")
			return
		}
	}
	rec := a.fails[name]
	if rec.n == 0 || now.Sub(rec.at) > lockWindow {
		rec = failRec{}
	}
	rec.n++
	rec.at = now
	if rec.n >= maxFailures {
		a.lockedAt[name] = now.Add(lockWindow)
		delete(a.fails, name)
	} else {
		a.fails[name] = rec
	}
	a.auditLogin(ctx, ip, name, "login_failed")
}

func (a *Authenticator) pruneAuthState(now time.Time) {
	for k, until := range a.lockedAt {
		if !now.Before(until) {
			delete(a.lockedAt, k)
		}
	}
	for k, rec := range a.fails {
		if now.Sub(rec.at) > lockWindow {
			delete(a.fails, k)
		}
	}
}

func (a *Authenticator) evictOldestFail() bool {
	key := ""
	var oldest time.Time
	for k, rec := range a.fails {
		if key == "" || rec.at.Before(oldest) {
			key, oldest = k, rec.at
		}
	}
	if key == "" {
		return false
	}
	delete(a.fails, key)
	return true
}

// auditLogin 给登录失败/限流留痕，但按 IP 每分钟至多一行（调用方持有 a.mu）。
func (a *Authenticator) auditLogin(ctx context.Context, ip, actor, action string) {
	now := a.now()
	if a.auditAt == nil {
		a.auditAt = map[string]time.Time{}
	}
	if last, ok := a.auditAt[ip]; ok && now.Sub(last) < time.Minute {
		return
	}
	if len(a.auditAt) > 4096 {
		a.auditAt = map[string]time.Time{}
	}
	a.auditAt[ip] = now
	_ = a.st.AppendAudit(ctx, actor, action, ip, "denied", nil)
}

// Authenticate resolves either a cookie session token or a bearer PAT.
func (a *Authenticator) Authenticate(ctx context.Context, token, bearer string) (*Subject, error) {
	if token != "" && bearer != "" {
		return nil, ErrAmbiguousCredentials
	}
	now := a.now()
	if token != "" {
		sess, err := a.st.SessionByHash(ctx, sha256Hex(token))
		if err != nil {
			return nil, ErrUnauthenticated
		}
		if !now.Before(sess.ExpiresAt) || now.Sub(sess.LastSeen) > idleTTL {
			_ = a.st.DeleteSessionByHash(ctx, sess.TokenHash)
			return nil, ErrUnauthenticated
		}
		u, err := a.st.GetUserByID(ctx, sess.UserID)
		if err != nil || u.Status != "active" {
			return nil, ErrUnauthenticated
		}
		if err := a.st.TouchSession(ctx, sess.ID, now); err != nil {
			return nil, err
		}
		return &Subject{ID: u.ID, Name: u.Name, OrgRole: u.OrgRole}, nil
	}
	if bearer != "" {
		tok, err := a.st.TokenByHash(ctx, sha256Hex(bearer))
		if err != nil || !tok.RevokedAt.IsZero() || (!tok.ExpiresAt.IsZero() && !now.Before(tok.ExpiresAt)) {
			return nil, ErrUnauthenticated
		}
		u, err := a.st.GetUserByID(ctx, tok.Subject)
		if err != nil || u.Status != "active" {
			return nil, ErrUnauthenticated
		}
		return &Subject{ID: u.ID, Name: u.Name, OrgRole: u.OrgRole, TokenProject: tok.ProjectID, TokenRole: tok.Role}, nil
	}
	return nil, ErrUnauthenticated
}

// CheckCSRF 校验 cookie 会话的 CSRF 令牌（常量时间比较）。
func (a *Authenticator) CheckCSRF(ctx context.Context, token, csrf string) error {
	if token == "" || csrf == "" {
		return ErrUnauthenticated
	}
	sess, err := a.st.SessionByHash(ctx, sha256Hex(token))
	if err != nil {
		return ErrUnauthenticated
	}
	if subtle.ConstantTimeCompare([]byte(sess.CSRFHash), []byte(sha256Hex(csrf))) != 1 {
		return ErrForbidden
	}
	return nil
}

// Logout deletes the current cookie session.
func (a *Authenticator) Logout(ctx context.Context, token string) error {
	return a.st.DeleteSessionByHash(ctx, sha256Hex(token))
}

// CreateToken issues a PAT after enforcing the issuer's role ceiling.
func (a *Authenticator) CreateToken(ctx context.Context, issuer *Subject, projectID, role string, ttl time.Duration) (id, plain string, err error) {
	if issuer == nil {
		return "", "", ErrForbidden
	}
	// 签发者自身的有效角色（PAT 以登记角色为硬上限）。
	eff := issuer.OrgRole
	if issuer.TokenRole != "" && RoleRank(issuer.TokenRole) < RoleRank(eff) {
		eff = issuer.TokenRole
	}
	if projectID != "" {
		if RoleRank(role) == 0 || !isProjectRole(role) {
			return "", "", ErrForbidden
		}
		// 项目级 PAT 只能在自己的项目里继续签发，且不得越出自身角色。
		if issuer.TokenProject != "" && issuer.TokenProject != projectID {
			return "", "", ErrForbidden
		}
		pr, err := a.st.ProjectRole(ctx, issuer.ID, projectID)
		if err != nil {
			if eff != "admin" {
				return "", "", ErrForbidden
			}
			pr = "admin" // org admin 不是项目成员也能签发（组织级覆盖）
		}
		if issuer.TokenProject != "" && RoleRank(issuer.TokenRole) < RoleRank(pr) {
			pr = issuer.TokenRole
		}
		// Project admins may issue at most their own project role; org admins
		// may issue any project role (org-level override).
		if eff != "admin" && (pr != "admin" || RoleRank(role) > RoleRank(pr)) {
			return "", "", ErrForbidden
		}
	} else {
		if !isOrgRole(role) {
			return "", "", ErrForbidden
		}
		if eff != "admin" || RoleRank(role) > RoleRank(eff) {
			return "", "", ErrForbidden
		}
	}
	if ttl <= 0 {
		ttl = defaultPATTTL
	}
	plain, err = randomHex(32)
	if err != nil {
		return "", "", err
	}
	now := a.now()
	tok := store.Token{
		ID: "t_" + mustRandom(8), ProjectID: projectID, Subject: issuer.ID, Role: role,
		SecretHash: sha256Hex(plain), CreatedAt: now, ExpiresAt: now.Add(ttl),
	}
	if err := a.st.InsertToken(ctx, tok); err != nil {
		return "", "", err
	}
	if err := a.st.AppendAudit(ctx, issuer.ID, "token_created", tok.ID, "ok", nil); err != nil {
		return "", "", err
	}
	return tok.ID, plain, nil
}

func isOrgRole(role string) bool {
	switch role {
	case "viewer", "runner", "admin":
		return true
	}
	return false
}

func isProjectRole(role string) bool {
	switch role {
	case "viewer", "runner", "maintainer", "admin":
		return true
	}
	return false
}

// RevokeToken revokes one PAT.
func (a *Authenticator) RevokeToken(ctx context.Context, projectID, id string) error {
	if err := a.st.RevokeToken(ctx, projectID, id); err != nil {
		return err
	}
	return a.st.AppendAudit(ctx, "system", "token_revoked", id, "ok", nil)
}

// Audit records one audit entry.
func (a *Authenticator) Audit(ctx context.Context, actor, action, target, result string, detail map[string]any) error {
	return a.st.AppendAudit(ctx, actor, action, target, result, detail)
}
