package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/store"
)

// 删除项目后还有一段内联的源码快照 GC（flock + 扫描 + 逐文件计数）。
// 客户端在这段期间断开、r.Context() 被取消时，删除本身已经提交，
// 「delete_project ok」审计行必须仍然落库（用 WithoutCancel 的 cleanupCtx）。
func TestDeleteProjectSuccessAuditSurvivesClientDisconnect(t *testing.T) {
	fx := newServerFx(t)
	srcDir := filepath.Join(fx.dir, "sources")
	if err := os.MkdirAll(srcDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// 造很多过期且无人引用的快照，让 GC 循环可观测地慢下来，客户端有机会先断开。
	old := time.Now().Add(-30 * 24 * time.Hour)
	for i := 0; i < 400; i++ {
		sha := strings.Repeat("a", 58) + strings.ToLower(hex2(i))
		p := filepath.Join(srcDir, sha+".tar")
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := httptest.NewRequest(http.MethodDelete, "/v1/projects/p1", nil)
	req.Header.Set("Authorization", "Bearer "+fx.adminPAT())
	req = req.WithContext(ctx)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		fx.s.Handler().ServeHTTP(rec, req)
		close(done)
	}()

	// 等 DeleteProject 事务提交（项目已不可见）后立刻断开客户端。
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := fx.st.GetProject(context.Background(), "p1"); errors.Is(err, store.ErrNotFound) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("project delete did not commit in time")
		}
		time.Sleep(200 * time.Microsecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("delete handler did not finish")
	}

	rows, err := fx.st.ListAudit(context.Background(), 200)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Action == "delete_project" && r.Target == "p1" && r.Result == "ok" {
			return
		}
	}
	t.Fatalf("delete_project ok audit row was dropped when the client disconnected mid-GC (status=%d)", rec.Code)
}

func hex2(i int) string {
	const digits = "0123456789abcdef"
	return string([]byte{digits[(i>>4)&0xf], digits[i&0xf], digits[(i>>8)&0xf], digits[(i>>12)&0xf]})
}
