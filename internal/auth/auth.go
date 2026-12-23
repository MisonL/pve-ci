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
	"io"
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
	ErrRateLimited          = errors.New("auth: rate limited")
	ErrBadCredentials       = errors.New("auth: bad credentials")
	ErrAmbiguousCredentials = errors.New("auth: cookie and bearer both present")
	ErrWeakPassword         = errors.New("auth: weak password")
	ErrBadUserName          = errors.New("auth: invalid user name")
)

const (
	sessionTTL    = 12 * time.Hour
	idleTTL       = 2 * time.Hour
	defaultPATTTL = 90 * 24 * time.Hour
	lockWindow    = 5 * time.Minute
	maxFailures   = 5
	// globalSlowThreshold：同一用户名跨 IP 的失败次数达到它后开始递增延迟。
	globalSlowThreshold = 10
	// MaxUserNameLen：账号名长度上限（登录侧按坏凭据拒绝，建号侧必须同口径拒绝，
	// 否则建得出来但永远登不上；同时防超长键撑爆内存表）。
	MaxUserNameLen = 256
	// MinPasswordLen：口令长度下限，建号与改口令共用（server HTTP 与离线 CLI 同源）。
	MinPasswordLen = 8
	rateWindow     = time.Minute
	rateMax        = 10
	pbkdf2Iter     = 600000
	pbkdf2KeyLen   = 32
)

// decoyHash 是未知用户名登录时"验证"的固定哈希：不存在的账号也走一遍同样的
// PBKDF2 计算，响应时间不暴露账号是否存在（时序侧信道）。口令是编造的，不是凭据。
const decoyHash = "pbkdf2$sha256$600000$0ae07b3ce3c45659ac90c11866081661$ef746389f98dfbb7a3b258ef68775fa36c655f2c3b6c04c28264185cdb7d1b5d"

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
	// verify 校验口令哈希（默认 VerifyPassword）；测试注入慢速实现验证锁外计算。
	verify func(passwordHash, password string) error

	mu       sync.Mutex
	fails    map[string]failRec
	lockedAt map[string]time.Time
	rates    map[string][]time.Time
	auditAt  map[string]time.Time // 登录失败/限流审计按 IP 节流
	// logs 是运行日志出口（可选，nil 时静默）：非致命的存储错误要能看见，不能被吞掉。
	logs io.Writer
	// inflight 记录正在校验中的尝试数（按 failKey）：锁检查与失败记录之间的并发窗口
	// 会把锁定阈值放大到"maxFailures + 并发数"，这里把在途尝试计入阈值。
	inflight map[string]int
	// globalFails 按用户名统计跨 IP 的失败次数：锁定按（用户名, IP）计后，分布式
	// 猜口令不再被锁挡住，这里用递增延迟（不锁定）把单账号的尝试速率压下来。
	globalFails map[string]failRec
	// sleep 是延迟实现（默认 time.Sleep）；测试注入以记录时长。
	sleep func(time.Duration)
}

// NewLocal builds an Authenticator over st.
func NewLocal(st *store.Store, now func() time.Time) *Authenticator {
	if now == nil {
		now = time.Now
	}
	return &Authenticator{st: st, now: now, verify: VerifyPassword, sleep: time.Sleep,
		fails: map[string]failRec{}, lockedAt: map[string]time.Time{}, rates: map[string][]time.Time{},
		globalFails: map[string]failRec{}, inflight: map[string]int{}}
}

// WithLog 设置运行日志出口（链式，避免改动 NewLocal 签名波及既有调用与测试）。
func (a *Authenticator) WithLog(w io.Writer) *Authenticator {
	a.logs = w
	return a
}

