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
	// 先锁上真实账户，再用垃圾用户名刷量：已有锁定不能被洗掉。
	for j := 0; j < maxFailures; j++ {
		a.recordFailure(ctx, "admin", "192.0.2.9")
	}
	if _, locked := a.lockedAt["admin"]; !locked {
		t.Fatal("admin must lock after maxFailures")
	}
	for i := 0; i < 5000; i++ {
		a.recordFailure(ctx, fmt.Sprintf("junk%d", i), "192.0.2.9")
	}
	a.mu.Unlock()
	if _, locked := a.lockedAt["admin"]; !locked {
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
	if _, ok := a.fails["newbie"]; ok {
		t.Fatal("new name must not be counted while lock table is full")
	}
	if _, ok := a.lockedAt["newbie"]; ok {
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
	if a.fails["f100"].n != 2 {
		t.Fatalf("existing fail record must still increment when full: %+v", a.fails["f100"])
	}
	if len(a.fails) != 4096 {
		t.Fatalf("fails=%d after increment", len(a.fails))
	}
	cur = base.Add(4096 * time.Nanosecond)
	a.recordFailure(ctx, "f4096", "192.0.2.9")
	if _, ok := a.fails["f4096"]; !ok {
		t.Fatal("new name must be recorded when table is full of fail records")
	}
	if _, ok := a.fails["f0"]; ok {
		t.Fatal("oldest fail record must be evicted")
	}
	if len(a.fails) != 4096 {
		t.Fatalf("fails=%d after eviction", len(a.fails))
	}
}
