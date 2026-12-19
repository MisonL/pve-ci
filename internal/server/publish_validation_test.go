package server

import (
	"net/http"
	"strings"
	"testing"
)

// 发布的 ci.json 的 project 字段必须与 URL 上的项目一致：
// 不一致的配置要到 run 期才被 runner 判成 config_invalid，发布时却显示成功。
func TestPublishConfigRejectsProjectMismatch(t *testing.T) {
	fx := newServerFx(t)
	body := strings.Replace(validPublishCIConfig(), `"project":"p1"`, `"project":"p2"`, 1)
	rec := fx.do("POST", "/v1/projects/p1/ci-configs", "", fx.projectAdminPAT("p1"), "", body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("project mismatch must 400, got %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"code":"config_rejected"`) {
		t.Fatalf("response must be config_rejected: %s", rec.Body.String())
	}
}

// 400 文案会回显配置里的原始值（校验器的 %q）。这些值可能被人粘进 token/口令：
// 回显前统一脱敏，别把凭据原样送回或落到别处。
func TestPublishConfigErrorMessageIsRedacted(t *testing.T) {
	fx := newServerFx(t)
	body := `{"schemaVersion":2,"project":"p1","repoDir":".","build":[{"id":"b1","shell":"bash","timeout":"ghp_abcdefghijklmnopqrstuvwxyz012345"}]}`
	rec := fx.do("POST", "/v1/projects/p1/ci-configs", "", fx.projectAdminPAT("p1"), "", body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad timeout must 400, got %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "ghp_abcdefghijklmnopqrstuvwxyz012345") {
		t.Fatalf("400 body must not echo the raw value: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "REDACTED") {
		t.Fatalf("400 body should carry a redaction marker: %s", rec.Body.String())
	}
}