func (a *Authenticator) logf(format string, args ...any) {
	if a.logs == nil {
		return
	}
	fmt.Fprintf(a.logs, "auth: "+format+"\n", args...)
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
	if err := validateAccount(name, pw); err != nil {
		return "", err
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
	return a.st.DisableUserTx(ctx, id, a.now())
}

// EnableUser 重新启用被停用的账号。停用（DisableUser）吊销了该账号的全部会话与 PAT，
// 所以恢复的只是「可以重新登录」：既有令牌不会回来。账号不存在返回 store.ErrNotFound。
func (a *Authenticator) EnableUser(ctx context.Context, id string) error {
	u, err := a.st.GetUserByID(ctx, id)
	if err != nil {
		return err
	}
	if u.Status == "active" {
		return nil // 幂等：重复启用不报错，便于脚本重试
	}
	return a.st.SetUserStatus(ctx, id, "active")
}

// validateAccount 是建号/改口令共用的口径：名字必须是非空、≤MaxUserNameLen 的串
// （登录侧对超长名按坏凭据拒绝），口令至少 MinPasswordLen。
func validateAccount(name, pw string) error {
	if name == "" || len(name) > MaxUserNameLen {
		return ErrBadUserName
	}
	if len(pw) < MinPasswordLen {
		return ErrWeakPassword
	}
	return nil
}

// ChangePassword rotates a password and revokes existing credentials.
func (a *Authenticator) ChangePassword(ctx context.Context, id, pw string) error {
	if len(pw) < MinPasswordLen {
		return ErrWeakPassword
	}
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
	// 改口令与吊销旧会话/令牌必须同一事务：中途失败会让旧口令或旧 PAT 复活。
	return a.st.ChangePasswordTx(ctx, id, hash, a.now())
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

// LockRetryAfter 返回该 (用户名, IP) 距离锁定过期的剩余时间；没有锁定返回 0。
func (a *Authenticator) LockRetryAfter(name, ip string) time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	until, ok := a.lockedAt[failKey(name, ip)]
	if !ok {
		return 0
	}
	d := until.Sub(a.now())
	if d < 0 {
		return 0
	}
	return d
}

// RateRetryAfter 返回该 IP 距速率窗口腾出名额的剩余时间（429 的 Retry-After）；没有限流返回 0。
func (a *Authenticator) RateRetryAfter(ip string) time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	list := a.rates[ip]
	if len(list) == 0 {
		return 0
	}
	now := a.now()
	cut := now.Add(-rateWindow)
	i := 0
	for i < len(list) && !list[i].After(cut) {
		i++
	}
	if len(list)-i < rateMax {
		return 0
	}
	d := list[i].Add(rateWindow).Sub(now)
	if d < 0 {
		return 0
	}
	return d
}

func (a *Authenticator) Login(ctx context.Context, name, pw, ua, ip string) (token, csrf string, err error) {
	// 用户名来自请求体（最大 4MiB）。超长名字不可能命中任何账号，必须在限流检查、
	// 失败计数表和本方法的任何审计之前拒绝：否则它会作为 4MiB 的键长期驻留在内存表里，
	// 并被 !rateOK 分支的审计原样写进永久表 audit_log.actor。
	if len(name) > MaxUserNameLen {
		return "", "", ErrBadCredentials
	}
	now := a.now()
	key := failKey(name, ip)
	// 锁检查与失败记录不在同一临界区（PBKDF2 移出锁的代价），放大窗口由 inflight
	// 计数补上：在途尝试计入 maxFailures 阈值，并发请求不会让锁定延后。
	a.mu.Lock()
	if until, ok := a.lockedAt[key]; ok {
		if now.Before(until) {
			a.mu.Unlock()
			return "", "", ErrLocked
		}
		delete(a.lockedAt, key) // 过期锁顺手清掉
	}
	rateOK := a.rateOK(ip)
	if rateOK && a.fails[key].n+a.inflight[key] >= maxFailures {
		// 在途尝试也计入阈值：否则同一窗口内的并发请求都能通过锁检查。
		a.mu.Unlock()
		return "", "", ErrLocked
	}
	if rateOK {
		a.inflight[key]++
	}
	// 跨 IP 的连续失败：对同一用户名的校验加递增延迟（250ms×步长，上限 2s），
	// 不锁定（避免被用来锁死任意账号），但把分布式猜口令的速率压到可检测范围。
	delay := time.Duration(0)
	if rec, ok := a.globalFails[name]; ok && rec.n >= globalSlowThreshold {
		steps := rec.n - globalSlowThreshold + 1
		if steps > 8 {
			steps = 8
		}
		delay = time.Duration(steps) * 250 * time.Millisecond
	}
	a.mu.Unlock()
	if !rateOK {
		a.mu.Lock()
		writeAudit := a.auditLoginLocked(ctx, ip, name, "login_rate_limited")
		a.mu.Unlock()
		writeAudit()
		// 429 与 423 语义不同：按 IP 的速率窗口（429）不是账号锁定（423），
		// 客户端按 Retry-After 退避，不应把这两件事混成一个错误。
		return "", "", ErrRateLimited
	}
	defer func() {
		a.mu.Lock()
		if a.inflight[key] > 0 {
			a.inflight[key]--
		}
		if a.inflight[key] == 0 {
			delete(a.inflight, key)
		}
		a.mu.Unlock()
	}()
	if delay > 0 && a.sleep != nil {
		a.sleep(delay)
	}
	u, err := a.st.GetUserByName(ctx, name)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		// 存储故障不是「账号不存在」：不能拿 401 掩盖后端故障，也不走诱饵哈希。
		return "", "", err
	}
	if err != nil || u.Status != "active" {
		// 未知/停用账号：用固定诱饵哈希走一遍同样代价的计算，避免时序泄露。
		_ = a.verify(decoyHash, pw)
		a.mu.Lock()
		writeAudit := a.recordFailure(ctx, name, ip)
		a.mu.Unlock()
		writeAudit()
		return "", "", ErrBadCredentials
	}
	if err := a.verify(u.PasswordHash, pw); err != nil {
		a.mu.Lock()
		writeAudit := a.recordFailure(ctx, name, ip)
		a.mu.Unlock()
		writeAudit()
		return "", "", ErrBadCredentials
	}
	a.mu.Lock()
	delete(a.fails, key)
	delete(a.lockedAt, key)
	delete(a.globalFails, name)
	token, err = randomHex(32)
	if err != nil {
		a.mu.Unlock()
		return "", "", err
	}
	csrf, err = randomHex(32)
	a.mu.Unlock()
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

