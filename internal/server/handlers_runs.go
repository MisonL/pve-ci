// run 生命周期 API：提交（幂等）、读取、事件/日志/归档（出口脱敏）、取消与等待。
package server

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MisonL/pve-ci/internal/archive"
	"github.com/MisonL/pve-ci/internal/auth"
	"github.com/MisonL/pve-ci/internal/schema"
	"github.com/MisonL/pve-ci/internal/store"
	"github.com/MisonL/pve-ci/internal/worker"
)

type submitBody struct {
	Project   string          `json:"project"`
	TarSHA    string          `json:"tarSha"`
	ConfigSHA string          `json:"configSha"`
	Flags     json.RawMessage `json:"flags,omitempty"`
}

func (s *Server) submitRun(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	key := r.Header.Get("Idempotency-Key")
	raw, err := io.ReadAll(io.LimitReader(r.Body, (4<<20)+1))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "unreadable body")
		return
	}
	if len(raw) > 4<<20 {
		writeErr(w, http.StatusRequestEntityTooLarge, "body_too_large", "request body exceeds 4 MiB")
		return
	}
	var body submitBody
	if err := json.Unmarshal(raw, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "invalid JSON body")
		return
	}
	if key == "" {
		writeErr(w, http.StatusUnprocessableEntity, "idempotency_required", "Idempotency-Key header is required")
		return
	}
	if !schema.ValidProjectSlug(body.Project) {
		writeErr(w, http.StatusUnprocessableEntity, "bad_project", "invalid project id")
		return
	}
	if body.TarSHA == "" || body.ConfigSHA == "" {
		writeErr(w, http.StatusUnprocessableEntity, "bad_request", "tarSha and configSha are required")
		return
	}
	if !s.can(r.Context(), sub, body.Project, auth.ActionSubmitRun) {
		s.auditDenied(r, sub.ID, "submit_run", body.Project)
		writeErr(w, http.StatusForbidden, "forbidden", "submit_run role required")
		return
	}
	if _, gerr := s.cfg.Store.GetProject(r.Context(), body.Project); errors.Is(gerr, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "unknown_project", "project not found")
		return
	} else if gerr != nil {
		s.internalErr(w, r, "submitRun", gerr)
		return
	}
	if s.cfg.Worker == nil {
		writeErr(w, http.StatusServiceUnavailable, "not_ready", "worker unavailable")
		return
	}
	flags := "{}"
	if len(body.Flags) > 0 {
		flags = string(body.Flags)
	}
	run, created, err := s.cfg.Worker.Submit(r.Context(), worker.SubmitParams{
		Project: body.Project, Actor: sub.ID, TarSHA: body.TarSHA, ConfigSHA: body.ConfigSHA,
		FlagsJSON: flags, IdempotencyKey: key, RequestHash: sha256Hex(raw),
		Auth: &store.ProjectActor{ProjectID: body.Project, ActorID: sub.ID, OrgAdmin: actorGrantsOrgAdmin(sub)},
	})
	switch {
	case errors.Is(err, store.ErrIdempotencyConflict):
		writeErr(w, http.StatusConflict, "idempotency_conflict", "same key with a different request body")
		return
	case errors.Is(err, worker.ErrSnapshotForbidden):
		writeErr(w, http.StatusForbidden, "forbidden", "snapshot belongs to another actor")
		return
	case errors.Is(err, worker.ErrTemplateMismatch):
		writeErr(w, http.StatusUnprocessableEntity, "config_template_mismatch",
			"ci.json vm.template does not match the configured template")
		return
	case errors.Is(err, worker.ErrBadFlags):
		writeErr(w, http.StatusUnprocessableEntity, "bad_flags", "flags must be an object with known boolean keys")
		return
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusUnprocessableEntity, "unknown_snapshot_or_config", "snapshot or ci config not found")
		return
	case errors.Is(err, store.ErrForbiddenActor):
		s.auditDenied(r, sub.ID, "submit_run", body.Project)
		writeErr(w, http.StatusForbidden, "forbidden", "submit_run role required")
		return
	case err != nil:
		// worker/store 的原始错误可能带节点地址或 schema 细节：只进日志，不回显。
		s.internalErrCode(w, r, "submitRun", "submit_failed", err)
		return
	}
	s.audit(r.Context(), sub.ID, "submit_run", run.ID, "ok", map[string]any{"project": run.Project, "idempotent": !created})
	status := http.StatusOK // 200 replay / 202 first
	if created {
		status = http.StatusAccepted
	}
	writeJSON(w, status, map[string]any{"runId": run.ID, "state": run.State, "attachedTo": run.AttachedTo})
}

