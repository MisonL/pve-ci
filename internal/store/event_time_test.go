package store

import (
	"context"
	"testing"
	"time"
)

// 事件时间戳：worker/reconcile/reap 直接调 AppendEvent 时不填 At，
// 落库就成了 year 1——运维看事件流时排序与时间全废。
func TestAppendEventDefaultsTimestampToNow(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1781000000, 0)
	s := openTempAt(t, now)
	if _, err := s.AppendEvent(ctx, Event{RunID: runA, Epoch: 0, Type: "destroy_issued"}); err != nil {
		t.Fatal(err)
	}
	evs, err := s.Events(ctx, runA, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 {
		t.Fatalf("events = %d, want 1", len(evs))
	}
	if evs[0].At.IsZero() {
		t.Fatal("event timestamp must default to now, got zero time")
	}
	if !evs[0].At.Equal(now) {
		t.Fatalf("event timestamp = %v, want %v", evs[0].At, now)
	}
}