// failKey 是失败计数/锁定的键：用户名 + 来源 IP。只用用户名时，攻击者反复
// 失败可以锁死任意账号（受害者连正确口令都进不来）。
func failKey(name, ip string) string { return name + "|" + ip }

// failRec 是一个（用户名, IP）的连续失败计数与最近失败时间（超过 lockWindow 视为过期）。
type failRec struct {
	n  int
	at time.Time
}

// recordFailure 更新失败计数/锁定状态（调用方持有 a.mu），返回应在释放锁之后调用的
// 审计写入闭包：审计 DB 写不能留在 a.mu 里，否则一次慢写会把所有登录串行化。
func (a *Authenticator) recordFailure(ctx context.Context, name, ip string) func() {
	now := a.now()
	key := failKey(name, ip)
	// 失败计数/锁定表按攻击者可控用户名增长：超限先清过期项，
	// 再按最早到期/最旧淘汰，绝不清空整表（否则真实账户的失败计数被洗掉、锁定被绕过）。
	if _, exists := a.fails[key]; !exists {
		if len(a.fails)+len(a.lockedAt) >= 4096 {
			a.pruneAuthState(now)
			// 只淘汰最旧的失败计数，绝不驱逐未过期的锁定（否则刷量能解掉真实账户的锁）。
			for len(a.fails)+len(a.lockedAt) >= 4096 && a.evictOldestFail() {
			}
		}
		if _, locked := a.lockedAt[key]; !locked && len(a.fails)+len(a.lockedAt) >= 4096 {
			// 表满且全是未过期锁定：本窗口不再为新用户名记计数（等锁定过期自然腾出）。
			return a.auditLoginLocked(ctx, ip, name, "login_failed")
		}
	}
	// 跨 IP 的用户名级计数：容量上限与 fails 同口径，超限先清过期项。
	if _, exists := a.globalFails[name]; !exists && len(a.globalFails) >= 4096 {
		a.pruneGlobalFails(now)
		for len(a.globalFails) >= 4096 {
			if !a.evictOldestGlobalFail() {
				break
			}
		}
	}
	grec := a.globalFails[name]
	if grec.n == 0 || now.Sub(grec.at) > lockWindow {
		grec = failRec{}
	}
	grec.n++
	grec.at = now
	a.globalFails[name] = grec
	rec := a.fails[key]
	if rec.n == 0 || now.Sub(rec.at) > lockWindow {
		rec = failRec{}
	}
	rec.n++
	rec.at = now
	if rec.n >= maxFailures {
		a.lockedAt[key] = now.Add(lockWindow)
		delete(a.fails, key)
	} else {
		a.fails[key] = rec
	}
	return a.auditLoginLocked(ctx, ip, name, "login_failed")
}

func (a *Authenticator) pruneGlobalFails(now time.Time) {
	for k, rec := range a.globalFails {
		if now.Sub(rec.at) > lockWindow {
			delete(a.globalFails, k)
		}
	}
}

