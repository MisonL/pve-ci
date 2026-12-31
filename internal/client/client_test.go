package client_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/client"
)

func TestLoginSubmitAndHeaders(t *testing.T) {
	var sawCSRF, sawIdem, sawCookie, sawClient string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/login":
			sawClient = r.Header.Get("X-PVE-CI-Client")
			_ = json.NewEncoder(w).Encode(map[string]string{"token": "tok1", "csrf": "csrf1"})
		case "/v1/runs":
			sawCSRF = r.Header.Get("X-CSRF-Token")
			sawIdem = r.Header.Get("Idempotency-Key")
			if c, err := r.Cookie("pve_ci_session"); err == nil {
				sawCookie = c.Value
			}
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{"runId": "20261216T010101-p1-abcd", "state": "queued"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, err := client.New(client.Config{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Login(context.Background(), "u", "p"); err != nil {
		t.Fatal(err)
	}
	ref, err := c.SubmitRun(context.Background(), "p1", "tar1", "cfg1", nil, "idem-1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if ref.RunID != "20261216T010101-p1-abcd" || !ref.Created {
		t.Fatalf("ref = %+v", ref)
	}
	if sawClient != "cli" {
		t.Fatalf("login must identify itself as CLI, got %q", sawClient)
	}
	if sawCSRF != "csrf1" || sawIdem != "idem-1" || sawCookie != "tok1" {
		t.Fatalf("headers csrf=%q idem=%q cookie=%q", sawCSRF, sawIdem, sawCookie)
	}
}

func TestUploadSnapshotStreamsTar(t *testing.T) {
	var project, ctype string
	var contentLen int64 = -2
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		project = r.Header.Get("X-Project")
		ctype = r.Header.Get("Content-Type")
		contentLen = r.ContentLength
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"tarSha": strings.Repeat("a", 64), "contentSha": strings.Repeat("b", 64)})
	}))
	defer srv.Close()
	c, _ := client.New(client.Config{BaseURL: srv.URL, Bearer: "pat"})
	f, err := os.CreateTemp(t.TempDir(), "snap-*.tar")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("tar-bytes"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	tarSHA, contentSHA, err := c.UploadSnapshot(context.Background(), "p1", f)
	if err != nil {
		t.Fatal(err)
	}
	if project != "p1" || ctype != "application/x-tar" || len(tarSHA) != 64 || len(contentSHA) != 64 {
		t.Fatalf("project=%q ctype=%q tar=%q content=%q", project, ctype, tarSHA, contentSHA)
	}
	if contentLen != int64(len("tar-bytes")) {
		t.Fatalf("Content-Length = %d, want %d (file size)", contentLen, len("tar-bytes"))
	}
}

func TestUploadSnapshotErrorCode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		_ = json.NewEncoder(w).Encode(map[string]string{"code": "snapshot_too_large", "message": "snapshot exceeds 256MiB"})
	}))
	defer srv.Close()
	c, _ := client.New(client.Config{BaseURL: srv.URL, Bearer: "pat"})
	_, _, err := c.UploadSnapshot(context.Background(), "p1", bytes.NewReader([]byte("x")))
	var ce *client.Error
	if !errorsAs(err, &ce) || ce.Status != http.StatusRequestEntityTooLarge || ce.Code != "snapshot_too_large" {
		t.Fatalf("err = %v", err)
	}
}

func TestErrorDecoding(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_ = json.NewEncoder(w).Encode(map[string]string{"code": "idempotency_required", "message": "missing"})
	}))
	defer srv.Close()
	c, _ := client.New(client.Config{BaseURL: srv.URL, Bearer: "pat"})
	_, err := c.SubmitRun(context.Background(), "p1", "t", "c", nil, "", 0)
	if err == nil {
		t.Fatal("expect error")
	}
	var ce *client.Error
	if !errorsAs(err, &ce) || ce.Status != 422 || ce.Code != "idempotency_required" {
		t.Fatalf("err = %v", err)
	}
}

func errorsAs(err error, target **client.Error) bool {
	for err != nil {
		if e, ok := err.(*client.Error); ok {
			*target = e
			return true
		}
		un, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = un.Unwrap()
	}
	return false
}

