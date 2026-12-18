// 用户管理：仅组织管理员可建号；口令只从请求体拿，不落日志。
package server

import (
	"errors"
	"net/http"

	"github.com/MisonL/pve-ci/internal/auth"
	"github.com/MisonL/pve-ci/internal/store"
)

func (s *Server) adminCreateUser(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	if !s.isOrgAdmin(sub) {
		writeErr(w, http.StatusForbidden, "forbidden", "org admin required")
		return
	}
	var body struct {
		Name     string `json:"name"`
		Password string `json:"password"`
		OrgRole  string `json:"orgRole"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	if body.Name == "" {
		writeErr(w, http.StatusUnprocessableEntity, "bad_name", "name is required")
		return
	}
	if len(body.Password) < 8 {
		writeErr(w, http.StatusUnprocessableEntity, "weak_password", "password must be at least 8 characters")
		return
	}
	switch body.OrgRole {
	case "viewer", "runner", "admin":
	default:
		writeErr(w, http.StatusUnprocessableEntity, "bad_role", "unknown org role")
		return
	}
	if _, gerr := s.cfg.Store.GetUserByName(r.Context(), body.Name); gerr == nil {
		writeErr(w, http.StatusConflict, "user_exists", "user already exists")
		return
	} else if !errors.Is(gerr, store.ErrNotFound) {
		s.internalErr(w, r, "adminCreateUser", gerr)
		return
	}
	id, err := s.cfg.Auth.CreateUser(r.Context(), body.Name, body.Password, body.OrgRole)
	if err != nil {
		if errors.Is(err, auth.ErrForbidden) {
			writeErr(w, http.StatusUnprocessableEntity, "bad_role", "unknown org role")
			return
		}
		s.internalErr(w, r, "adminCreateUser", err)
		return
	}
	s.audit(r.Context(), sub.ID, "create_user", body.Name, "ok", map[string]any{"orgRole": body.OrgRole})
	writeJSON(w, http.StatusCreated, map[string]string{"id": id, "name": body.Name, "orgRole": body.OrgRole})
}
