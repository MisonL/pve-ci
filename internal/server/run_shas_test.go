package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// 只读 Web UI 与 CLI 都要能回答"这条结论是哪份配置跑出来的"。此前 run 摘要里根本没有
// configSha/tarSha：审计页与 `run get` 看不到，UI 自然也无从显示，而这两个值对
// read_run 的角色本来就不算秘密（`config list` 已经列出 sha）。缺它导致的实际问题是
// "同一个项目两条 run 结论不同，分不清是谁换了配置"。
func TestRunSummaryCarriesConfigAndTarSha(t *testing.T) {
	fx := newServerFx(t)
	fx.seedRun("p1", "20261226T010101-p1-sha1", "done")

	body := fx.do("GET", "/v1/runs?project=p1", "", fx.adminPAT(), "", "").Body.String()
	var rows []map[string]any
	if err := json.Unmarshal([]byte(body), &rows); err != nil {
		t.Fatalf("decode run list: %v\n%s", err, body)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1 (%s)", len(rows), body)
	}
	for _, key := range []string{"configSha", "tarSha"} {
		got, ok := rows[0][key].(string)
		if !ok || got == "" {
			t.Fatalf("run list row missing %s: %s", key, body)
		}
		if len(got) != 64 {
			t.Fatalf("%s = %q, want a 64-char sha256", key, got)
		}
	}

	// run get 走同一个摘要函数，别只修列表。
	single := fx.do("GET", "/v1/runs/20261226T010101-p1-sha1", "", fx.adminPAT(), "", "").Body.String()
	if !strings.Contains(single, `"configSha"`) {
		t.Fatalf("run get missing configSha: %s", single)
	}
}

// runner 角色也要看得到——它拿 sha 提交，之后要能确认自己那次跑的是哪份配置。
func TestRunShaFieldsVisibleToRunner(t *testing.T) {
	fx := newServerFx(t)
	fx.seedRun("p1", "20261226T010202-p1-sha2", "done")
	pat := fx.patFor("p1", "runner")
	rec := fx.do("GET", "/v1/runs?project=p1", "", pat, "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("runner run list = %d %s, want 200", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"configSha"`) {
		t.Fatalf("runner cannot see configSha: %s", rec.Body.String())
	}
}

// UI 的列与 API 字段同名，拼错就是一片空白而不是报错，所以钉住这一处。
func TestUIRendersConfigShaColumn(t *testing.T) {
	fx := newServerFx(t)
	page := fx.uiBody(fx.loginCookie())
	if !strings.Contains(page, "configSha") {
		t.Fatalf("index.html does not render the config sha: %s", page)
	}
	if !strings.Contains(page, "<th>config</th>") {
		t.Fatalf("index.html has no config column header")
	}
}