func (s *Server) listRuns(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	project := r.URL.Query().Get("project")
	if project == "" {
		writeErr(w, http.StatusBadRequest, "bad_request", "project query required")
		return
	}
	if !s.can(r.Context(), sub, project, auth.ActionReadRun) {
		s.auditDenied(r, sub.ID, "list_runs", project)
		writeErr(w, http.StatusForbidden, "forbidden", "read_run role required")
		return
	}
	runs, err := s.cfg.Store.ListRuns(r.Context(), project, 50)
	if err != nil {
		s.internalErr(w, r, "listRuns", err)
		return
	}
	out := make([]map[string]any, 0, len(runs))
	for _, run := range runs {
		out = append(out, runSummary(run))
	}
	writeJSON(w, http.StatusOK, out)
}

func runSummary(run *store.Run) map[string]any {
	var verdict any
	if len(run.VerdictJSON) > 0 {
		// verdict 也是出口：build 错误文本可能带凭据，与 events/logs 一样先脱敏。
		verdict = json.RawMessage(archive.Redact(run.VerdictJSON))
	}
	return map[string]any{
		"runId": run.ID, "project": run.Project, "actor": run.Actor, "state": run.State,
		"cluster": run.Cluster, "attachedTo": run.AttachedTo, "createdAt": run.CreatedAt,
		"startedAt": run.StartedAt, "finishedAt": run.FinishedAt, "verdict": verdict,
	}
}

func (s *Server) getRun(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	run, ok := s.runOrErr(w, r, sub)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, runSummary(run))
}

