package auth

import (
	"context"
	"fmt"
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
	for i := 0; i < 10000; i++ {
		name := fmt.Sprintf("junk%d", i)
		for j := 0; j < maxFailures; j++ {
			a.recordFailure(ctx, name, "192.0.2.9")
		}
	}
	for j := 0; j < maxFailures; j++ {
		a.recordFailure(ctx, "admin", "192.0.2.9")
	}
	a.mu.Unlock()
	if _, locked := a.lockedAt["admin"]; !locked {
		t.Fatalf("admin must still get locked after flood: fails=%d locked=%d", len(a.fails), len(a.lockedAt))
	}
	if n := len(a.fails) + len(a.lockedAt); n > 4096 {
		t.Fatalf("maps grew to %d, want <= 4096", n)
	}
}
