package store

import (
	"context"
	"strings"
	"testing"
	"time"
)

// K-P2（复评）：schema 升级必须有版本化路径。此前 Migrate 只执行 schema.sql（全部
// CREATE ... IF NOT EXISTS）并在空表时写死 version=1：已有库停在旧结构上，无法用
// IF NOT EXISTS 表达的变更（回填、改列）没有落点，schema_version 也永远停在 1。
func TestMigrateAppliesVersionedStepsInOrderAndOnce(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	s := openTempAt(t, now)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if v, err := s.SchemaVersion(ctx); err != nil || v != SchemaTargetVersion {
		t.Fatalf("fresh migrate version = %d, %v; want %d", v, err, SchemaTargetVersion)
	}
	// 模拟「旧二进制建好的 v1 库」：版本退回 1，并放入一条旧缺陷写下的登记行
	//（created_at=0，缺陷已修，但存量行仍是 0），以及引用它的 run。
	if _, err := s.db.ExecContext(ctx, "UPDATE schema_version SET version=1"); err != nil {
		t.Fatal(err)
	}
	firstRun := now.Add(-48 * time.Hour)
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO runs(id, project, actor, state, cluster, tar_sha, created_at) VALUES('20261218T100000-p1-aaaa','p1','u','done','c1','tar-legacy',?)`,
		firstRun.UnixNano()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO source_snapshots(project, tar_sha, content_sha, actor, size, created_at) VALUES('p1','tar-legacy','c','u',1,0)`); err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if v, err := s.SchemaVersion(ctx); err != nil || v != SchemaTargetVersion {
		t.Fatalf("upgraded version = %d, %v; want %d", v, err, SchemaTargetVersion)
	}
	row, err := s.GetSnapshot(ctx, "p1", "tar-legacy")
	if err != nil {
		t.Fatal(err)
	}
	if !row.CreatedAt.Equal(firstRun) {
		t.Fatalf("legacy snapshot created_at = %v, want backfilled to earliest referencing run time %v", row.CreatedAt, firstRun)
	}
	// 再跑一次 Migrate 不得重放步骤：之后新插入的 0 行保持原样。
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO source_snapshots(project, tar_sha, content_sha, actor, size, created_at) VALUES('p1','tar-after','c','u',1,0)`); err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	row2, err := s.GetSnapshot(ctx, "p1", "tar-after")
	if err != nil {
		t.Fatal(err)
	}
	if !row2.CreatedAt.IsZero() {
		t.Fatalf("migrate re-applied the backfill to a row created after the migration: %v", row2.CreatedAt)
	}
}

// 库版本比本二进制新时必须拒绝（fail closed），且不得改动库。
func TestMigrateRefusesNewerDatabase(t *testing.T) {
	ctx := context.Background()
	s := openTempAt(t, time.Unix(0, 0))
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	newer := SchemaTargetVersion + 1
	if _, err := s.db.ExecContext(ctx, "UPDATE schema_version SET version=?", newer); err != nil {
		t.Fatal(err)
	}
	err := s.Migrate(ctx)
	if err == nil || !strings.Contains(err.Error(), "newer") {
		t.Fatalf("Migrate on a newer database = %v, want a refusal naming the newer version", err)
	}
	if v, verr := s.SchemaVersion(ctx); verr != nil || v != newer {
		t.Fatalf("refused migrate must leave the version untouched: %d, %v", v, verr)
	}
}

// 迁移列表必须连续（1..SchemaTargetVersion），否则版本号与步骤会错位。
func TestSchemaMigrationsAreContiguous(t *testing.T) {
	if len(schemaMigrations) == 0 {
		t.Fatal("no schema migrations registered")
	}
	for i, m := range schemaMigrations {
		if m.version != i+1 {
			t.Fatalf("migration %d has version %d, want %d", i, m.version, i+1)
		}
	}
	if last := schemaMigrations[len(schemaMigrations)-1].version; last != SchemaTargetVersion {
		t.Fatalf("SchemaTargetVersion = %d, last migration = %d", SchemaTargetVersion, last)
	}
}
