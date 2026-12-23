package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

// R3-CLI：同名账号必须报成输入冲突（ErrDuplicateUser），不能把裸 sqlite 约束错误
// 原样抛给上层——上层要靠它区分「永久失败」与「存储故障」（退出码 30 / 20）。
func TestCreateUserRowMapsUniqueViolation(t *testing.T) {
	s := openTempAt(t, time.Unix(1781000000, 0))
	ctx := context.Background()
	if err := s.CreateUserRow(ctx, "u_dup", "dup", "hash", "runner"); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateUserRow(ctx, "u_dup2", "dup", "hash", "runner"); !errors.Is(err, ErrDuplicateUser) {
		t.Fatalf("duplicate name: %v, want ErrDuplicateUser", err)
	}
	// id 主键冲突同样算重复用户（id 由 name 派生，两条路径语义一致）。
	if err := s.CreateUserRow(ctx, "u_dup", "other", "hash", "runner"); !errors.Is(err, ErrDuplicateUser) {
		t.Fatalf("duplicate id: %v, want ErrDuplicateUser", err)
	}
}
