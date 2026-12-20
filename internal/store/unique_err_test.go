package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// UNIQUE 冲突判定必须看 sqlite 错误码，而不是错误文本子串：
// 文本匹配会把任何碰巧含 "UNIQUE" 的错误（包装错误、其他驱动错误）误判成重复。
func TestIsUniqueErrClassifiesBySQLiteCode(t *testing.T) {
	s := openTempAt(t, time.Unix(1781000000, 0))
	ctx := context.Background()
	r, _, err := s.CreateRun(ctx, mkRun(runA))
	if err != nil {
		t.Fatal(err)
	}

	// 真实的主键冲突（runs.id PRIMARY KEY → 1555）。
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO runs(`+runCols+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.ID, "demo", "a", "queued", "c1", "", 1, "pk", "", "", "", "t", "c", "g", "{}", "other-key", "rh", 0, 1, 0, 0, 0, 0, nil)
	if err == nil {
		t.Fatal("expected primary key violation")
	}
	if !isUniqueErr(err) {
		t.Fatalf("primary key violation must classify as unique: %v", err)
	}
	if !isUniqueErr(fmt.Errorf("wrapped: %w", err)) {
		t.Fatal("wrapped error must still classify as unique")
	}

	// 真实的唯一索引冲突（event(run_id, epoch, seq) → 2067）。
	if _, err := s.db.ExecContext(ctx, `INSERT INTO event(run_id, epoch, seq, type, at, data) VALUES(?,?,?,?,?,?)`,
		r.ID, 0, 1, "x", 1, "{}"); err != nil {
		t.Fatal(err)
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO event(run_id, epoch, seq, type, at, data) VALUES(?,?,?,?,?,?)`,
		r.ID, 0, 1, "x", 1, "{}")
	if err == nil || !isUniqueErr(err) {
		t.Fatalf("unique index violation must classify as unique: %v", err)
	}

	// NOT NULL 冲突不是 UNIQUE。
	_, err = s.db.ExecContext(ctx, `INSERT INTO event(run_id, epoch, seq, type, at, data) VALUES(?,?,?,?,?,?)`,
		r.ID, 0, 2, nil, 1, "{}")
	if err == nil {
		t.Fatal("expected NOT NULL violation")
	}
	if isUniqueErr(err) {
		t.Fatalf("NOT NULL violation must not classify as unique: %v", err)
	}

	// 只有文本像 UNIQUE 的普通错误不是唯一冲突。
	if isUniqueErr(errors.New("boom: UNIQUE constraint failed: fake")) {
		t.Fatal("text-only error must not classify as unique")
	}
	if isUniqueErr(nil) {
		t.Fatal("nil must not classify as unique")
	}
}

func TestCreateRunDuplicateIDIsDuplicateRun(t *testing.T) {
	s := openTempAt(t, time.Unix(1781000000, 0))
	ctx := context.Background()
	if _, _, err := s.CreateRun(ctx, mkRun(runA)); err != nil {
		t.Fatal(err)
	}
	dup := mkRun(runA)
	dup.IdempotencyKey = "different-key"
	_, _, err := s.CreateRun(ctx, dup)
	if !errors.Is(err, ErrDuplicateRun) {
		t.Fatalf("duplicate run id must be ErrDuplicateRun, got %v", err)
	}
	if strings.Contains(err.Error(), "duplicate run") && !errors.Is(err, ErrDuplicateRun) {
		t.Fatal("unreachable")
	}
}
