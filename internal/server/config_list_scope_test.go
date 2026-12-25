package server

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// runner 提交 run 必须带 --config-sha，而此前唯一的官方取法是先 POST 一份配置
// （publish_config，maintainer+）——runner 既发不了也读不到，整条 agent 链路在这一步断掉：
// 只能靠人把 sha 口头传过去。列表路由本来就能给出 sha，所以放宽到 read_run；
// 但它同时返回 ci.json 原文（env、内网地址、构建命令都在里面），原文仍只对可发布者的角色开放。
func TestConfigListVisibleToRunnerButRawStaysMaintainerOnly(t *testing.T) {
	fx := newServerFx(t)
	if rec := fx.do("POST", "/v1/projects/p1/ci-configs", "", fx.projectAdminPAT("p1"), "",
		validPublishCIConfig()); rec.Code != http.StatusCreated {
		t.Fatalf("seed publish failed: %d %s", rec.Code, rec.Body.String())
	}

	runner := fx.patFor("p1", "runner")
	rec := fx.do("GET", "/v1/projects/p1/ci-configs", "", runner, "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("runner must list config shas to be able to submit, got %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"sha":"`) {
		t.Fatalf("response must carry the sha the runner needs: %s", body)
	}
	if strings.Contains(body, `"raw"`) {
		t.Fatalf("ci.json 原文不得发给 runner：%s", body)
	}

	viewer := fx.patFor("p1", "viewer")
	rv := fx.do("GET", "/v1/projects/p1/ci-configs", "", viewer, "", "")
	if rv.Code != http.StatusOK {
		t.Fatalf("viewer has read_run and only needs the sha, got %d %s", rv.Code, rv.Body.String())
	}
	if strings.Contains(rv.Body.String(), `"raw"`) {
		t.Fatalf("ci.json 原文不得发给 viewer：%s", rv.Body.String())
	}

	// maintainer+ 仍能拿到原文（排障要靠它核对生效的配置正文）。
	maintainer := fx.patFor("p1", "maintainer")
	rm := fx.do("GET", "/v1/projects/p1/ci-configs", "", maintainer, "", "")
	if rm.Code != http.StatusOK {
		t.Fatalf("maintainer must still list configs, got %d %s", rm.Code, rm.Body.String())
	}
	if !strings.Contains(rm.Body.String(), `"raw"`) {
		t.Fatalf("maintainer must still see the config body: %s", rm.Body.String())
	}

	// 项目外的人两个都看不到。
	outsider := fx.patFor("other-project", "admin")
	ro := fx.do("GET", "/v1/projects/p1/ci-configs", "", outsider, "", "")
	if ro.Code != http.StatusForbidden {
		t.Fatalf("non-member must be denied, got %d %s", ro.Code, ro.Body.String())
	}
}

// 放宽门禁等于扩大了一次可见面：谁来看过配置清单必须留痕，否则「有人反复探测别的
// 项目的配置版本」这件事在审计里完全看不见。
func TestConfigListDenialIsAudited(t *testing.T) {
	fx := newServerFx(t)
	ctx := context.Background()
	before := deniedActions(t, fx, ctx)
	outsider := fx.patFor("other-project", "admin")
	if rec := fx.do("GET", "/v1/projects/p1/ci-configs", "", outsider, "", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d %s", rec.Code, rec.Body.String())
	}
	after := deniedActions(t, fx, ctx)
	if after["list_configs"] <= before["list_configs"] {
		t.Fatalf("拒绝读配置清单没有留下 denied 审计行：%v", after)
	}
}

func deniedActions(t *testing.T, fx *serverFx, ctx context.Context) map[string]int {
	t.Helper()
	rows, err := fx.st.ListAudit(ctx, 500)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]int{}
	for _, r := range rows {
		if r.Result == "denied" {
			m[r.Action]++
		}
	}
	return m
}