func (s *Server) getEvents(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	run, ok := s.runOrErr(w, r, sub)
	if !ok {
		return
	}
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	var evs []store.Event
	var err error
	if epStr := r.URL.Query().Get("epoch"); epStr != "" {
		// 新游标 (epoch, seq)：兼容旧客户端（只带 after 时仍是原 seq 语义）。
		epoch, perr := strconv.ParseInt(epStr, 10, 64)
		if perr != nil || epoch < 0 {
			writeErr(w, http.StatusBadRequest, "invalid_args", "epoch must be a non-negative integer")
			return
		}
		evs, err = s.cfg.Store.EventsAfter(r.Context(), run.ID, epoch, after)
	} else {
		evs, err = s.cfg.Store.Events(r.Context(), run.ID, after)
	}
	if err != nil {
		s.internalErr(w, r, "getEvents", err)
		return
	}
	out := make([]map[string]any, 0, len(evs))
	for _, ev := range evs {
		out = append(out, map[string]any{
			"epoch": ev.Epoch, "seq": ev.Seq, "type": ev.Type, "at": ev.At, "data": json.RawMessage(archive.Redact(ev.Data)),
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) getLogs(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	run, ok := s.runOrErr(w, r, sub)
	if !ok {
		return
	}
	if !s.can(r.Context(), sub, run.Project, auth.ActionReadLogs) {
		writeErr(w, http.StatusForbidden, "forbidden", "read_logs role required")
		return
	}
	step := r.PathValue("step")
	if !validStepName(step) {
		writeErr(w, http.StatusBadRequest, "bad_request", "invalid step name")
		return
	}
	dir, ok := s.archiveDir(run)
	if !ok {
		writeErr(w, http.StatusGone, "no_archive", "archive unavailable")
		return
	}
	// 与 CLI logs 同口径：只有经 checksums 校验的文件才发出去。
	b, err := archive.ReadSealed(dir, "steps/"+step+".log")
	if err != nil {
		switch {
		case errors.Is(err, fs.ErrNotExist):
			writeErr(w, http.StatusNotFound, "not_found", "log not found")
		case errors.Is(err, archive.ErrIntegrity):
			writeErr(w, http.StatusConflict, "integrity_broken", "archive integrity check failed")
		default:
			s.internalErr(w, r, "getLogs", err)
		}
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write(archive.Redact(b))
}

func validStepName(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			continue
		}
		return false
	}
	return !strings.Contains(s, "..")
}

// getArtifact 返回归档 tar 流；X-Archive-SHA256 是该 tar 的原始摘要，内容已脱敏。
func (s *Server) getArtifact(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	run, ok := s.runOrErr(w, r, sub)
	if !ok {
		return
	}
	if r.PathValue("n") != "1" {
		writeErr(w, http.StatusNotFound, "not_found", "artifact index out of range")
		return
	}
	dir, ok := s.archiveDir(run)
	if !ok {
		writeErr(w, http.StatusGone, "no_archive", "archive unavailable")
		return
	}
	if err := archive.Verify(dir); err != nil {
		if errors.Is(err, archive.ErrIntegrity) {
			writeErr(w, http.StatusConflict, "integrity_broken", "archive integrity check failed")
		} else {
			s.internalErr(w, r, "getArtifact", err)
		}
		return
	}
	tmp, err := os.CreateTemp("", "pveci-artifact-*.tar")
	if err != nil {
		s.internalErr(w, r, "getArtifact", err)
		return
	}
	defer os.Remove(tmp.Name())
	sha, err := writeArchiveTar(dir, tmp)
	if err != nil {
		_ = tmp.Close()
		s.internalErr(w, r, "getArtifact", err)
		return
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		_ = tmp.Close()
		s.internalErr(w, r, "getArtifact", err)
		return
	}
	defer tmp.Close()
	w.Header().Set("Content-Type", "application/x-tar")
	w.Header().Set("X-Archive-SHA256", sha)
	_, _ = io.Copy(w, tmp)
}

// writeArchiveTar 打包目录（内容脱敏）并返回 tar 摘要。
func writeArchiveTar(dir string, dst io.Writer) (string, error) {
	var files []string
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, rerr := filepath.Rel(dir, p)
		if rerr != nil {
			return rerr
		}
		files = append(files, rel)
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(files)
	hw := newHashWriter(dst)
	tw := tar.NewWriter(hw)
	for _, rel := range files {
		b, rerr := os.ReadFile(filepath.Join(dir, rel))
		if rerr != nil {
			return "", rerr
		}
		if rel != "attestation.json" {
			b = archive.Redact(b)
		}
		if werr := tw.WriteHeader(&tar.Header{Name: rel, Mode: 0o600, Size: int64(len(b))}); werr != nil {
			return "", werr
		}
		if _, werr := tw.Write(b); werr != nil {
			return "", werr
		}
	}
	if err := tw.Close(); err != nil {
		return "", err
	}
	return hw.Sum(), nil
}

func (s *Server) cancelRun(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	run, ok := s.runOrErr(w, r, sub)
	if !ok {
		return
	}
	own := run.Actor == sub.ID && s.can(r.Context(), sub, run.Project, auth.ActionCancelOwn)
	other := s.can(r.Context(), sub, run.Project, auth.ActionCancelOther)
	if !own && !other {
		writeErr(w, http.StatusForbidden, "forbidden", "cancel not allowed")
		return
	}
	if run.State == "done" {
		writeErr(w, http.StatusConflict, "run_finished", "run already finished")
		return
	}
	if err := s.cfg.Store.RequestCancel(r.Context(), run.ID); err != nil {
		s.internalErr(w, r, "cancelRun", err)
		return
	}
	s.audit(r.Context(), sub.ID, "cancel_run", run.ID, "ok", nil)
	writeJSON(w, http.StatusOK, map[string]any{"runId": run.ID, "cancelRequested": true})
}

func (s *Server) waitRun(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	run, ok := s.runOrErr(w, r, sub)
	if !ok {
		return
	}
	timeout := waitDefault
	if v := r.URL.Query().Get("timeout"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			timeout = time.Duration(n) * time.Second
		}
	}
	if timeout > waitMax {
		timeout = waitMax
	}
	deadline := time.Now().Add(timeout)
	for {
		cur, err := s.cfg.Store.GetRun(r.Context(), run.ID)
		if err != nil {
			writeErr(w, http.StatusNotFound, "not_found", "run not found")
			return
		}
		if cur.State == "done" {
			writeJSON(w, http.StatusOK, runSummary(cur))
			return
		}
		if time.Now().After(deadline) {
			writeErr(w, http.StatusRequestTimeout, "wait_timeout", "run still in progress")
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
}

type hashWriter struct {
	w io.Writer
	h hash.Hash
}

func newHashWriter(w io.Writer) *hashWriter { return &hashWriter{w: w, h: sha256.New()} }

func (h *hashWriter) Write(p []byte) (int, error) {
	h.h.Write(p)
	return h.w.Write(p)
}

func (h *hashWriter) Sum() string {
	sum := h.h.Sum(nil)
	return hex.EncodeToString(sum)
}

func (s *Server) listClusters(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	if sub == nil {
		writeErr(w, http.StatusUnauthorized, "unauthenticated", "login required")
		return
	}
	clusters, err := s.cfg.Store.ListClusters(r.Context())
	if err != nil {
		s.internalErr(w, r, "listClusters", err)
		return
	}
	writeJSON(w, http.StatusOK, clusters)
}
