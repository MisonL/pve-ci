package store

import (
	"context"
	"strings"
	"testing"
	"time"
)

// 热路径查询不得全表扫 runs/audit_log/lease：历史 run 越积越多时，全表扫的
// NextQueued/ActiveRunByKey/FollowersOf/审计统计会把每一轮轮询拖到线性于总 run 数。
// 用 EXPLAIN QUERY PLAN 钉住：对表/索引的访问必须有索引（SEARCH，或 SCAN ... USING INDEX）。
func TestHotPathQueriesUseIndexes(t *testing.T) {
	s := openTempAt(t, time.Unix(0, 0))
	queries := []struct {
		name string
		sql  string
		args []any
	}{
		{"NextQueued", `SELECT id FROM runs r WHERE r.cluster=? AND r.state='queued' AND r.attached_to='' AND NOT EXISTS (SELECT 1 FROM lease l WHERE l.kind='run' AND l.resource=r.id AND l.active=1 AND l.expires_at>?) ORDER BY r.created_at, r.id`, []any{"c1", int64(1)}},
		{"OverdueQueued", `SELECT id FROM runs r WHERE r.cluster=? AND r.state='queued' AND r.attached_to='' AND r.deadline>0 AND r.deadline<=? ORDER BY r.deadline`, []any{"c1", int64(1)}},
		{"ActiveRunByKey", `SELECT id FROM runs WHERE project=? AND pre_key=? AND flags_json=? AND attached_to='' AND state IN ('queued','running') ORDER BY created_at LIMIT 1`, []any{"p", "k", "{}"}},
		{"QueuedFollowers", `SELECT id FROM runs WHERE state='queued' AND attached_to<>'' ORDER BY created_at`, nil},
		{"FollowersOf", `SELECT id FROM runs WHERE attached_to=?`, []any{"r1"}},
		{"NonTerminalRuns", `SELECT id FROM runs WHERE state IN ('running','unreachable') ORDER BY created_at`, nil},
		{"UnfinishedForTarSHA", `SELECT COUNT(*) FROM runs WHERE tar_sha=? AND state<>'done'`, []any{"t"}},
		{"ListRuns", `SELECT id FROM runs WHERE (?='' OR project=?) ORDER BY created_at DESC LIMIT ?`, []any{"", "", 10}},
		{"RetainedRunIDs", `SELECT id FROM runs WHERE state='done' AND verdict_json IS NOT NULL AND CAST(verdict_json AS TEXT) LIKE '%retainUntil%'`, nil},
		{"CountAudit", `SELECT count(*) FROM audit_log WHERE action=?`, []any{"a"}},
		{"LastAuditAction", `SELECT id FROM audit_log WHERE target=? AND action IN (?,?) ORDER BY id DESC LIMIT 1`, []any{"t", "a", "b"}},
		{"LeaseMaxEpoch", `SELECT max(epoch) FROM lease WHERE kind=? AND resource=?`, []any{"run", "r1"}},
		{"LeaseActiveOf", `SELECT epoch FROM lease WHERE kind=? AND resource=? AND active=1`, []any{"run", "r1"}},
		{"LeaseList", `SELECT resource FROM lease WHERE kind=? AND active=1`, []any{"run"}},
	}
	for _, q := range queries {
		rows, err := s.db.QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+q.sql, q.args...)
		if err != nil {
			t.Errorf("%s: %v", q.name, err)
			continue
		}
		n := 0
		for rows.Next() {
			n++
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatal(err)
			}
			scan := strings.HasPrefix(detail, "SCAN ")
			indexed := strings.Contains(detail, "USING INDEX") || strings.Contains(detail, "USING COVERING INDEX")
			if scan && !indexed {
				t.Errorf("%s: full table scan in plan: %s", q.name, detail)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
		if n == 0 {
			t.Errorf("%s: no plan rows", q.name)
		}
	}
}

// v5 的审计索引必须真的建出来（漏进 embed 或迁移列表时其余测试不会红）。
func TestAuditEventIndexExists(t *testing.T) {
	s := openTempAt(t, time.Unix(1781000000, 0))
	rows, err := s.db.Query(`PRAGMA index_list(event)`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	found := false
	for rows.Next() {
		var seq int
		var name, origin string
		var unique, partial int
		if err := rows.Scan(&seq, &name, &unique, &origin, &partial); err != nil {
			t.Fatal(err)
		}
		if name == "event_run_at" {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Fatal("event_run_at index missing after migration")
	}
}
