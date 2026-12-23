// 用户管理：仅组织管理员可建号；口令只从请求体拿，不落日志。
package server

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/MisonL/pve-ci/internal/auth"
	"github.com/MisonL/pve-ci/internal/store"
)

func (s *Server) adminCreateUser(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	if !s.isOrgAdmin(sub) {
		s.deny(w, r, sub.ID, "create_user", "users", "org admin required")
		return
	}
	var body struct {
		Name     string `json:"name"`
		Password string `json:"password"`
		OrgRole  string `json:"orgRole"`
	}
	if !s.readJSON(w, r, &body) {
		return
	}
	if body.Name == "" {
		s.writeErr(w, http.StatusUnprocessableEntity, "bad_name", "name is required")
		return
	}
	if len(body.Name) > auth.MaxUserNameLen {
		s.writeErr(w, http.StatusUnprocessableEntity, "bad_name", "name is too long")
		return
	}
	if len(body.Password) < auth.MinPasswordLen {
		s.writeErr(w, http.StatusUnprocessableEntity, "weak_password", fmt.Sprintf("password must be at least %d characters", auth.MinPasswordLen))
		return
	}
	switch body.OrgRole {
	case "viewer", "runner", "admin":
	default:
		s.writeErr(w, http.StatusUnprocessableEntity, "bad_role", "unknown org role")
		return
	}
	if _, gerr := s.cfg.Store.GetUserByName(r.Context(), body.Name); gerr == nil {
		s.writeErr(w, http.StatusConflict, "user_exists", "user already exists")
		return
	} else if !errors.Is(gerr, store.ErrNotFound) {
		s.internalErr(w, r, "adminCreateUser", gerr)
		return
	}
	id, err := s.cfg.Auth.CreateUser(r.Context(), body.Name, body.Password, body.OrgRole)
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrForbidden):
			s.writeErr(w, http.StatusUnprocessableEntity, "bad_role", "unknown org role")
		case errors.Is(err, auth.ErrBadUserName):
			s.writeErr(w, http.StatusUnprocessableEntity, "bad_name", "invalid name")
		case errors.Is(err, store.ErrDuplicateUser):
			// 预检查与插入之间的竞态（同名并发创建）落到同一个 409，
			// 别让「已经存在」以 500 收场。
			s.writeErr(w, http.StatusConflict, "user_exists", "user already exists")
		case errors.Is(err, auth.ErrWeakPassword):
			s.writeErr(w, http.StatusUnprocessableEntity, "weak_password", fmt.Sprintf("password must be at least %d characters", auth.MinPasswordLen))
		default:
			s.internalErr(w, r, "adminCreateUser", err)
		}
		return
	}
	s.audit(r.Context(), sub.ID, "create_user", body.Name, "ok", map[string]any{"orgRole": body.OrgRole})
	s.writeJSON(w, http.StatusCreated, map[string]string{"id": id, "name": body.Name, "orgRole": body.OrgRole})
}

// adminDisableUser 停用账号并吊销其会话与 PAT（auth.DisableUser 已有实现，此前没有 HTTP 入口，
// 运维只能直改数据库）。
func (s *Server) adminDisableUser(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	if !s.isOrgAdmin(sub) {
		s.deny(w, r, sub.ID, "disable_user", r.PathValue("id"), "org admin required")
		return
	}
	id := r.PathValue("id")
	if id == "" {
		s.writeErr(w, http.StatusBadRequest, "bad_request", "user id required")
		return
	}
	u, err := s.cfg.Store.GetUserByID(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		s.writeErr(w, http.StatusNotFound, "not_found", "user not found")
		return
	} else if err != nil {
		s.internalErr(w, r, "adminDisableUser", err)
		return
	}
	if u.ID == sub.ID {
		// 自锁会把最后一个管理员踢出去；交给另一个管理员操作。
		s.writeErr(w, http.StatusConflict, "self_disable", "cannot disable your own account")
		return
	}
	if err := s.cfg.Auth.DisableUser(r.Context(), id); err != nil {
		s.internalErr(w, r, "adminDisableUser", err)
		return
	}
	s.audit(r.Context(), sub.ID, "disable_user", u.Name, "ok", nil)
	s.writeJSON(w, http.StatusOK, map[string]string{"id": u.ID, "status": "disabled"})
}

