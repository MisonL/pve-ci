// 源码快照上传：tar 流 + 上限 256MiB，落盘前由 source.Store 校验并扫密钥。
package server

import (
	"errors"
	"net/http"

	"github.com/MisonL/pve-ci/internal/auth"
	"github.com/MisonL/pve-ci/internal/schema"
	"github.com/MisonL/pve-ci/internal/source"
)

func (s *Server) uploadSnapshot(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	project := r.Header.Get("X-Project")
	if !schema.ValidProjectSlug(project) {
		writeErr(w, http.StatusBadRequest, "bad_project", "X-Project header required")
		return
	}
	if !s.can(r.Context(), sub, project, auth.ActionSubmitRun) {
		s.auditDenied(r, sub.ID, "snapshot_upload", project)
		writeErr(w, http.StatusForbidden, "forbidden", "submit_run role required")
		return
	}
	if s.cfg.Source == nil {
		writeErr(w, http.StatusServiceUnavailable, "not_ready", "snapshot store unavailable")
		return
	}
	if r.ContentLength > maxSnapshot {
		writeErr(w, http.StatusRequestEntityTooLarge, "snapshot_too_large", "snapshot exceeds 256MiB")
		return
	}
	row, err := s.cfg.Source.Save(r.Context(), project, sub.ID, http.MaxBytesReader(w, r.Body, maxSnapshot), maxSnapshot)
	switch {
	case errors.Is(err, source.ErrArchiveTooLarge):
		s.audit(r.Context(), sub.ID, "snapshot_upload", project, "denied", map[string]any{"reason": "too_large"})
		writeErr(w, http.StatusRequestEntityTooLarge, "snapshot_too_large", "snapshot exceeds limits")
		return
	case errors.Is(err, source.ErrPathEscape):
		s.audit(r.Context(), sub.ID, "snapshot_upload", project, "denied", map[string]any{"reason": "path_escape"})
		writeErr(w, http.StatusBadRequest, "path_escape", err.Error())
		return
	case errors.Is(err, source.ErrUnsupportedEntry):
		writeErr(w, http.StatusBadRequest, "unsupported_entry", err.Error())
		return
	case err != nil:
		writeErr(w, http.StatusBadRequest, "invalid_snapshot", err.Error())
		return
	}
	s.audit(r.Context(), sub.ID, "snapshot_upload", project, "ok", map[string]any{"tarSha": row.TarSHA})
	writeJSON(w, http.StatusCreated, map[string]any{
		"project": row.Project, "tarSha": row.TarSHA, "contentSha": row.ContentSHA, "size": row.Size,
	})
}
