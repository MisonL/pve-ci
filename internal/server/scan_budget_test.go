package server

import (
	"archive/tar"
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// 源码快照的密钥扫描有估算 CPU 预算；超限时必须失败关闭，且要给客户端一个
// 区别于 invalid_snapshot 的明确错误：后者会让人以为归档坏了，原样重试同一个
// 必然超限的大文件。
func TestSnapshotScanBudgetExceeded(t *testing.T) {
	fx := newServerFx(t)
	tok, csrf := fx.login("admin", "pw-admin-1")

	// 「eyj」+ 最短 jwt 体「a.b.c」，前面垫一个字母顶掉左守卫，后面跟非单词字符收右守卫：
	// 每 10 字节一次候选尝试并被守卫否决，是当前规则集下估算成本最高的形态
	// （约 223 ns/字节）。48MiB 的上传估算消耗约 11s，超过 10s 的绝对上限。
	const bodySize = 48 << 20
	unit := []byte("xeyja.b.c!")
	body := bytes.Repeat(unit, bodySize/len(unit)+1)[:bodySize]
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: "dense.txt", Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("POST", "/v1/source-snapshots", bytes.NewReader(buf.Bytes()))
	req.Header.Set("Content-Type", "application/x-tar")
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
	req.Header.Set("X-CSRF-Token", csrf)
	req.Header.Set("X-Project", "p1")
	rec := httptest.NewRecorder()
	fx.s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), `"code":"snapshot_scan_budget_exceeded"`) {
		t.Fatalf("over-budget upload: %d %s", rec.Code, rec.Body.String())
	}
	entries, err := os.ReadDir(fx.dir + "/sources")
	if err == nil && len(entries) > 0 {
		t.Fatalf("over-budget upload must not leave a snapshot behind: %v", entries)
	}
	row, ok, err := fx.st.LastAuditAction(context.Background(), "p1", "snapshot_upload")
	if err != nil {
		t.Fatal(err)
	}
	if !ok || row.Actor != fx.adminID || row.Result != "denied" || !strings.Contains(row.DetailJSON, "scan_budget") {
		t.Fatalf("expected a denied snapshot_upload audit row (reason scan_budget), got %+v ok=%v", row, ok)
	}
}
