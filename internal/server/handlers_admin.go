// 管理面：项目、成员、CI 配置、令牌、集群、回收、容量与审计。
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/MisonL/pve-ci/internal/archive"
	"github.com/MisonL/pve-ci/internal/auth"
	"github.com/MisonL/pve-ci/internal/ciproj"
	"github.com/MisonL/pve-ci/internal/schema"
	"github.com/MisonL/pve-ci/internal/source"
	"github.com/MisonL/pve-ci/internal/store"
)

func (s *Server) listProjects(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	projects, err := s.cfg.Store.ListProjects(r.Context())
	if err != nil {
		s.internalErr(w, r, "listProjects", err)
		return
	}
	out := make([]store.Project, 0, len(projects))
	for _, p := range projects {
		if !s.isOrgAdmin(sub) {
			if _, ok := s.projectRole(r.Context(), sub, p.ID); !ok {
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
	if _, gerr := s.cfg.Store.GetProject(r.Context(), body.ID); gerr == nil {
		writeErr(w, http.StatusConflict, "project_exists", "project already exists")
		return
	} else if !errors.Is(gerr, store.ErrNotFound) {
		s.internalErr(w, r, "createProject", gerr)
		return
	}
	if err := s.cfg.Store.CreateProject(r.Context(), body.ID, body.Name); err != nil {
		s.internalErr(w, r, "createProject", err)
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
	if _, gerr := s.cfg.Store.GetProject(r.Context(), id); errors.Is(gerr, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "not_found", "project not found")
		return
	} else if gerr != nil {
		s.internalErr(w, r, "delete_project", gerr)
		return
	}
	if err := s.cfg.Store.DeleteProject(r.Context(), id); err != nil {
		switch {
		case errors.Is(err, store.ErrProjectBusy):
			writeErr(w, http.StatusConflict, "project_busy", "project still has non-terminal runs")
		case errors.Is(err, store.ErrProjectHeld):
			writeErr(w, http.StatusConflict, "project_busy", "project still holds active VM allocations")
		default:
			s.internalErr(w, r, "delete_project", err)
		}
		return
	}
	// DeleteProject 只操作数据库。文件系统清理由 handler 在事务成功后执行，
	// 避免 store 层反向依赖状态目录；失败只记录日志和审计，不能回滚已完成的项目删除。
	cleanupCtx := context.WithoutCancel(r.Context())
	if s.cfg.Source != nil || s.cfg.StateDir != "" {
		var removed []string
		var gcErr error
		if s.cfg.Source != nil {
			removed, gcErr = s.cfg.Source.PruneSnapshots(cleanupCtx, source.SnapshotRetentionWindow, s.now())
		} else {
			removed, gcErr = source.PruneSnapshots(cleanupCtx, s.cfg.StateDir, s.cfg.Store,
				source.SnapshotRetentionWindow, s.now())
		}
		if gcErr != nil {
			s.logf("delete_project %s: source snapshot cleanup removed=%d: %v", id, len(removed), gcErr)
			s.audit(cleanupCtx, sub.ID, "source_snapshot_gc", id, "error",
				map[string]any{"removed": len(removed), "error": gcErr.Error()})
		}
	}
	// 删除已提交：审计不能因客户端在 GC 期间断开（r.Context 取消）而丢失。
	s.audit(cleanupCtx, sub.ID, "delete_project", id, "ok", nil)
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
		s.internalErr(w, r, "listMembers", err)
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
	if body.UserID == "" {
		writeErr(w, http.StatusUnprocessableEntity, "bad_member", "userId is required")
		return
	}
	switch body.Role {
	case "viewer", "runner", "maintainer", "admin":
	default:
		writeErr(w, http.StatusUnprocessableEntity, "bad_role", "unknown project role")
		return
	}
	// 项目存在、actor 授权、目标账号有效、最后一名 admin 保护都在 store 事务内复核，
	// 避免「检查通过后成员被并发移除/降级」的 TOCTOU 窗口。
	actor := store.ProjectActor{ProjectID: id, ActorID: sub.ID, OrgAdmin: actorGrantsOrgAdmin(sub)}
	if err := s.cfg.Store.AddMemberChecked(r.Context(), actor, body.UserID, body.Role); err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			writeErr(w, http.StatusNotFound, "not_found", "project not found")
		case errors.Is(err, store.ErrForbiddenActor):
			s.auditDenied(r, sub.ID, "add_member", id)
			writeErr(w, http.StatusForbidden, "forbidden", "manage_members required")
		case errors.Is(err, store.ErrUnknownUser):
			writeErr(w, http.StatusUnprocessableEntity, "unknown_user", "user not found or inactive")
		case errors.Is(err, store.ErrLastAdmin):
			writeErr(w, http.StatusConflict, "last_admin", "cannot demote the last project admin; transfer admin first")
		default:
			s.internalErr(w, r, "addMember", err)
		}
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
	actor := store.ProjectActor{ProjectID: id, ActorID: sub.ID, OrgAdmin: actorGrantsOrgAdmin(sub)}
	if err := s.cfg.Store.RemoveMemberChecked(r.Context(), actor, uid); err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			writeErr(w, http.StatusNotFound, "not_found", "member not found")
		case errors.Is(err, store.ErrForbiddenActor):
			s.auditDenied(r, sub.ID, "remove_member", id)
			writeErr(w, http.StatusForbidden, "forbidden", "manage_members required")
		case errors.Is(err, store.ErrLastAdmin):
			writeErr(w, http.StatusConflict, "last_admin", "cannot remove the last project admin; transfer admin first")
		default:
			s.internalErr(w, r, "removeMember", err)
		}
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
	raw, err := io.ReadAll(io.LimitReader(r.Body, (1<<20)+1))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "unreadable body")
		return
	}
	if len(raw) > 1<<20 {
		// 超限不能静默截断：截断的 ci.json 会被当成"格式坏了"，客户端修错方向。
		writeErr(w, http.StatusRequestEntityTooLarge, "config_too_large", "ci.json exceeds 1 MiB")
		return
	}
	if len(raw) == 0 {
		writeErr(w, http.StatusBadRequest, "bad_request", "empty ci.json")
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
	// 校验器文案会回显 %q 原值（duration/step id/path 等）：这些值可能是被粘进来的
	// token 或口令，回显前统一脱敏。
	writeRejected := func(msg string) {
		writeErr(w, http.StatusBadRequest, "config_rejected", string(archive.Redact([]byte(msg))))
	}
	doc, err := ciproj.Parse(raw, "publish")
	if err != nil {
		writeRejected("invalid ci.json: " + err.Error())
		return
	}
	// 项目不存在先报 404（与既有契约一致），再谈 project 是否匹配。
	if _, gerr := s.cfg.Store.GetProject(r.Context(), id); errors.Is(gerr, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "not_found", "project not found")
		return
	} else if gerr != nil {
		s.internalErr(w, r, "publishConfig", gerr)
		return
	}
	// ci.json 的 project 会成为归档路径第一段，且 runner 要求它等于 run 所属项目；
	// 发布时就拒绝不匹配的配置，别等到 run 期才 config_invalid。
	if doc.Project != id {
		writeRejected(fmt.Sprintf("ci.json project %q does not match the URL project", doc.Project))
		return
	}
	actor := store.ProjectActor{ProjectID: id, ActorID: sub.ID, OrgAdmin: actorGrantsOrgAdmin(sub)}
	if err := s.cfg.Store.PutCIConfigChecked(r.Context(), actor, sha, strconv.Itoa(probe.SchemaVersion), raw); err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			writeErr(w, http.StatusNotFound, "not_found", "project not found")
		case errors.Is(err, store.ErrForbiddenActor):
			s.auditDenied(r, sub.ID, "publish_config", id)
			writeErr(w, http.StatusForbidden, "forbidden", "publish_config required")
		default:
			s.internalErr(w, r, "publishConfig", err)
		}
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
		s.internalErr(w, r, "listConfigs", err)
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
	if _, gerr := s.cfg.Store.GetProject(r.Context(), id); errors.Is(gerr, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "not_found", "project not found")
		return
	} else if gerr != nil {
		s.internalErr(w, r, "createProjectToken", gerr)
		return
	}
	var body struct{ Role string }
	if !readJSON(w, r, &body) {
		return
	}
	tid, plain, err := s.cfg.Auth.CreateToken(r.Context(), sub, id, body.Role, 90*24*time.Hour)
	if err != nil {
		if errors.Is(err, auth.ErrForbidden) {
			writeErr(w, http.StatusForbidden, "forbidden", "token role exceeds issuer role")
			return
		}
		s.internalErr(w, r, "createProjectToken", err)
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
	if _, gerr := s.cfg.Store.GetProject(r.Context(), id); errors.Is(gerr, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "not_found", "project not found")
		return
	} else if gerr != nil {
		s.internalErr(w, r, "listProjectTokens", gerr)
		return
	}
	toks, err := s.cfg.Store.ListTokens(r.Context(), id)
	if err != nil {
		s.internalErr(w, r, "listProjectTokens", err)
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
		s.internalErr(w, r, "adminAddCluster", err)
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
		s.internalErr(w, r, "adminListTokens", err)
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
		s.internalErrCode(w, r, "adminReap", "reap_failed", err)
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
		s.internalErr(w, r, "capacity", err)
		return
	}
	out := map[string][]store.Allocation{}
	for _, c := range clusters {
		allocs, aerr := s.cfg.Store.Allocations(r.Context(), c.ID)
		if aerr != nil {
			s.internalErr(w, r, "capacity", aerr)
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
		s.internalErr(w, r, "listAudit", err)
		return
	}
	if rows == nil {
		rows = []store.AuditRow{}
	}
	for i := range rows {
		rows[i].DetailJSON = string(archive.Redact([]byte(rows[i].DetailJSON)))
	}
	writeJSON(w, http.StatusOK, rows)
}
