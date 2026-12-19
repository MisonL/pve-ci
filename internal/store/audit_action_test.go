package store

import (
	"context"
	"testing"
	"time"
)

// LastAuditAction 按 target + action 集合取最近一条：别的 target、别的 action 都不能混进来。
func TestLastAuditActionFiltersByTargetAndAction(t *testing.T) {
	ctx := context.Background()
	s := openTempAt(t, time.Unix(1765600000, 0))

	if _, ok, err := s.LastAuditAction(ctx, "c1", "reconcile_failed", "reconcile_recovered"); err != nil || ok {
		t.Fatalf("empty audit: ok=%v err=%v, want none", ok, err)
	}
	if err := s.AppendAudit(ctx, "system", "reconcile_failed", "c1", "failed", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendAudit(ctx, "system", "run_submitted", "c1", "ok", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendAudit(ctx, "system", "reconcile_failed", "c2", "failed", nil); err != nil {
		t.Fatal(err)
	}
	got, ok, err := s.LastAuditAction(ctx, "c1", "reconcile_failed", "reconcile_recovered")
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v, want row", ok, err)
	}
	if got.Action != "reconcile_failed" || got.Target != "c1" || got.Result != "failed" {
		t.Fatalf("got %+v, want c1 reconcile_failed/failed", got)
	}

	if err := s.AppendAudit(ctx, "system", "reconcile_recovered", "c1", "ok", nil); err != nil {
		t.Fatal(err)
	}
	got, ok, err = s.LastAuditAction(ctx, "c1", "reconcile_failed", "reconcile_recovered")
	if err != nil || !ok || got.Action != "reconcile_recovered" {
		t.Fatalf("got %+v ok=%v err=%v, want latest reconcile_recovered", got, ok, err)
	}

	if _, ok, err := s.LastAuditAction(ctx, "c1"); err != nil || ok {
		t.Fatalf("no actions: ok=%v err=%v, want none", ok, err)
	}
}
