package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// 传输层此前没有任何超时：服务端挂住（连接不响应、握手不完成、收不到响应头）时
// CLI 永远等下去。连接与 TLS 握手超时兜底读超时；响应头超时必须大于服务端 /wait
// 的最长挂起（120s），否则正常 wait 会被自己掐断。
func TestNewWiresTransportTimeouts(t *testing.T) {
	c, err := New(Config{BaseURL: "https://a.example.com:8165"})
	if err != nil {
		t.Fatal(err)
	}
	tr, ok := c.hc.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport type = %T", c.hc.Transport)
	}
	if tr.DialContext == nil {
		t.Fatal("transport has no dial timeout")
	}
	if tr.TLSHandshakeTimeout <= 0 {
		t.Fatalf("TLSHandshakeTimeout = %v, want > 0", tr.TLSHandshakeTimeout)
	}
	if tr.ResponseHeaderTimeout <= 120*time.Second {
		t.Fatalf("ResponseHeaderTimeout = %v, must exceed the 120s server wait", tr.ResponseHeaderTimeout)
	}
	if tr.ResponseHeaderTimeout > 10*time.Minute {
		t.Fatalf("ResponseHeaderTimeout = %v, too long to bound a hung server", tr.ResponseHeaderTimeout)
	}
	if c.hc.Timeout != 0 {
		t.Fatalf("http.Client.Timeout = %v: must stay 0, it would cut off long log/artifact streams", c.hc.Timeout)
	}
}

// 响应头超时要真的生效：接住连接但永不回话的服务端，客户端必须在限定时间内自己断开。
func TestResponseHeaderTimeoutFiresOnHungServer(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-block:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(block)

	old := responseHeaderTimeout
	responseHeaderTimeout = 150 * time.Millisecond
	t.Cleanup(func() { responseHeaderTimeout = old })

	c, err := New(Config{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = c.GetRun(context.Background(), "r1")
	if err == nil {
		t.Fatal("hung server must fail, got nil error")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("GetRun on hung server took %s; response-header timeout not applied", d)
	}
}

// WaitRun 的单次请求不能超出调用方给的等待预算：服务端挂住时应按总超时返回
// 「still in progress」错误，而不是无限等（此前请求 ctx 直接沿用调用方 ctx，
// 总超时只在两次请求之间检查，单次挂死就永久卡住）。
func TestWaitRunBoundsEachRequestByOverallTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()

	c, err := New(Config{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = c.WaitRun(context.Background(), "r1", 300*time.Millisecond)
	if err == nil {
		t.Fatal("WaitRun against hung server must fail")
	}
	if !strings.Contains(err.Error(), "still in progress") {
		t.Fatalf("err = %v, want still-in-progress timeout", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("WaitRun took %s, budget 300ms not enforced on the in-flight request", d)
	}
}

// 调用方 ctx 取消时错误要能认出是 ctx（errors.Is 链不能断）。
func TestWaitRunPropagatesCallerCancel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()
	c, err := New(Config{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	if _, err := c.WaitRun(ctx, "r1", 5*time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

// R2-CLI-2：响应头已到、body 一直不结束时，非流式 JSON 读必须按 bodyReadTimeout 收口，
// 否则一次挂住的 GET 会让 CLI（caffeinate 下）永远等下去。
func TestDoBodyReadTimesOut(t *testing.T) {
	old := bodyReadTimeout
	bodyReadTimeout = 150 * time.Millisecond
	defer func() { bodyReadTimeout = old }()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	}))
	defer srv.Close()

	c, err := New(Config{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := c.GetRun(context.Background(), "20261216T010101-p1-abcd"); err == nil {
		t.Fatal("stalled body must produce an error, not a hang")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("body stall took %v, want it closed near %v", d, bodyReadTimeout)
	}
}

// R2-CLI-13：明文 http 只允许回环；scheme 只允许 http/https。
func TestNewRejectsPlaintextToNonLoopback(t *testing.T) {
	for _, base := range []string{"http://192.0.2.5:8165", "http://pve-ci.example.com:8165"} {
		if _, err := New(Config{BaseURL: base}); err == nil {
			t.Errorf("%s: plaintext http to a non-loopback host must be refused", base)
		}
	}
	for _, base := range []string{"http://127.0.0.1:8165", "http://localhost:8165", "http://[::1]:8165", "https://192.0.2.5:8165"} {
		if _, err := New(Config{BaseURL: base}); err != nil {
			t.Errorf("%s: must be accepted: %v", base, err)
		}
	}
	if _, err := New(Config{BaseURL: "ftp://127.0.0.1"}); err == nil {
		t.Error("unsupported scheme must be refused")
	}
}

// R2-CLI-5：run submit 的 200/202 区分字段必须是小写 created，消费方按 camelCase 读。
func TestRunRefJSONUsesCamelCaseCreated(t *testing.T) {
	b, err := json.Marshal(RunRef{RunID: "r1", State: "queued", Created: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"created":true`) {
		t.Fatalf("RunRef JSON = %s, want lowercase created key", b)
	}
	if strings.Contains(string(b), "Created") {
		t.Fatalf("RunRef JSON = %s, must not leak the Go field name", b)
	}
}
