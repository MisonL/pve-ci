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

// actor/target 里可能夹着凭据形态（登录用户名写成 "Bearer …"、URL 参数写成 user:pass@host）。
// 写入这一层必须脱敏：audit 表是永久表，备份和 /v1/audit 都按原文带出去。
func TestAppendAuditRedactsActorAndTarget(t *testing.T) {
	ctx := context.Background()
	s := openTempAt(t, time.Unix(1700000000, 0).UTC())
	if err := s.AppendAudit(ctx, "Bearer abcdef.ghijkl", "login_denied", "runner:hunter2@203.0.113.7", "denied", nil); err != nil {
		t.Fatal(err)
	}
	// 直读原始行：ListAudit 读出侧也会脱敏，只查接口的话写入侧漏了也看不出来，
	// 而备份与导出带的是表里原文。
	var actor, target string
	if err := s.db.QueryRowContext(ctx,
		`SELECT actor, target FROM audit_log WHERE action='login_denied' ORDER BY id DESC LIMIT 1`).Scan(&actor, &target); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(actor, "abcdef") || strings.Contains(target, "hunter2") {
		t.Fatalf("appended row keeps credentials: actor=%q target=%q", actor, target)
	}
}

// 老库里已有的行没有经过写入侧脱敏，读出侧必须再兜一层（同时覆盖两个 list 出口）。
func TestListAuditRedactsLegacyRows(t *testing.T) {
	ctx := context.Background()
	s := openTempAt(t, time.Unix(1700000000, 0).UTC())
	if err := s.CreateProject(ctx, "alpha", "u1"); err != nil {
		t.Fatal(err)
	}
	const raw = "ghp_SECRETVALUE1234567890"
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO audit_log(at, actor, action, target, result, detail_json) VALUES(?,?,?,?,?,?)`,
		time.Now().UnixNano(), raw, "login_denied", "alpha", "denied", "{}"); err != nil {
		t.Fatal(err)
	}
	global, err := s.ListAudit(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(global) != 1 || strings.Contains(global[0].Actor, "SECRETVALUE") {
		t.Fatalf("ListAudit leaks raw credential: %+v", global)
	}
	scoped, err := s.ListAuditForProject(ctx, "alpha", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(scoped) != 1 || strings.Contains(scoped[0].Actor, "SECRETVALUE") {
		t.Fatalf("ListAuditForProject leaks raw credential: %+v", scoped)
	}
}
