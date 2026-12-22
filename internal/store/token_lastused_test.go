package store

import (
	"context"
	"testing"
	"time"
)

// SRV-P3-2（spec §25.3）：tokens 表没有 last_used，于是「这枚 PAT 多久没被用过」无从得知。
// 直接后果是回收孤儿凭据只能靠猜：轮换密钥时无法区分仍在用的令牌和半年没用过的令牌，
// 而 install.md 的回收步骤要求人工判断。
//
// 写入必须自带节流：认证是热路径，一次请求一行 UPDATE 会把 SQLite 变成串行瓶颈。
// 节流放在 SQL 里（WHERE last_used <= 阈值），不用读改写，也就不怕并发重复推进。
func TestTouchTokenThrottled(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 22, 8, 0, 0, 0, time.UTC)
	s := openTempAt(t, base)
	if err := s.CreateProject(ctx, "p1", "P1"); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateUserRow(ctx, "u1", "u1", "hash", "runner"); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertToken(ctx, Token{ID: "t1", ProjectID: "p1", Subject: "u1",
		Role: "runner", SecretHash: "h1", CreatedAt: base, ExpiresAt: base.Add(90 * 24 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if got := lastUsedOf(ctx, t, s, "t1"); !got.IsZero() {
		t.Fatalf("fresh token must have no last_used, got %v", got)
	}

	// 第一次使用：写入
	if err := s.TouchToken(ctx, "t1", base.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	first := lastUsedOf(ctx, t, s, "t1")
	if !first.Equal(base.Add(time.Minute)) {
		t.Fatalf("last_used = %v, want the first use", first)
	}

	// 窗口内的后续使用不再写（热路径不能一发一行）
	for i := 1; i <= 5; i++ {
		if err := s.TouchToken(ctx, "t1", base.Add(time.Minute+time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	after := lastUsedOf(ctx, t, s, "t1")
	if !after.Equal(first) {
		t.Fatalf("last_used advanced inside the throttle window: %v -> %v", first, after)
	}

	// 过了窗口才推进
	if err := s.TouchToken(ctx, "t1", base.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	later := lastUsedOf(ctx, t, s, "t1")
	if !later.Equal(base.Add(2 * time.Minute)) {
		t.Fatalf("last_used = %v, want it to advance after the window", later)
	}
}

func lastUsedOf(ctx context.Context, t *testing.T, s *Store, id string) time.Time {
	t.Helper()
	toks, err := s.ListTokens(ctx, "p1")
	if err != nil {
		t.Fatal(err)
	}
	for _, tk := range toks {
		if tk.ID == id {
			return tk.LastUsed
		}
	}
	t.Fatalf("token %s not listed", id)
	return time.Time{}
}
