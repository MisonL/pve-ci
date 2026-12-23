package server

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// 无 Content-Length 的分块上传（chunked）超限时必须回 413：
// 此前落到通用错误分支，回 400 invalid_snapshot——客户端按 400 重试同一个超限快照，
// 永远收不到「太大了」这个明确结论。
func TestChunkedOversizeUploadReturns413(t *testing.T) {
	const limit = int64(1 << 20)
	fx := newServerFx(t, func(c *Config) { c.MaxSourceBytes = limit })
	tok, csrf := fx.login("admin", "pw-admin-1")
	body := bytes.Repeat([]byte("a"), int(limit)+4096)
	req := httptest.NewRequest("POST", "/v1/source-snapshots", io.NopCloser(bytes.NewReader(body)))
	req.Header.Set("Content-Type", "application/x-tar")
	req.Header.Set("X-Project", "p1")
	req.Header.Set("X-CSRF-Token", csrf)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
	req.ContentLength = -1 // chunked：服务端拿不到长度
	rec := httptest.NewRecorder()
	fx.s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("chunked oversize upload = %d %s, want 413", rec.Code, rec.Body.String())
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte("snapshot_too_large")) {
		t.Fatalf("413 body must carry snapshot_too_large: %s", rec.Body.String())
	}
}
