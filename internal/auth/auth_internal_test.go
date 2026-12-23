package auth

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/store"
)

// 登录失败/锁定/限流的内存表必须有界：攻击者换用户名/换 IP 不能无限撑大内存。
func TestAuthMapsBounded(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir()+"/state.db", store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1781000000, 0)
	a := NewLocal(st, func() time.Time { return now })

	a.mu.Lock()
	for i := 0; i < 5000; i++ {
		a.recordFailure(ctx, fmt.Sprintf("u%d", i), "192.0.2.9")
	}
	a.mu.Unlock()
	if n := len(a.fails) + len(a.lockedAt); n > 4096 {
		t.Fatalf("fails+lockedAt grew to %d, want <= 4096", n)
	}

	for i := 0; i < 5000; i++ {
		a.rateOK(fmt.Sprintf("198.51.%d.%d", i/256, i%256))
	}
	if n := len(a.rates); n > 4096 {
		t.Fatalf("rates grew to %d, want <= 4096", n)
	}
}

// 垃圾用户名刷满锁定表不能清掉真实账户的失败计数（否则锁定可被绕过）。
func TestAuthLockoutNotBypassedByFlood(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir()+"/state.db", store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1781000000, 0)
	a := NewLocal(st, func() time.Time { return now })
	a.mu.Lock()
	// 先锁上真实账户，再用垃圾用户名刷量：已有锁定不能被洗掉。
	for j := 0; j < maxFailures; j++ {
		a.recordFailure(ctx, "admin", "192.0.2.9")
	}
	if _, locked := a.lockedAt[failKey("admin", "192.0.2.9")]; !locked {
		t.Fatal("admin must lock after maxFailures")
	}
	for i := 0; i < 5000; i++ {
		a.recordFailure(ctx, fmt.Sprintf("junk%d", i), "192.0.2.9")
	}
	a.mu.Unlock()
	if _, locked := a.lockedAt[failKey("admin", "192.0.2.9")]; !locked {
		t.Fatalf("flood evicted admin's lock: fails=%d locked=%d", len(a.fails), len(a.lockedAt))
	}
	if n := len(a.fails) + len(a.lockedAt); n > 4096 {
		t.Fatalf("maps grew to %d, want <= 4096", n)
	}
}

// 锁定表被未过期锁定占满时：新用户名本窗口不计数、表不增长；锁定过期后自然腾出。
func TestAuthLockTableFullSkipsNewNames(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir()+"/state.db", store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1781000000, 0)
	a := NewLocal(st, func() time.Time { return now })
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := 0; i < 4096; i++ {
		name := fmt.Sprintf("lock%d", i)
		for j := 0; j < maxFailures; j++ {
			a.recordFailure(ctx, name, "192.0.2.9")
		}
	}
	if len(a.lockedAt) != 4096 || len(a.fails) != 0 {
		t.Fatalf("setup: locked=%d fails=%d", len(a.lockedAt), len(a.fails))
	}
	a.recordFailure(ctx, "newbie", "192.0.2.9")
	if _, ok := a.fails[failKey("newbie", "192.0.2.9")]; ok {
		t.Fatal("new name must not be counted while lock table is full")
	}
	if _, ok := a.lockedAt[failKey("newbie", "192.0.2.9")]; ok {
		t.Fatal("new name must not lock while table is full")
	}
	if n := len(a.fails) + len(a.lockedAt); n != 4096 {
		t.Fatalf("table grew to %d", n)
	}
}

// 失败计数表满时：最旧记录被淘汰、新名仍被记录；已有失败记录仍正常递增（不会被新名挤掉）。
func TestAuthFailEvictionKeepsOldestPolicy(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir()+"/state.db", store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	base := time.Unix(1781000000, 0)
	cur := base
	a := NewLocal(st, func() time.Time { return cur })
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := 0; i < 4096; i++ {
		cur = base.Add(time.Duration(i) * time.Nanosecond)
		a.recordFailure(ctx, fmt.Sprintf("f%d", i), "192.0.2.9")
	}
	if len(a.fails) != 4096 {
		t.Fatalf("setup: fails=%d", len(a.fails))
	}
	a.recordFailure(ctx, "f100", "192.0.2.9")
	if a.fails[failKey("f100", "192.0.2.9")].n != 2 {
		t.Fatalf("existing fail record must still increment when full: %+v", a.fails[failKey("f100", "192.0.2.9")])
	}
	if len(a.fails) != 4096 {
		t.Fatalf("fails=%d after increment", len(a.fails))
	}
	cur = base.Add(4096 * time.Nanosecond)
	a.recordFailure(ctx, "f4096", "192.0.2.9")
	if _, ok := a.fails[failKey("f4096", "192.0.2.9")]; !ok {
		t.Fatal("new name must be recorded when table is full of fail records")
	}
	if _, ok := a.fails[failKey("f0", "192.0.2.9")]; ok {
		t.Fatal("oldest fail record must be evicted")
	}
	if len(a.fails) != 4096 {
		t.Fatalf("fails=%d after eviction", len(a.fails))
	}
}