// adminSetPassword 由组织管理员重置账号口令（改口令同时吊销既有凭据，见 auth.ChangePassword）。
func (s *Server) adminSetPassword(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	if !s.isOrgAdmin(sub) {
		s.deny(w, r, sub.ID, "change_password", r.PathValue("id"), "org admin required")
		return
	}
	id := r.PathValue("id")
	var body struct {
		Password string `json:"password"`
	}
	if !s.readJSON(w, r, &body) {
		return
	}
	if len(body.Password) < auth.MinPasswordLen {
		s.writeErr(w, http.StatusUnprocessableEntity, "weak_password", fmt.Sprintf("password must be at least %d characters", auth.MinPasswordLen))
		return
	}
	u, err := s.cfg.Store.GetUserByID(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		s.writeErr(w, http.StatusNotFound, "not_found", "user not found")
		return
	} else if err != nil {
		s.internalErr(w, r, "adminSetPassword", err)
		return
	}
	if err := s.cfg.Auth.ChangePassword(r.Context(), id, body.Password); err != nil {
		switch {
		case errors.Is(err, auth.ErrForbidden):
			s.writeErr(w, http.StatusConflict, "user_disabled", "user is disabled")
			return
		case errors.Is(err, auth.ErrWeakPassword):
			s.writeErr(w, http.StatusUnprocessableEntity, "weak_password", fmt.Sprintf("password must be at least %d characters", auth.MinPasswordLen))
			return
		}
		s.internalErr(w, r, "adminSetPassword", err)
		return
	}
	s.audit(r.Context(), sub.ID, "change_password", u.Name, "ok", nil)
	s.writeJSON(w, http.StatusOK, map[string]string{"id": u.ID})
}

// adminListUsers 给组织管理员一个查账号的入口：停用与改口令早有路由，列表没有，
// 排障只能按 install.md 里的说明直连数据库。password_hash 不在查询里（见 store.ListUsers）。
func (s *Server) adminListUsers(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	if !s.isOrgAdmin(sub) {
		s.auditDenied(r, sub.ID, "list_users", "users")
		s.writeErr(w, http.StatusForbidden, "forbidden", "org admin required")
		return
	}
	users, err := s.cfg.Store.ListUsers(r.Context())
	if err != nil {
		s.internalErr(w, r, "adminListUsers", err)
		return
	}
	out := make([]map[string]any, 0, len(users))
	for _, usr := range users {
		out = append(out, map[string]any{
			"id": usr.ID, "name": usr.Name, "orgRole": usr.OrgRole,
			"status": usr.Status, "createdAt": usr.CreatedAt,
		})
	}
	s.writeJSON(w, http.StatusOK, out)
}

// adminEnableUser 恢复被停用的账号。没有它，disable 就是单向门：停用账号的口令改不了
// （adminSetPassword 返回 409 user_disabled），只能直连数据库把 status 改回来。
func (s *Server) adminEnableUser(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	if !s.isOrgAdmin(sub) {
		s.auditDenied(r, sub.ID, "enable_user", r.PathValue("id"))
		s.writeErr(w, http.StatusForbidden, "forbidden", "org admin required")
		return
	}
	id := r.PathValue("id")
	if id == "" {
		s.writeErr(w, http.StatusBadRequest, "bad_request", "user id required")
		return
	}
	u, err := s.cfg.Store.GetUserByID(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		s.writeErr(w, http.StatusNotFound, "not_found", "user not found")
		return
	} else if err != nil {
		s.internalErr(w, r, "adminEnableUser", err)
		return
	}
	if err := s.cfg.Auth.EnableUser(r.Context(), id); err != nil {
		s.internalErr(w, r, "adminEnableUser", err)
		return
	}
	s.audit(r.Context(), sub.ID, "enable_user", u.Name, "ok", nil)
	s.writeJSON(w, http.StatusOK, map[string]string{"id": u.ID, "status": "active"})
}
