package server

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// GET /v1/projects/{id}/impact 是 project delete 的预览出口：确认门只保证「你确认了名字」，
// 不保证「你知道会带走多少东西」。门禁与 delete 同口径（org 管理员），数字对普通成员无意义。

func TestProjectImpactEndpoint(t *testing.T) {
	fx := newServerFx(t)
	fx.seedPair("p1", "tar-imp", "cfg-imp")
	body := fmt.Sprintf(`{"project":"p1","tarSha":%q,"configSha":%q}`, testSHA("tar-imp"), testSHA("cfg-imp"))
	if rec := fx.do("POST", "/v1/runs", "", fx.adminPAT(), "k-imp-run", body); rec.Code != http.StatusAccepted {
		t.Fatalf("submit = %d %s", rec.Code, rec.Body.String())
	}
	rec := fx.do("GET", "/v1/projects/p1/impact", "", fx.adminPAT(), "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("impact = %d %s", rec.Code, rec.Body.String())
	}
	got := rec.Body.String()
	// 计数含 fixture 自带的那对：newServerFx 已经给 p1 播了 cfg1/tar1，我这里又加了一对。
	for _, want := range []string{`"project":"p1"`, `"runs":1`, `"ciConfigs":2`, `"sourceSnapshots":2`} {
		if !strings.Contains(got, want) {
			t.Errorf("impact body missing %s: %s", want, got)
		}
	}
}

// 不存在的项目回 404，不能回一份全零——全零会让人以为「这个项目没东西，放心删」。
func TestProjectImpactUnknownProject(t *testing.T) {
	fx := newServerFx(t)
	rec := fx.do("GET", "/v1/projects/nope/impact", "", fx.adminPAT(), "", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown project = %d %s, want 404", rec.Code, rec.Body.String())
	}
}

// 非组织管理员一律拒：这些计数跨项目、跨成员，delete 本身也是 org 管理员动作。
func TestProjectImpactRequiresOrgAdmin(t *testing.T) {
	fx := newServerFx(t)
	rec := fx.do("GET", "/v1/projects/p1/impact", "", fx.patFor("p1", "admin"), "", "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("project admin impact = %d %s, want 403", rec.Code, rec.Body.String())
	}
}