// 服务端单次 wait 最多 2 分钟；CLI 必须在总超时内轮询，不能把一次 408 当失败。
func TestWaitRunPollsThroughServerTimeout(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/wait") {
			http.NotFound(w, r)
			return
		}
		calls++
		if v := r.URL.Query().Get("timeout"); v == "" || v == "0" {
			t.Errorf("wait timeout query missing, got %q", v)
		}
		if calls <= 2 {
			w.WriteHeader(http.StatusRequestTimeout)
			_ = json.NewEncoder(w).Encode(map[string]string{"code": "wait_timeout", "message": "run still in progress"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"runId": "r1", "status": "passed"})
	}))
	defer srv.Close()
	c, err := client.New(client.Config{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	b, err := c.WaitRun(context.Background(), "r1", 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"status":"passed"`) {
		t.Fatalf("body = %s", b)
	}
	if calls < 3 {
		t.Fatalf("calls = %d, want >= 3", calls)
	}
}

func TestWaitRunPropagatesOtherErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"code": "forbidden", "message": "no"})
	}))
	defer srv.Close()
	c, err := client.New(client.Config{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.WaitRun(context.Background(), "r1", time.Second); err == nil || !strings.Contains(err.Error(), "forbidden") {
		t.Fatalf("err = %v", err)
	}
}

// run id 出现在 URL 路径里，必须按路径段转义：不转义时含 "/" 或 ".." 的 id 会改写路由，
// 打到别的端点（或 301 之后再丢失查询参数），而不是老实返回 404。
func TestRunIDIsPathEscaped(t *testing.T) {
	id := "2026/../x"
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.EscapedPath())
		if strings.HasSuffix(r.URL.Path, "/events") {
			// events 接口返回数组（客户端会跟分页游标合并）。
			_ = json.NewEncoder(w).Encode([]any{})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"ok": "1"})
	}))
	defer srv.Close()
	c, err := client.New(client.Config{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, call := range []func() error{
		func() error { _, e := c.GetRun(ctx, id); return e },
		func() error { _, e := c.Events(ctx, id); return e },
		func() error {
			rc, e := c.StreamLogs(ctx, id, "steps")
			if rc != nil {
				_ = rc.Close()
			}
			return e
		},
		func() error { _, e := c.Cancel(ctx, id); return e },
		func() error { _, e := c.WaitRun(ctx, id, 2*time.Second); return e },
		func() error {
			rc, _, e := c.StreamArtifact(ctx, id)
			if rc != nil {
				_ = rc.Close()
			}
			return e
		},
	} {
		if err := call(); err != nil {
			t.Fatal(err)
		}
	}
	want := "/v1/runs/2026%2F..%2Fx"
	wantWait := want + "/wait"
	wantLogs := want + "/logs/steps"
	wantCancel := want + "/cancel"
	wantArt := want + "/artifacts/1"
	if len(paths) != 6 {
		t.Fatalf("paths = %v", paths)
	}
	for i, p := range paths {
		expect := []string{want, want + "/events", wantLogs, wantCancel, wantWait, wantArt}[i]
		if p != expect {
			t.Fatalf("call %d path = %q, want %q (run id must be escaped as one path segment)", i, p, expect)
		}
	}
}

// 项目 id 出现在 URL 路径里，必须作为一段转义：含 "/" 的 id 会改写路由打到别的端点。
func TestProjectIDIsPathEscaped(t *testing.T) {
	pid := "p/../x"
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.EscapedPath())
		_ = json.NewEncoder(w).Encode(map[string]string{"id": "t", "token": "tok"})
	}))
	defer srv.Close()
	c, err := client.New(client.Config{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := c.DeleteProject(ctx, pid); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.CreateToken(ctx, pid, "runner"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ListTokens(ctx, pid); err != nil {
		t.Fatal(err)
	}
	if err := c.RevokeToken(ctx, pid, "t/../x"); err != nil {
		t.Fatal(err)
	}
	want := "/v1/projects/p%2F..%2Fx"
	expect := []string{want, want + "/tokens", want + "/tokens", want + "/tokens/t%2F..%2Fx"}
	if len(paths) != len(expect) {
		t.Fatalf("paths = %v", paths)
	}
	for i, p := range paths {
		if p != expect[i] {
			t.Fatalf("call %d path = %q, want %q", i, p, expect[i])
		}
	}
}

// 事件流分页：客户端必须跟到最后一页；只取第一页会让长 run 的事件"缺后半段"。
func TestEventsFollowsPagination(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		after := r.URL.Query().Get("after")
		var out []map[string]any
		switch after {
		case "":
			out = []map[string]any{{"seq": 1}, {"seq": 2}}
			w.Header().Set("X-Next-After", "2")
		case "2":
			out = []map[string]any{{"seq": 3}, {"seq": 4}}
			w.Header().Set("X-Next-After", "4")
		default:
			out = []map[string]any{{"seq": 5}}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()
	c, err := client.New(client.Config{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	b, err := c.Events(context.Background(), "20261216T010101-p1-abcd")
	if err != nil {
		t.Fatal(err)
	}
	var evs []struct {
		Seq int `json:"seq"`
	}
	if err := json.Unmarshal(b, &evs); err != nil {
		t.Fatal(err)
	}
	if len(evs) != 5 || evs[4].Seq != 5 {
		t.Fatalf("events = %+v, want 5 aggregated", evs)
	}
}

// 流式日志不受 64MiB 内存上限约束：服务端证据最大 500MiB，整份读会 OOM/被拒。
func TestStreamLogsBeyondMemoryCap(t *testing.T) {
	const total = 65 << 20 // 65MiB
	chunk := bytes.Repeat([]byte("x"), 1<<20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for i := 0; i < total/len(chunk); i++ {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	defer srv.Close()
	c, err := client.New(client.Config{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	rc, err := c.StreamLogs(context.Background(), "20261216T010101-p1-abcd", "steps")
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	n, err := io.Copy(io.Discard, rc)
	if err != nil {
		t.Fatal(err)
	}
	if n != total {
		t.Fatalf("streamed %d bytes, want %d", n, total)
	}
}

// 流式端点出错时仍返回结构化 *Error（code 来自响应体），CLI 才能按 4xx→30 映射。
func TestStreamErrorCarriesCode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]string{"code": "integrity_broken", "message": "bad"})
	}))
	defer srv.Close()
	c, err := client.New(client.Config{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.StreamLogs(context.Background(), "20261216T010101-p1-abcd", "steps")
	var ce *client.Error
	if !errors.As(err, &ce) || ce.Status != http.StatusConflict || ce.Code != "integrity_broken" {
		t.Fatalf("err = %v", err)
	}
}

// 错误体超过读取上限时，*Error 的消息不能是空串（原因要带出去）。
func TestStreamErrorOversizeBodyKeepsReason(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write(bytes.Repeat([]byte("x"), 100<<10))
	}))
	defer srv.Close()
	c, err := client.New(client.Config{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = c.StreamArtifact(context.Background(), "20261216T010101-p1-abcd")
	var ce *client.Error
	if !errors.As(err, &ce) || ce.Message == "" {
		t.Fatalf("err = %v, want non-empty message", err)
	}
}
