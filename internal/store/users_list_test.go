package store

import (
	"context"
	"testing"
	"time"
)

// 账号管理此前只有建号/停用/改口令有入口，查列表只能直连数据库。
// 列表不得把 password_hash 带出 SQL 层。
func TestListUsersSortedAndWithoutSecrets(t *testing.T) {
	ctx := context.Background()
	s := openTempAt(t, time.Unix(1700000000, 0).UTC())
	if err := s.CreateUserRow(ctx, "u2", "zoe", "pbkdf2$sha256$1$x$y", "runner"); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateUserRow(ctx, "u1", "adam", "pbkdf2$sha256$a$b", "admin"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetUserStatus(ctx, "u2", "disabled"); err != nil {
		t.Fatal(err)
	}
	users, err := s.ListUsers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(users) != 2 {
		t.Fatalf("users = %d, want 2", len(users))
	}
	if users[0].Name != "adam" || users[1].Name != "zoe" {
		t.Fatalf("order = %s, %s, want adam, zoe", users[0].Name, users[1].Name)
	}
	if users[0].OrgRole != "admin" || users[0].Status != "active" {
		t.Fatalf("adam = %+v, want admin/active", users[0])
	}
	if users[1].Status != "disabled" {
		t.Fatalf("zoe status = %q, want disabled", users[1].Status)
	}
	for _, u := range users {
		if u.PasswordHash != "" {
			t.Fatalf("user %s leaks password hash %q", u.Name, u.PasswordHash)
		}
		if u.ID == "" || u.CreatedAt.IsZero() {
			t.Fatalf("user row incomplete: %+v", u)
		}
	}
}
