package store

import (
	"context"
	"strings"
	"testing"
	"time"
)

// audit_log 是永久表，且 actor/target 有一部分来自未认证输入（登录用户名、URL 参数）。
// 长度必须在这一层兜底：否则一次 POST /v1/login 就能写入 MiB 级的行，
// 备份、/v1/audit 组装（每页 200 行）都会跟着放大。
func TestAppendAuditBoundsActorAndTarget(t *testing.T) {
	ctx := context.Background()
	s := openTempAt(t, time.Unix(1700000000, 0).UTC())
	actor := strings.Repeat("a", 4<<10)
	target := strings.Repeat("t", 4<<10)
	if err := s.AppendAudit(ctx, actor, "login_rate_limited", target, "denied", nil); err != nil {
		t.Fatal(err)
	}
	rows, err := s.ListAudit(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
	if len(rows[0].Actor) > MaxAuditFieldLen || len(rows[0].Target) > MaxAuditFieldLen {
		t.Fatalf("audit fields unbounded: actor=%d target=%d, want <= %d",
			len(rows[0].Actor), len(rows[0].Target), MaxAuditFieldLen)
	}
}
