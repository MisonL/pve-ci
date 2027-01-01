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
	s.writeJSON(w, http.StatusOK, out)
}

func (s *Server) createProject(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	if !s.isOrgAdmin(sub) {
		s.deny(w, r, sub.ID, "create_project", "projects", "org admin required")
		return
	}
	var body struct{ ID, Name string }
	if !s.readJSON(w, r, &body) {
		return
	}
	if !schema.ValidProjectSlug(body.ID) {
		s.writeErr(w, http.StatusUnprocessableEntity, "bad_project", "invalid project id")
		return
	}
	if body.Name == "" {
		body.Name = body.ID
	}
	if _, gerr := s.cfg.Store.GetProject(r.Context(), body.ID); gerr == nil {
		s.writeErr(w, http.StatusConflict, "project_exists", "project already exists")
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
	s.writeJSON(w, http.StatusCreated, store.Project{ID: body.ID, Name: body.Name})
}

// projectImpact 是删除的预览出口。它不写审计：纯读，且数字本身不含跨项目细节之外的信息，
// 与 clusters/capacity 一类只读管理视图同口径。
func (s *Server) projectImpact(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	if !s.isOrgAdmin(sub) {
		s.deny(w, r, sub.ID, "project_impact", r.PathValue("id"), "org admin required")
		return
	}
	id := r.PathValue("id")
	imp, err := s.cfg.Store.ProjectImpact(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		s.writeErr(w, http.StatusNotFound, "not_found", "project not found")
		return
	}
	if err != nil {
		s.internalErr(w, r, "project_impact", err)
		return
	}
	s.writeJSON(w, http.StatusOK, imp)
}

func (s *Server) deleteProject(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	if !s.isOrgAdmin(sub) {
		s.deny(w, r, sub.ID, "delete_project", r.PathValue("id"), "org admin required")
		return
	}
	id := r.PathValue("id")
	if _, gerr := s.cfg.Store.GetProject(r.Context(), id); errors.Is(gerr, store.ErrNotFound) {
		s.writeErr(w, http.StatusNotFound, "not_found", "project not found")
		return
	} else if gerr != nil {
		s.internalErr(w, r, "delete_project", gerr)
		return
	}
	if err := s.cfg.Store.DeleteProject(r.Context(), id); err != nil {
		switch {
		case errors.Is(err, store.ErrProjectBusy):
			s.writeErr(w, http.StatusConflict, "project_busy", "project still has non-terminal runs")
		case errors.Is(err, store.ErrProjectHeld):
			s.writeErr(w, http.StatusConflict, "project_busy", "project still holds active VM allocations")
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
		s.deny(w, r, sub.ID, "list_members", id, "manage_members required")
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
	s.writeJSON(w, http.StatusOK, members)
}

func (s *Server) addMember(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	id := r.PathValue("id")
	if !s.can(r.Context(), sub, id, auth.ActionManageMembers) && !s.isOrgAdmin(sub) {
		s.deny(w, r, sub.ID, "add_member", id, "manage_members required")
		return
	}
	var body struct{ UserID, Role string }
	if !s.readJSON(w, r, &body) {
		return
	}
	if body.UserID == "" {
		s.writeErr(w, http.StatusUnprocessableEntity, "bad_member", "userId is required")
		return
	}
	switch body.Role {
	case "viewer", "runner", "maintainer", "admin":
	default:
		s.writeErr(w, http.StatusUnprocessableEntity, "bad_role", "unknown project role")
		return
	}
	// 项目存在、actor 授权、目标账号有效、最后一名 admin 保护都在 store 事务内复核，
	// 避免「检查通过后成员被并发移除/降级」的 TOCTOU 窗口。
	actor := store.ProjectActor{ProjectID: id, ActorID: sub.ID, OrgAdmin: actorGrantsOrgAdmin(sub)}
	if err := s.cfg.Store.AddMemberChecked(r.Context(), actor, body.UserID, body.Role); err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			s.writeErr(w, http.StatusNotFound, "not_found", "project not found")
		case errors.Is(err, store.ErrForbiddenActor):
			s.auditDenied(r, sub.ID, "add_member", id)
			s.writeErr(w, http.StatusForbidden, "forbidden", "manage_members required")
		case errors.Is(err, store.ErrUnknownUser):
			s.writeErr(w, http.StatusUnprocessableEntity, "unknown_user", "user not found or inactive")
		case errors.Is(err, store.ErrLastAdmin):
			s.writeErr(w, http.StatusConflict, "last_admin", "cannot demote the last project admin; transfer admin first")
		default:
			s.internalErr(w, r, "addMember", err)
		}
		return
	}
	s.audit(r.Context(), sub.ID, "add_member", id, "ok", map[string]any{"userId": body.UserID, "role": body.Role})
	s.writeJSON(w, http.StatusOK, map[string]string{"project": id, "userId": body.UserID, "role": body.Role})
}

func (s *Server) removeMember(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	id := r.PathValue("id")
	if !s.can(r.Context(), sub, id, auth.ActionManageMembers) && !s.isOrgAdmin(sub) {
		s.deny(w, r, sub.ID, "remove_member", id, "manage_members required")
		return
	}
	uid := r.PathValue("uid")
	actor := store.ProjectActor{ProjectID: id, ActorID: sub.ID, OrgAdmin: actorGrantsOrgAdmin(sub)}
	if err := s.cfg.Store.RemoveMemberChecked(r.Context(), actor, uid); err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			s.writeErr(w, http.StatusNotFound, "not_found", "member not found")
		case errors.Is(err, store.ErrForbiddenActor):
			s.auditDenied(r, sub.ID, "remove_member", id)
			s.writeErr(w, http.StatusForbidden, "forbidden", "manage_members required")
		case errors.Is(err, store.ErrLastAdmin):
			s.writeErr(w, http.StatusConflict, "last_admin", "cannot remove the last project admin; transfer admin first")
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
		s.writeErr(w, http.StatusForbidden, "forbidden", "publish_config required")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, (1<<20)+1))
	if err != nil {
		s.writeErr(w, http.StatusBadRequest, "bad_request", "unreadable body")
		return
	}
	if len(raw) > 1<<20 {
		// 超限不能静默截断：截断的 ci.json 会被当成"格式坏了"，客户端修错方向。
		s.writeErr(w, http.StatusRequestEntityTooLarge, "config_too_large", "ci.json exceeds 1 MiB")
		return
	}
	if len(raw) == 0 {
		s.writeErr(w, http.StatusBadRequest, "bad_request", "empty ci.json")
		return
	}
	sha := sha256Hex(raw)
	var probe struct {
		SchemaVersion int `json:"schemaVersion"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		// 解码错误可能带出片段原文（含凭据）：与后续校验失败同口径脱敏。
		s.writeErr(w, http.StatusBadRequest, "config_rejected",
			string(archive.Redact([]byte("invalid ci.json: "+err.Error()))))
		return
	}
	if probe.SchemaVersion != 2 {
		s.writeErr(w, http.StatusBadRequest, "config_rejected",
			fmt.Sprintf("unsupported schemaVersion %d (want 2)", probe.SchemaVersion))
		return
	}
	// 校验器文案会回显 %q 原值（duration/step id/path 等）：这些值可能是被粘进来的
	// token 或口令，回显前统一脱敏。
	writeRejected := func(msg string) {
		s.writeErr(w, http.StatusBadRequest, "config_rejected", string(archive.Redact([]byte(msg))))
	}
	doc, err := ciproj.Parse(raw, "publish")
	if err != nil {
		writeRejected("invalid ci.json: " + err.Error())
		return
	}
	// 项目不存在先报 404（与既有契约一致），再谈 project 是否匹配。
	if _, gerr := s.cfg.Store.GetProject(r.Context(), id); errors.Is(gerr, store.ErrNotFound) {
		s.writeErr(w, http.StatusNotFound, "not_found", "project not found")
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
			s.writeErr(w, http.StatusNotFound, "not_found", "project not found")
		case errors.Is(err, store.ErrForbiddenActor):
			s.auditDenied(r, sub.ID, "publish_config", id)
			s.writeErr(w, http.StatusForbidden, "forbidden", "publish_config required")
		default:
			s.internalErr(w, r, "publishConfig", err)
		}
		return
	}
	s.audit(r.Context(), sub.ID, "publish_config", id, "ok", map[string]any{"sha": sha})
	s.writeJSON(w, http.StatusCreated, map[string]string{"sha": sha})
}

func (s *Server) listConfigs(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	id := r.PathValue("id")
	// 列表本身放宽到 read_run：runner 提交 run 必须带 --config-sha，若只有能发布配置的角色
	// 才读得到，agent 链路就在这一步断掉（只能靠人把 sha 口头传过去）。
	// ci.json **原文**仍是敏感物（env、内网地址、构建命令都在里面），继续要求 publish_config。
	canRead := s.can(r.Context(), sub, id, auth.ActionReadRun)
	canPublish := s.can(r.Context(), sub, id, auth.ActionPublishConfig)
	if !canRead && !canPublish {
		s.auditDenied(r, sub.ID, "list_configs", id)
		s.writeErr(w, http.StatusForbidden, "forbidden", "read_run required")
		return
	}
	// 分页上限：项目可能积累了成百上千份历史配置，每份带 raw 原文。
	limit := 50
	if lstr := r.URL.Query().Get("limit"); lstr != "" {
		n, perr := strconv.Atoi(lstr)
		if perr != nil || n <= 0 || n > 200 {
			s.writeErr(w, http.StatusBadRequest, "invalid_args", "limit must be between 1 and 200")
			return
		}
		limit = n
	}
	cfgs, err := s.cfg.Store.ListCIConfigs(r.Context(), id)
	if err != nil {
		s.internalErr(w, r, "listConfigs", err)
		return
	}
	offset := 0
	if ostr := r.URL.Query().Get("offset"); ostr != "" {
		n, perr := strconv.Atoi(ostr)
		if perr != nil || n < 0 {
			s.writeErr(w, http.StatusBadRequest, "invalid_args", "offset must be a non-negative integer")
			return
		}
		offset = n
	}
	if offset > len(cfgs) {
		cfgs = nil
	} else {
		cfgs = cfgs[offset:]
	}
	if len(cfgs) > limit {
		cfgs = cfgs[:limit]
		w.Header().Set("X-Configs-Truncated", "true")
	}
	out := make([]map[string]any, 0, len(cfgs))
	for _, c := range cfgs {
		row := map[string]any{
			"project": c.Project, "sha": c.SHA, "schemaVersion": c.SchemaVersion,
			"createdAt": c.CreatedAt,
		}
		if canPublish {
			row["raw"] = json.RawMessage(c.Raw)
		}
		out = append(out, row)
	}
	s.writeJSON(w, http.StatusOK, out)
}

// canManageOwnTokens 对应 spec §12.2「管理项目令牌：maintainer 自己的」：
// maintainer 及以上可以看/吊销**自己**名下的 PAT。签发不在其中 —— §25.3 把
// 「项目角色只能 project admin 签发」写成一期的硬约束，这里不放宽。
func (s *Server) canManageOwnTokens(ctx context.Context, sub *auth.Subject, project string) bool {
	pr, ok := s.projectRole(ctx, sub, project)
	return ok && auth.RoleRank(pr) >= auth.RoleRank("maintainer")
}

func (s *Server) createProjectToken(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	id := r.PathValue("id")
	if !s.can(r.Context(), sub, id, auth.ActionManageTokens) {
		s.deny(w, r, sub.ID, "create_token", id, "manage_tokens required")
		return
	}
	if _, gerr := s.cfg.Store.GetProject(r.Context(), id); errors.Is(gerr, store.ErrNotFound) {
		s.writeErr(w, http.StatusNotFound, "not_found", "project not found")
		return
	} else if gerr != nil {
		s.internalErr(w, r, "createProjectToken", gerr)
		return
	}
	// 建令牌是铸凭据：重试（超时后重投）不能留下多枚有效 PAT。
	// 必须带 Idempotency-Key；同一 key 1 小时内重放返回 409（明文令牌只发一次，无法重放）。
	key := r.Header.Get("Idempotency-Key")
	if key == "" || len(key) > maxIdempotencyKeyLen {
		s.writeErr(w, http.StatusUnprocessableEntity, "idempotency_required", "Idempotency-Key header is required")
		return
	}
	var body struct{ Role string }
	if !s.readJSON(w, r, &body) {
		return
	}
	existing, reserved, ierr := s.cfg.Store.ReserveTokenIssue(r.Context(), sub.ID, id, key, "pending")
	if ierr != nil {
		s.internalErr(w, r, "createProjectToken", ierr)
		return
	}
	if !reserved {
		msg := "a token was already issued for this idempotency key; if this request's response was lost, run `pve-ci token list` and revoke the orphan token"
		if existing == "pending" {
			msg = "token issuance for this idempotency key is still in progress"
		}
		s.writeErr(w, http.StatusConflict, "token_already_issued", msg)
		return
	}
	tid, plain, err := s.cfg.Auth.CreateToken(r.Context(), sub, id, body.Role, 90*24*time.Hour)
	if err != nil {
		// 断开时也要回滚占位：pending 留着的话同一 idempotency key 一小时内只能拿到
		// 「仍在进行」，而那枚令牌其实从没发出去。
		_ = s.cfg.Store.AbortTokenIssue(context.WithoutCancel(r.Context()), sub.ID, id, key)
		if errors.Is(err, auth.ErrForbidden) {
			s.deny(w, r, sub.ID, "create_token", id, "token role exceeds issuer role")
			return
		}
		s.internalErr(w, r, "createProjectToken", err)
		return
	}
	if cerr := s.cfg.Store.CompleteTokenIssue(context.WithoutCancel(r.Context()), sub.ID, id, key, tid); cerr != nil {
		// 令牌已铸出但幂等记录没补上：记录错误即可（同一 key 的后续重放会拿到 409），
		// 不回滚凭据——回滚会丢一枚已经发给调用方的 token。
		s.logf("createProjectToken: complete issue record: %v", cerr)
	}
	// 授权事件（谁在项目上铸了凭据）与凭据事件（auth 侧的 token_created）分两条：target
	// 不同（项目 / 令牌），这里带上 tokenId 让两条能对上。写失败不能静默——令牌已经发出去了，
	// 没有这条记录它就只存在于调用方机器上。ctx 用 WithoutCancel：客户端在响应到达前断开时
	// 这条审计仍然要落库。
	if aerr := s.audit(context.WithoutCancel(r.Context()), sub.ID, "create_token", id, "ok",
		map[string]any{"role": body.Role, "tokenId": tid}); aerr != nil {
		s.logf("createProjectToken audit %s/%s: %v", id, tid, aerr)
	}
	s.writeJSON(w, http.StatusOK, map[string]string{"id": tid, "token": plain, "role": body.Role})
}

func (s *Server) listProjectTokens(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	id := r.PathValue("id")
	// spec §12.2：project admin 看项目全部令牌；maintainer 只看自己的。
	ownOnly := false
	if !s.can(r.Context(), sub, id, auth.ActionManageTokens) {
		if !s.canManageOwnTokens(r.Context(), sub, id) {
			s.deny(w, r, sub.ID, "list_tokens", id, "manage_tokens required")
			return
		}
		ownOnly = true
	}
	if _, gerr := s.cfg.Store.GetProject(r.Context(), id); errors.Is(gerr, store.ErrNotFound) {
		s.writeErr(w, http.StatusNotFound, "not_found", "project not found")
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
	if ownOnly {
		mine := make([]store.Token, 0, len(toks))
		for _, t := range toks {
			if t.Subject == sub.ID {
				mine = append(mine, t)
			}
		}
		toks = mine
	}
	s.writeJSON(w, http.StatusOK, tokenViews(toks))
}

// tokenViews 把 store 行转成对外视图：omitempty 对 time.Time 无效（结构体永远「非零」），
// 未吊销的令牌会带着 "revokedAt":"0001-01-01T00:00:00Z" 出门，读的人分不清「没吊销」和
// 「公元 1 年吊销」；不设过期时间的令牌同理。零值一律省略。
func tokenViews(toks []store.Token) []map[string]any {
	out := make([]map[string]any, 0, len(toks))
	for _, t := range toks {
		row := map[string]any{
			"id": t.ID, "projectId": t.ProjectID, "subject": t.Subject,
			"role": t.Role, "createdAt": t.CreatedAt,
		}
		if !t.ExpiresAt.IsZero() {
			row["expiresAt"] = t.ExpiresAt
		}
		if !t.RevokedAt.IsZero() {
			row["revokedAt"] = t.RevokedAt
		}
		if !t.LastUsed.IsZero() {
			row["lastUsed"] = t.LastUsed
		}
		out = append(out, row)
	}
	return out
}

// tokenWriteStatus 把令牌写操作的存储错误映射成 HTTP 码：只有「确实找不到」才是 404。
// 此前一律 404，DB 抖动会被读成「这枚令牌不存在」，运维据此放弃回收孤儿凭据。
func tokenWriteStatus(err error) int {
	if errors.Is(err, store.ErrNotFound) {
		return http.StatusNotFound
	}
	return http.StatusInternalServerError
}

func (s *Server) revokeProjectToken(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	id := r.PathValue("id")
	ownOnly := false
	if !s.can(r.Context(), sub, id, auth.ActionManageTokens) {
		if !s.canManageOwnTokens(r.Context(), sub, id) {
			s.deny(w, r, sub.ID, "revoke_token", id, "manage_tokens required")
			return
		}
		ownOnly = true
	}
	tid := r.PathValue("tid")
	if ownOnly {
		// 只能吊销自己的：别人的令牌在这里与不存在的令牌同口径（404，不确认存在性）。
		toks, err := s.cfg.Store.ListTokens(r.Context(), id)
		if err != nil {
			s.internalErr(w, r, "revokeProjectToken", err)
			return
		}
		found := false
		for _, t := range toks {
			if t.ID == tid && t.Subject == sub.ID {
				found = true
				break
			}
		}
		if !found {
			s.writeErr(w, http.StatusNotFound, "not_found", "token not found")
			return
		}
	}
	if err := s.cfg.Store.RevokeToken(r.Context(), id, tid); err != nil {
		// 只有「确实找不到」才是 404：存储故障报 500，不能把 code 也写成 not_found。
		if errors.Is(err, store.ErrNotFound) {
			s.writeErr(w, http.StatusNotFound, "not_found", "token not found")
		} else {
			s.internalErr(w, r, "revokeProjectToken", err)
		}
		return
	}
	if aerr := s.audit(context.WithoutCancel(r.Context()), sub.ID, "revoke_token", id, "ok",
		map[string]any{"tokenId": tid}); aerr != nil {
		s.logf("revokeProjectToken audit %s/%s: %v", id, tid, aerr)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) adminAddCluster(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	if !s.isOrgAdmin(sub) {
		s.deny(w, r, sub.ID, "add_cluster", "clusters", "org admin required")
		return
	}
	var body struct{ ID, Node string }
	if !s.readJSON(w, r, &body) {
		return
	}
	if !schema.ValidClusterID(body.ID) || !schema.ValidNodeName(body.Node) {
		s.writeErr(w, http.StatusUnprocessableEntity, "bad_cluster", "invalid cluster id or node")
		return
	}
	// UPSERT：同 id 换 node 是「改指向」而不是新建。不记下被替换的节点，事后就无法回答
	// 「c1 是什么时候被挪到另一个节点上的、谁挪的」——这是拓扑级变更（spec §25.4）。
	prev, gerr := s.cfg.Store.GetCluster(r.Context(), body.ID)
	if gerr != nil && !errors.Is(gerr, store.ErrNotFound) {
		s.logf("adminAddCluster lookup %s: %v", body.ID, gerr)
	}
	if err := s.cfg.Store.CreateCluster(r.Context(), body.ID, body.Node); err != nil {
		s.internalErr(w, r, "adminAddCluster", err)
		return
	}
	detail := map[string]any{"node": body.Node}
	if prev != nil && prev.Node != body.Node {
		detail["previousNode"] = prev.Node
		detail["replaced"] = true
	}
	if aerr := s.audit(context.WithoutCancel(r.Context()), sub.ID, "add_cluster", body.ID, "ok", detail); aerr != nil {
		s.logf("adminAddCluster audit %s: %v", body.ID, aerr)
	}
	s.writeJSON(w, http.StatusCreated, store.Cluster{ID: body.ID, Node: body.Node})
}

func (s *Server) adminListTokens(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	if !s.isOrgAdmin(sub) {
		s.deny(w, r, sub.ID, "list_tokens", "tokens", "org admin required")
		return
	}
	toks, err := s.cfg.Store.ListTokens(r.Context(), "")
	if err != nil {
		s.internalErr(w, r, "adminListTokens", err)
		return
	}
	s.writeJSON(w, http.StatusOK, tokenViews(toks))
}

func (s *Server) adminReap(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	if !s.isOrgAdmin(sub) {
		s.deny(w, r, sub.ID, "reap", "host", "org admin required")
		return
	}
	if s.cfg.Worker == nil {
		s.writeErr(w, http.StatusServiceUnavailable, "not_ready", "worker unavailable")
		return
	}
	dry := r.URL.Query().Get("execute") != "true"
	// 破坏性回收一旦开始就要跑完：客户端断开（请求 ctx 取消）不能把销毁停在一半，
	// destroyed 证据与审计也不能丢。回收本身有自己的超时。
	opCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Minute)
	defer cancel()
	acts, err := s.cfg.Worker.Reap(opCtx, dry)
	if err != nil {
		s.internalErrCode(w, r, "adminReap", "reap_failed", err)
		return
	}
	s.audit(opCtx, sub.ID, "reap", "host", "ok", map[string]any{"dryRun": dry, "actions": len(acts)})
	s.writeJSON(w, http.StatusOK, map[string]any{"dryRun": dry, "actions": acts})
}

func (s *Server) capacity(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	// spec §12.2：容量对所有项目角色可见；但 §12.1「跨项目默认不可见」优先 ——
	// 非组织管理员只保留自己能读项目的分配行，别的项目的 run/vmid 不出现在响应里。
	orgAdmin := s.isOrgAdmin(sub)
	clusters, err := s.cfg.Store.ListClusters(r.Context())
	if err != nil {
		s.internalErr(w, r, "capacity", err)
		return
	}
	out := map[string][]store.Allocation{}
	// 队列概览与分配同一道门：org 管理员看全量，其他人只算自己能读 run 的项目
	// （spec §12.1 跨项目默认不可见）。串行 lane 下「排了几条、队首是谁」就是容量本身。
	queue := map[string]any{}
	visible := make([]string, 0, 8)
	if orgAdmin {
		visible = nil // nil = 不限项目
	}
	if !orgAdmin {
		projects, perr := s.cfg.Store.ListProjects(r.Context())
		if perr != nil {
			s.internalErr(w, r, "capacity", perr)
			return
		}
		for _, p := range projects {
			if s.can(r.Context(), sub, p.ID, auth.ActionReadRun) {
				visible = append(visible, p.ID)
			}
		}
	}
	for _, c := range clusters {
		allocs, aerr := s.cfg.Store.Allocations(r.Context(), c.ID)
		if aerr != nil {
			s.internalErr(w, r, "capacity", aerr)
			return
		}
		if orgAdmin {
			out[c.ID] = allocs
		} else {
			vis := make([]store.Allocation, 0, len(allocs))
			for _, a := range allocs {
				run, rerr := s.cfg.Store.GetRun(r.Context(), a.RunID)
				if errors.Is(rerr, store.ErrNotFound) {
					continue // 分配指向已清理的 run：没有可归属的项目，不展示
				}
				if rerr != nil {
					s.internalErr(w, r, "capacity", rerr)
					return
				}
				if s.can(r.Context(), sub, run.Project, auth.ActionReadRun) {
					vis = append(vis, a)
				}
			}
			out[c.ID] = vis
		}
		// 两个视图必须来自同一次读（QueueSnapshot）：分两次读时，两次之间有新提交入队
		// 就会在同一份响应里出现 yourDepth > depth，读者拿 depth−yourDepth 推「别人排了几条」
		// 会算出负数。
		clusterWide, own, oerr := s.cfg.Store.QueueSnapshot(r.Context(), c.ID, visible, s.now())
		if oerr != nil {
			s.internalErr(w, r, "capacity", oerr)
			return
		}
		// 口径：depth / headQueuedForSeconds / scope 一律是**整个集群队列**的事实——串行 lane 下
		// 你的等待确实取决于所有人的 run，给一个「自己项目内的队首」会让人误判「马上轮到我了」。
		// run get 的 queuePosition/queueDepth 用**同一定义**（同一集群队列、同一 eff 口径），
		// 所以两边不会各说一套；但它们是两次独立读，跨调用之间队列一变，数值就可能不同
		// ——别写成「永远对得上」（这是把「同一定义」说成「恒等」的同一类过断）。
		// 同一次响应内部才是结构保证：depth 与 yourDepth/byProject 出自同一次候选集读取。
		// 标识类字段（headRunId/headProject/byProject）只给有权看该项目的人。
		q := map[string]any{
			"depth":                clusterWide.Depth,
			"headQueuedForSeconds": int64(clusterWide.HeadQueuedFor.Seconds()),
			"scope":                "cluster",
		}
		if orgAdmin {
			q["headRunId"] = clusterWide.HeadRunID
			q["headProject"] = clusterWide.HeadProject
		} else if clusterWide.HeadRunID != "" && s.can(r.Context(), sub, clusterWide.HeadProject, auth.ActionReadRun) {
			q["headRunId"] = clusterWide.HeadRunID
			q["headProject"] = clusterWide.HeadProject
		}
		q["yourDepth"] = own.Depth
		byProject := map[string]int{}
		for project, n := range own.ByProject {
			byProject[project] = n
		}
		q["byProject"] = byProject
		queue[c.ID] = q
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"allocations": out, "queue": queue})
}

func (s *Server) listAudit(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	// 项目管理员可以看本项目的审计（项目/配置/成员 + 项目内 run 的动作）；
	// 全局视图仍是组织管理员专属，项目级 PAT 也不能看全局。
	if project := r.URL.Query().Get("project"); project != "" {
		if !s.can(r.Context(), sub, project, auth.ActionReadAudit) {
			s.deny(w, r, sub.ID, "list_audit", project, "read_audit role required")
			return
		}
		rows, err := s.cfg.Store.ListAuditForProject(r.Context(), project, 200)
		if err != nil {
			s.internalErr(w, r, "listAudit", err)
			return
		}
		for i := range rows {
			rows[i].DetailJSON = string(archive.Redact([]byte(rows[i].DetailJSON)))
		}
		s.writeJSON(w, http.StatusOK, rows)
		return
	}
	if effectiveOrgRole(sub) != "admin" || sub.TokenProject != "" {
		s.deny(w, r, sub.ID, "list_audit", "audit", "org admin required")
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
	s.writeJSON(w, http.StatusOK, rows)
}