func (a *Authenticator) evictOldestGlobalFail() bool {
	key := ""
	var oldest time.Time
	for k, rec := range a.globalFails {
		if key == "" || rec.at.Before(oldest) {
			key, oldest = k, rec.at
		}
	}
	if key == "" {
		return false
	}
	delete(a.globalFails, key)
	return true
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
// auditLogin 在 a.mu 内调用：先按 IP 限频判定，释放锁之后再做 DB 写，
// 避免 PBKDF2 之外再让登录串行化在审计写上。
func (a *Authenticator) auditLoginLocked(ctx context.Context, ip, actor, action string) func() {
	now := a.now()
	if a.auditAt == nil {
		a.auditAt = map[string]time.Time{}
	}
	if last, ok := a.auditAt[ip]; ok && now.Sub(last) < time.Minute {
		return func() {}
	}
	if len(a.auditAt) > 4096 {
		a.auditAt = map[string]time.Time{}
	}
	a.auditAt[ip] = now
	return func() { _ = a.st.AppendAudit(ctx, actor, action, ip, "denied", nil) }
}

// Authenticate resolves either a cookie session token or a bearer PAT.
func (a *Authenticator) Authenticate(ctx context.Context, token, bearer string) (*Subject, error) {
	if token != "" && bearer != "" {
		return nil, ErrAmbiguousCredentials
	}
	now := a.now()
	if token != "" {
		sess, err := a.st.SessionByHash(ctx, sha256Hex(token))
		if errors.Is(err, store.ErrNotFound) {
			return nil, ErrUnauthenticated
		}
		if err != nil {
			return nil, err
		}
		if !now.Before(sess.ExpiresAt) || now.Sub(sess.LastSeen) > idleTTL {
			_ = a.st.DeleteSessionByHash(ctx, sess.TokenHash)
			return nil, ErrUnauthenticated
		}
		u, err := a.st.GetUserByID(ctx, sess.UserID)
		if errors.Is(err, store.ErrNotFound) {
			return nil, ErrUnauthenticated
		}
		if err != nil {
			return nil, err
		}
		if u.Status != "active" {
			return nil, ErrUnauthenticated
		}
		if err := a.st.TouchSession(ctx, sess.ID, now); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return nil, ErrUnauthenticated
			}
			return nil, err
		}
		return &Subject{ID: u.ID, Name: u.Name, OrgRole: u.OrgRole}, nil
	}
	if bearer != "" {
		tok, err := a.st.TokenByHash(ctx, sha256Hex(bearer))
		if errors.Is(err, store.ErrNotFound) {
			return nil, ErrUnauthenticated
		}
		if err != nil {
			return nil, err
		}
		if !tok.RevokedAt.IsZero() || (!tok.ExpiresAt.IsZero() && !now.Before(tok.ExpiresAt)) {
			return nil, ErrUnauthenticated
		}
		u, err := a.st.GetUserByID(ctx, tok.Subject)
		if errors.Is(err, store.ErrNotFound) {
			return nil, ErrUnauthenticated
		}
		if err != nil {
			return nil, err
		}
		if u.Status != "active" {
			return nil, ErrUnauthenticated
		}
		// 记录「这枚 PAT 最近被用过」（spec §25.3，节流见 store.TouchToken）。
		// 写失败不影响认证决定：令牌与账号状态都已经核过了，last_used 只是回收孤儿凭据时
		// 的依据；为一次记账写失败把在用集成打挂是反的。
		if terr := a.st.TouchToken(ctx, tok.ID, now); terr != nil {
			a.logf("touch token %s: %v", tok.ID, terr)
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
	if errors.Is(err, store.ErrNotFound) {
		return ErrUnauthenticated
	}
	if err != nil {
		return err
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
		// 通过 PAT 签发时，该 PAT 自身角色是硬上限（org 级和项目级都一样）：
		// 否则一枚 viewer/runner 凭据能换出 project admin 凭据。会话登录没有
		// TokenRole，上限只由项目内角色决定（spec §1322）。
		if issuer.TokenRole != "" && RoleRank(eff) < RoleRank(pr) {
			pr = eff
		}
		// spec §1322：项目角色只能 project admin 签发且不得高于自己当前角色 ——
		// 「当前角色」指项目内角色，org 角色低（runner）的项目 admin 仍可签发；
		// org admin 可覆盖签发（上面的 org admin 分支）。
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
	if err := a.st.InsertTokenAudited(ctx, tok, issuer.ID, "token_created", tok.ID); err != nil {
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
