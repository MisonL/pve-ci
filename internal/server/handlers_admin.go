// 管理面：项目、成员、CI 配置、令牌、集群、回收、容量与审计。
package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/MisonL/pve-ci/internal/auth"
	"github.com/MisonL/pve-ci/internal/schema"
	"github.com/MisonL/pve-ci/internal/store"
)

func (s *Server) listProjects(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	projects, err := s.cfg.Store.ListProjects(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	out := make([]store.Project, 0, len(projects))
	for _, p := range projects {
		if sub.TokenProject != "" && p.ID != sub.TokenProject {
			continue
		}
		if sub.TokenProject == "" && effectiveOrgRole(sub) != "admin" {
			if _, err := s.cfg.Store.ProjectRole(r.Context(), sub.ID, p.ID); err != nil {
				continue
			}
		}
		out = append(out, p)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) createProject(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	if !s.isOrgAdmin(sub) {
		writeErr(w, http.StatusForbidden, "forbidden", "org admin required")
		return
	}
	var body struct{ ID, Name string }
	if !readJSON(w, r, &body) {
		return
	}
	if !schema.ValidProjectSlug(body.ID) {
		writeErr(w, http.StatusUnprocessableEntity, "bad_project", "invalid project id")
		return
	}
	if body.Name == "" {
		body.Name = body.ID
	}
	if err := s.cfg.Store.CreateProject(r.Context(), body.ID, body.Name); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "project_exists", err.Error())
		return
	}
	s.audit(r.Context(), sub.ID, "create_project", body.ID, "ok", nil)
	writeJSON(w, http.StatusCreated, store.Project{ID: body.ID, Name: body.Name})
}

func (s *Server) deleteProject(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	if !s.isOrgAdmin(sub) {
		writeErr(w, http.StatusForbidden, "forbidden", "org admin required")
		return
	}
	id := r.PathValue("id")
	if err := s.cfg.Store.DeleteProject(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrProjectBusy) {
			writeErr(w, http.StatusConflict, "project_busy", "project still has non-terminal runs")
			return
		}
		writeErr(w, http.StatusNotFound, "not_found", "project not found")
		return
	}
	s.audit(r.Context(), sub.ID, "delete_project", id, "ok", nil)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) listMembers(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	id := r.PathValue("id")
	if !s.can(r.Context(), sub, id, auth.ActionManageMembers) && !s.isOrgAdmin(sub) {
		writeErr(w, http.StatusForbidden, "forbidden", "manage_members required")
		return
	}
	members, err := s.cfg.Store.ListMembers(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if members == nil {
		members = []store.Member{}
	}
	writeJSON(w, http.StatusOK, members)
}

func (s *Server) addMember(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	id := r.PathValue("id")
	if !s.can(r.Context(), sub, id, auth.ActionManageMembers) && !s.isOrgAdmin(sub) {
		writeErr(w, http.StatusForbidden, "forbidden", "manage_members required")
		return
	}
	var body struct{ UserID, Role string }
	if !readJSON(w, r, &body) {
		return
	}
	switch body.Role {
	case "viewer", "runner", "maintainer", "admin":
	default:
		writeErr(w, http.StatusUnprocessableEntity, "bad_role", "unknown project role")
		return
	}
	if err := s.cfg.Store.AddMember(r.Context(), id, body.UserID, body.Role); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_member", err.Error())
		return
	}
	s.audit(r.Context(), sub.ID, "add_member", id, "ok", map[string]any{"userId": body.UserID, "role": body.Role})
	writeJSON(w, http.StatusOK, map[string]string{"project": id, "userId": body.UserID, "role": body.Role})
}

