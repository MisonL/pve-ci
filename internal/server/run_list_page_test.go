package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// run 列表要能翻页：CLI 的 limit 上限是 200，项目跑久了早期 run 就再也列不出来。
// offset 的参数校验必须与 limit 同口径（非数字/负数都是 400 invalid_args，不是静默按 0）。
func TestListRunsOffsetPaging(t *testing.T) {
	fx := newServerFx(t)
	tok, _ := fx.login("admin", "pw-admin-1")
	for _, id := range []string{"20261216T010101-p1-r001", "20261216T010102-p1-r002", "20261216T010103-p1-r003"} {
		fx.seedRun("p1", id, "queued")
	}

	rec := fx.do("GET", "/v1/runs?project=p1&limit=10", tok, "", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	var all []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &all); err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 {
		t.Fatalf("all runs = %d, want 3", len(all))
	}

	rec = fx.do("GET", "/v1/runs?project=p1&limit=1&offset=1", tok, "", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("page: %d %s", rec.Code, rec.Body.String())
	}
	var page []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page) != 1 {
		t.Fatalf("page rows = %d, want 1", len(page))
	}
	// 同一时刻入库的三条按 rowid 兜底排序：最新在前 → 第二页应是中间那条。
	if page[0]["runId"] != "20261216T010102-p1-r002" {
		t.Fatalf("page[0] = %v, want the middle run", page[0]["runId"])
	}

	// 越界 offset 是空页，不是错误。
	rec = fx.do("GET", "/v1/runs?project=p1&limit=5&offset=99", tok, "", "", "")
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Fatalf("beyond: %d %s, want []", rec.Code, rec.Body.String())
	}

	for _, v := range []string{"abc", "-1"} {
		rec = fx.do("GET", "/v1/runs?project=p1&offset="+v, tok, "", "", "")
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_args") {
			t.Fatalf("offset=%q: %d %s, want 400 invalid_args", v, rec.Code, rec.Body.String())
		}
	}
}