// 登录的 PBKDF2 在全局锁外执行：此前整个 Login 持 a.mu，一次 600k 轮的计算
// 把其它所有登录/认证串行化，并发登录从 O(1) 变成排队。
func TestLoginVerifiesOutsideLock(t *testing.T) {
	a, _ := newAuthInternal(t)
	var entered, maxSeen atomic.Int64
	a.verify = func(hash, pw string) error {
		n := entered.Add(1)
		for {
			m := maxSeen.Load()
			if n <= m || maxSeen.CompareAndSwap(m, n) {
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
		entered.Add(-1)
		return errors.New("bad password")
	}
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _, _ = a.Login(ctx, fmt.Sprintf("user%d", i), "wrong", "ua", "192.0.2.5")
		}(i)
	}
	wg.Wait()
	if maxSeen.Load() < 2 {
		t.Fatalf("password checks serialized (max concurrent = %d): PBKDF2 must run outside a.mu", maxSeen.Load())
	}
}

// 未知用户名也要跑一遍 PBKDF2（固定诱饵哈希）：否则响应时间暴露账号是否存在。
func TestLoginRunsDummyVerifyForUnknownUser(t *testing.T) {
	a, _ := newAuthInternal(t)
	var calls atomic.Int64
	a.verify = func(hash, pw string) error {
		calls.Add(1)
		return errors.New("bad password")
	}
	if _, _, err := a.Login(context.Background(), "no-such-user", "pw", "ua", "192.0.2.9"); !errors.Is(err, ErrBadCredentials) {
		t.Fatalf("want bad credentials, got %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("unknown user must still run a password hash (calls=%d)", calls.Load())
	}
}

func newAuthInternal(t *testing.T) (*Authenticator, *store.Store) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(t.TempDir()+"/state.db", store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	a := NewLocal(st, nil)
	if _, err := a.CreateUser(ctx, "admin", "pw-admin-12", "admin"); err != nil {
		t.Fatal(err)
	}
	return a, st
}

// 锁定按（用户名, IP）后，跨 IP 的连续失败用递增延迟补偿（不锁定，避免被用来锁死账号）。
func TestGlobalFailuresSlowLogin(t *testing.T) {
	a, _ := newAuthInternal(t)
	var slept time.Duration
	a.sleep = func(d time.Duration) { slept += d }
	ctx := context.Background()
	for i := 0; i < globalSlowThreshold; i++ {
		ip := fmt.Sprintf("198.51.100.%d", i+1)
		if _, _, err := a.Login(ctx, "admin", "wrong", "ua", ip); !errors.Is(err, ErrBadCredentials) {
			t.Fatalf("failure %d: %v", i, err)
		}
	}
	if slept != 0 {
		t.Fatalf("below threshold must not delay, slept=%v", slept)
	}
	slept = 0
	if _, _, err := a.Login(ctx, "admin", "pw-admin-12", "ua", "198.51.100.99"); err != nil {
		t.Fatalf("correct login after distributed failures: %v", err)
	}
	if slept < 250*time.Millisecond {
		t.Fatalf("distributed failures must add a delay, slept=%v", slept)
	}
	// 成功登录清零计数：下一次不再延迟。
	slept = 0
	if _, _, err := a.Login(ctx, "admin", "pw-admin-12", "ua", "198.51.100.98"); err != nil {
		t.Fatal(err)
	}
	if slept != 0 {
		t.Fatalf("success must reset global failure counter, slept=%v", slept)
	}
}

// 超长用户名来自请求体：不查库、不进内存表，直接按坏凭据处理。
func TestLoginRejectsOverlongUserName(t *testing.T) {
	a, _ := newAuthInternal(t)
	if _, _, err := a.Login(context.Background(), strings.Repeat("a", 300), "pw", "ua", "198.51.100.7"); !errors.Is(err, ErrBadCredentials) {
		t.Fatalf("err = %v", err)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.fails)+len(a.globalFails) != 0 {
		t.Fatalf("overlong name must not enter failure tables: fails=%d global=%d", len(a.fails), len(a.globalFails))
	}
}

// 并发的在途尝试也计入锁定阈值：否则同一窗口内的请求都能通过锁检查，阈值被放大。
func TestInflightAttemptsCountTowardLockout(t *testing.T) {
	a, _ := newAuthInternal(t)
	ctx := context.Background()
	release := make(chan struct{})
	var entered atomic.Int64
	a.verify = func(hash, pw string) error {
		entered.Add(1)
		<-release
		return errors.New("bad password")
	}
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, _ = a.Login(ctx, "admin", "wrong", "ua", "198.51.100.50")
		}()
	}
	deadline := time.Now().Add(5 * time.Second)
	for entered.Load() < 5 {
		if time.Now().After(deadline) {
			t.Fatalf("only %d verifications entered", entered.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
	// 第 6 个请求：失败计数 0 + 在途 5 >= maxFailures，必须在进入校验前被拒。
	if _, _, err := a.Login(ctx, "admin", "wrong", "ua", "198.51.100.50"); !errors.Is(err, ErrLocked) {
		t.Fatalf("6th concurrent attempt must be locked out, got %v", err)
	}
	if got := entered.Load(); got != 5 {
		t.Fatalf("locked attempt must not reach password verification (entered=%d)", got)
	}
	close(release)
	wg.Wait()
}

// R2-SRV-16：停用→重新启用、改口令后，旧会话与旧 PAT 都不得复活。
func TestDisableEnableAndPasswordChangeDoNotReviveOldCredentials(t *testing.T) {
	a, st := newAuthInternal(t)
	ctx := context.Background()
	uid, err := a.CreateUser(ctx, "alice", "pw-alice-1", "runner")
	if err != nil {
		t.Fatal(err)
	}
	sess, _, err := a.Login(ctx, "alice", "pw-alice-1", "cli", "192.0.2.5")
	if err != nil {
		t.Fatal(err)
	}
	tokID, pat, err := a.CreateToken(ctx, &Subject{ID: uid, Name: "alice", OrgRole: "admin"}, "", "runner", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.DisableUser(ctx, uid); err != nil {
		t.Fatal(err)
	}
	if err := a.EnableUser(ctx, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Authenticate(ctx, sess, ""); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("old session revived after disable/enable: %v", err)
	}
	if _, err := a.Authenticate(ctx, "", pat); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("old PAT revived after disable/enable: %v", err)
	}
	if err := a.ChangePassword(ctx, uid, "pw-alice-2"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.Login(ctx, "alice", "pw-alice-1", "cli", "192.0.2.5"); !errors.Is(err, ErrBadCredentials) {
		t.Fatalf("old password still works: %v", err)
	}
	if _, err := a.Authenticate(ctx, "", pat); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("old PAT survived password change: %v", err)
	}
	toks, err := st.ListTokens(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, tk := range toks {
		if tk.ID == tokID {
			found = true
			if tk.RevokedAt.IsZero() {
				t.Fatalf("token %s not revoked", tokID)
			}
		}
	}
	if !found {
		t.Fatalf("token %s disappeared from the store", tokID)
	}
}

// R2-SRV-12：按 IP 的速率窗口不是账号锁定 —— 前者是「你发太快了」(429)，
// 后者是「这个账号被锁了」(423)。混成一个错误，客户端就无法区分退避还是换凭据。
func TestRateLimitedLoginIsDistinctFromLockout(t *testing.T) {
	a, _ := newAuthInternal(t)
	ctx := context.Background()
	var err error
	for i := 0; i < 11; i++ {
		_, _, err = a.Login(ctx, fmt.Sprintf("probe%d", i), "wrong-password", "ua", "198.51.100.77")
		if i < 10 && !errors.Is(err, ErrBadCredentials) {
			t.Fatalf("attempt %d: %v, want bad credentials", i, err)
		}
	}
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("11th attempt: %v, want ErrRateLimited", err)
	}
	if d := a.RateRetryAfter("198.51.100.77"); d <= 0 {
		t.Fatalf("RateRetryAfter = %v, want > 0", d)
	}
	// 换一个 IP：不受这个窗口影响，也不该被记成锁定。
	if _, _, err := a.Login(ctx, "probe0", "wrong-password", "ua", "198.51.100.78"); errors.Is(err, ErrLocked) {
		t.Fatalf("other IP inherited the rate window: %v", err)
	}
}

// R2-SRV-19：审计的 DB 写不能在 a.mu 里 —— 一次慢写会把所有登录串行化。
func TestRecordFailureDefersAuditWriteOutsideLock(t *testing.T) {
	a, st := newAuthInternal(t)
	ctx := context.Background()
	a.mu.Lock()
	writeAudit := a.recordFailure(ctx, "admin", "198.51.100.79")
	if n, _ := st.CountAudit(ctx, "login_failed"); n != 0 {
		a.mu.Unlock()
		t.Fatal("recordFailure must not write the audit row while the lock is held")
	}
	a.mu.Unlock()
	writeAudit()
	if n, _ := st.CountAudit(ctx, "login_failed"); n != 1 {
		t.Fatalf("after releasing the lock the audit row must be written, got %d", n)
	}
}

// R2-SRV-10：令牌与签发审计必须同事务。审计写失败时留下孤儿令牌，
// 等于凭空多出一枚没人知道、也没法通过正常路径吊销的凭据。
func TestCreateTokenAuditFailureLeavesNoToken(t *testing.T) {
	t.Setenv("PVE_CI_FAULT_ALLOW", "1")
	t.Setenv("PVE_CI_FAULT", "audit_fail")
	a, st := newAuthInternal(t)
	ctx := context.Background()
	if _, _, err := a.CreateToken(ctx, &Subject{ID: "u_admin", Name: "admin", OrgRole: "admin"},
		"p1", "runner", time.Hour); err == nil {
		t.Fatal("audit_fail must fail the issuance")
	}
	toks, err := st.ListTokens(ctx, "p1")
	if err != nil {
		t.Fatal(err)
	}
	if len(toks) != 0 {
		t.Fatalf("orphan tokens after failed issuance: %d", len(toks))
	}
}
