package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

// 过期租约不可再续：接管路径只有在租约过期（或缺失）时才动手，
// 若过期后 owner 还能续上，watchLease 永远不会取消陈旧 owner。
func TestRenewLeaseRejectsExpiredLease(t *testing.T) {
	t0 := time.Unix(1781000000, 0)
	s := openTempAt(t, t0)
	ctx := context.Background()
	if _, err := s.ClaimLease(ctx, "run", runA, "owner-a", time.Minute, t0); err != nil {
		t.Fatal(err)
	}
	if err := s.RenewLease(ctx, "run", runA, "owner-a", time.Minute, t0.Add(30*time.Second)); err != nil {
		t.Fatalf("renew before expiry must succeed: %v", err)
	}
	// 续租后到期时间为 t0+90s；再前进到过期之后必须拒绝。
	if err := s.RenewLease(ctx, "run", runA, "owner-a", time.Minute, t0.Add(2*time.Minute)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("renew after expiry = %v, want ErrNotFound", err)
	}
	l, err := s.LeaseOf(ctx, "run", runA)
	if err != nil {
		t.Fatal(err)
	}
	if !l.ExpiresAt.Equal(t0.Add(90 * time.Second)) {
		t.Fatalf("expired lease must not be extended: expires=%v", l.ExpiresAt)
	}
	// 别的实例当然不能续；过期行也不影响接管方重新 ClaimLease。
	if err := s.RenewLease(ctx, "run", runA, "other", time.Minute, t0.Add(10*time.Second)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other instance renew = %v, want ErrNotFound", err)
	}
	if nl, err := s.ClaimLease(ctx, "run", runA, "owner-b", time.Minute, t0.Add(2*time.Minute)); err != nil || nl.InstanceID != "owner-b" {
		t.Fatalf("takeover claim after expiry: %v %v", nl, err)
	}
}