func (s *Server) removeMember(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	id := r.PathValue("id")
	if !s.can(r.Context(), sub, id, auth.ActionManageMembers) && !s.isOrgAdmin(sub) {
		writeErr(w, http.StatusForbidden, "forbidden", "manage_members required")
		return
	}
	uid := r.PathValue("uid")
	if err := s.cfg.Store.RemoveMember(r.Context(), id, uid); err != nil {
		writeErr(w, http.StatusNotFound, "not_found", "member not found")
		return
	}
	s.audit(r.Context(), sub.ID, "remove_member", id, "ok", map[string]any{"userId": uid})
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) publishConfig(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	id := r.PathValue("id")
	if !s.can(r.Context(), sub, id, auth.ActionPublishConfig) {
		s.auditDenied(r, sub.ID, "publish_config", id)
		writeErr(w, http.StatusForbidden, "forbidden", "publish_config required")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "unreadable body")
		return
	}
	if len(raw) == 0 {
		writeErr(w, http.StatusBadRequest, "bad_request", "empty ci.json")
		return
	}
	if _, perr := s.cfg.Store.GetProject(r.Context(), id); errors.Is(perr, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "not_found", "project not found")
		return
	} else if perr != nil {
		writeErr(w, http.StatusInternalServerError, "internal", perr.Error())
		return
	}
	sha := sha256Hex(raw)
	var probe struct {
		SchemaVersion int `json:"schemaVersion"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		writeErr(w, http.StatusBadRequest, "config_rejected", "invalid ci.json: "+err.Error())
		return
	}
	if probe.SchemaVersion != 2 {
		writeErr(w, http.StatusBadRequest, "config_rejected",
			fmt.Sprintf("unsupported schemaVersion %d (want 2)", probe.SchemaVersion))
		return
	}
	if err := s.cfg.Store.PutCIConfig(r.Context(), id, sha, strconv.Itoa(probe.SchemaVersion), raw); err != nil {
		writeErr(w, http.StatusBadRequest, "config_rejected", err.Error())
		return
	}
	s.audit(r.Context(), sub.ID, "publish_config", id, "ok", map[string]any{"sha": sha})
	writeJSON(w, http.StatusCreated, map[string]string{"sha": sha})
}

func (s *Server) listConfigs(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	id := r.PathValue("id")
	// ci.json 内含 env 等运行配置：只对可发布配置的角色（maintainer+）开放原文。
	if !s.can(r.Context(), sub, id, auth.ActionPublishConfig) {
		s.auditDenied(r, sub.ID, "list_configs", id)
		writeErr(w, http.StatusForbidden, "forbidden", "publish_config required")
		return
	}
	cfgs, err := s.cfg.Store.ListCIConfigs(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	out := make([]map[string]any, 0, len(cfgs))
	for _, c := range cfgs {
		out = append(out, map[string]any{
			"project": c.Project, "sha": c.SHA, "schemaVersion": c.SchemaVersion,
			"raw": json.RawMessage(c.Raw), "createdAt": c.CreatedAt,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) createProjectToken(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	id := r.PathValue("id")
	if !s.can(r.Context(), sub, id, auth.ActionManageTokens) {
		writeErr(w, http.StatusForbidden, "forbidden", "manage_tokens required")
		return
	}
	var body struct{ Role string }
	if !readJSON(w, r, &body) {
		return
	}
	tid, plain, err := s.cfg.Auth.CreateToken(r.Context(), sub, id, body.Role, 90*24*time.Hour)
	if err != nil {
		writeErr(w, http.StatusForbidden, "forbidden", err.Error())
		return
	}
	s.audit(r.Context(), sub.ID, "create_token", id, "ok", map[string]any{"role": body.Role})
	writeJSON(w, http.StatusOK, map[string]string{"id": tid, "token": plain, "role": body.Role})
}

func (s *Server) listProjectTokens(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	id := r.PathValue("id")
	if !s.can(r.Context(), sub, id, auth.ActionManageTokens) {
		writeErr(w, http.StatusForbidden, "forbidden", "manage_tokens required")
		return
	}
	toks, err := s.cfg.Store.ListTokens(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if toks == nil {
		toks = []store.Token{}
	}
	writeJSON(w, http.StatusOK, toks)
}

func (s *Server) revokeProjectToken(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	id := r.PathValue("id")
	if !s.can(r.Context(), sub, id, auth.ActionManageTokens) {
		writeErr(w, http.StatusForbidden, "forbidden", "manage_tokens required")
		return
	}
	if err := s.cfg.Store.RevokeToken(r.Context(), id, r.PathValue("tid")); err != nil {
		writeErr(w, http.StatusNotFound, "not_found", "token not found")
		return
	}
	s.audit(r.Context(), sub.ID, "revoke_token", id, "ok", nil)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) adminAddCluster(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	if !s.isOrgAdmin(sub) {
		writeErr(w, http.StatusForbidden, "forbidden", "org admin required")
		return
	}
	var body struct{ ID, Node string }
	if !readJSON(w, r, &body) {
		return
	}
	if !schema.ValidClusterID(body.ID) || body.Node == "" {
		writeErr(w, http.StatusUnprocessableEntity, "bad_cluster", "invalid cluster id or node")
		return
	}
	if err := s.cfg.Store.CreateCluster(r.Context(), body.ID, body.Node); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "cluster_exists", err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, store.Cluster{ID: body.ID, Node: body.Node})
}

func (s *Server) adminListTokens(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	if !s.isOrgAdmin(sub) {
		writeErr(w, http.StatusForbidden, "forbidden", "org admin required")
		return
	}
	toks, err := s.cfg.Store.ListTokens(r.Context(), "")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if toks == nil {
		toks = []store.Token{}
	}
	writeJSON(w, http.StatusOK, toks)
}

func (s *Server) adminReap(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	if !s.isOrgAdmin(sub) {
		writeErr(w, http.StatusForbidden, "forbidden", "org admin required")
		return
	}
	if s.cfg.Worker == nil {
		writeErr(w, http.StatusServiceUnavailable, "not_ready", "worker unavailable")
		return
	}
	dry := r.URL.Query().Get("execute") != "true"
	acts, err := s.cfg.Worker.Reap(r.Context(), dry)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "reap_failed", err.Error())
		return
	}
	s.audit(r.Context(), sub.ID, "reap", "host", "ok", map[string]any{"dryRun": dry, "actions": len(acts)})
	writeJSON(w, http.StatusOK, map[string]any{"dryRun": dry, "actions": acts})
}

func (s *Server) capacity(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	// 全集群分配视图含各项目 run 信息：只对组织管理员开放。
	if !s.isOrgAdmin(sub) {
		writeErr(w, http.StatusForbidden, "forbidden", "org admin required")
		return
	}
	clusters, err := s.cfg.Store.ListClusters(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	out := map[string][]store.Allocation{}
	for _, c := range clusters {
		allocs, aerr := s.cfg.Store.Allocations(r.Context(), c.ID)
		if aerr != nil {
			writeErr(w, http.StatusInternalServerError, "internal", aerr.Error())
			return
		}
		out[c.ID] = allocs
	}
	writeJSON(w, http.StatusOK, map[string]any{"allocations": out})
}

func (s *Server) listAudit(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	if effectiveOrgRole(sub) != "admin" || sub.TokenProject != "" {
		writeErr(w, http.StatusForbidden, "forbidden", "org admin required")
		return
	}
	rows, err := s.cfg.Store.ListAudit(r.Context(), 200)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if rows == nil {
		rows = []store.AuditRow{}
	}
	writeJSON(w, http.StatusOK, rows)
}
