// 用户管理：仅组织管理员可建号；口令只从请求体拿，不落日志。
package server

import (
	"net/http"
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
	id, err := s.cfg.Auth.CreateUser(r.Context(), body.Name, body.Password, body.OrgRole)
	if err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "user_rejected", err.Error())
		return
	}
	s.audit(r.Context(), sub.ID, "create_user", body.Name, "ok", map[string]any{"orgRole": body.OrgRole})
	writeJSON(w, http.StatusCreated, map[string]string{"id": id, "name": body.Name, "orgRole": body.OrgRole})
}
