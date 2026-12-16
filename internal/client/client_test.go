package client_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
	ref, err := c.SubmitRun(context.Background(), "p1", "tar1", "cfg1", nil, "idem-1")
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
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		project = r.Header.Get("X-Project")
		ctype = r.Header.Get("Content-Type")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"tarSha": strings.Repeat("a", 64), "contentSha": strings.Repeat("b", 64)})
	}))
	defer srv.Close()
	c, _ := client.New(client.Config{BaseURL: srv.URL, Bearer: "pat"})
	tarSHA, contentSHA, err := c.UploadSnapshot(context.Background(), "p1", bytes.NewReader([]byte("tar-bytes")))
	if err != nil {
		t.Fatal(err)
	}
	if project != "p1" || ctype != "application/x-tar" || len(tarSHA) != 64 || len(contentSHA) != 64 {
		t.Fatalf("project=%q ctype=%q tar=%q content=%q", project, ctype, tarSHA, contentSHA)
	}
}

func TestErrorDecoding(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_ = json.NewEncoder(w).Encode(map[string]string{"code": "idempotency_required", "message": "missing"})
	}))
	defer srv.Close()
	c, _ := client.New(client.Config{BaseURL: srv.URL, Bearer: "pat"})
	_, err := c.SubmitRun(context.Background(), "p1", "t", "c", nil, "")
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
