package store

import (
	"context"
	"testing"
	"time"
)

// 两处缺口一起修：
//  1. ListRuns 只有 LIMIT，CLI 又封顶 200——项目跑久了就翻不到早期 run（归档还在，列表取不到）。
//  2. 只按 created_at DESC 排序时，同一时刻入库的多条 run 顺序不确定，加 OFFSET 会重复或漏行。
//     所以排序补 rowid 兜底，并新增 ListRunsPage；老签名保留（supervisor 与 UI 都在用它）。
func TestListRunsPageOffsetsAreDeterministic(t *testing.T) {
	ctx := context.Background()
	s := openTempAt(t, time.Unix(1765600000, 0))

	for _, id := range []string{"r1", "r2", "r3", "r4", "r5"} {
		p := mkRun(id)
		p.Project = "paged"
		p.RequestHash = "rh-" + id
		p.IdempotencyKey = "k-" + id
		// created_at 全相同（固定时钟），正好验证 rowid 兜底是否稳定。
		if _, _, err := s.CreateRun(ctx, p); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}

	pages := []struct {
		offset, size int
		want         []string
	}{
		{0, 2, []string{"r5", "r4"}},
		{2, 2, []string{"r3", "r2"}},
		{4, 2, []string{"r1"}},
		{99, 2, nil},
	}
	for _, pg := range pages {
		got, err := s.ListRunsPage(ctx, "paged", pg.size, pg.offset)
		if err != nil {
			t.Fatalf("offset %d: %v", pg.offset, err)
		}
		if len(got) != len(pg.want) {
			t.Fatalf("offset %d: got %v, want %v", pg.offset, idsOf(got), pg.want)
		}
		for i := range pg.want {
			if got[i].ID != pg.want[i] {
				t.Fatalf("offset %d page: got %v, want %v", pg.offset, idsOf(got), pg.want)
			}
		}
	}
	// 同一页重复取必须完全一致（分页稳定性）。
	a, err := s.ListRunsPage(ctx, "paged", 3, 1)
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.ListRunsPage(ctx, "paged", 3, 1)
	if err != nil {
		t.Fatal(err)
	}
	if idsOf(a) != idsOf(b) {
		t.Fatalf("unstable page: %v vs %v", idsOf(a), idsOf(b))
	}
	// 老签名行为不变。
	if all, err := s.ListRuns(ctx, "paged", 0); err != nil || len(all) != 5 {
		t.Fatalf("ListRuns: len=%d err=%v, want 5", len(all), err)
	}
}

func idsOf(rs []*Run) string {
	out := ""
	for _, r := range rs {
		out += r.ID + " "
	}
	return out
}
