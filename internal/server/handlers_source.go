// 源码快照上传：tar 流 + 上限 256MiB，落盘前由 source.Store 校验并扫密钥。
package server

import (
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/MisonL/pve-ci/internal/auth"
	"github.com/MisonL/pve-ci/internal/schema"
	"github.com/MisonL/pve-ci/internal/source"
	"github.com/MisonL/pve-ci/internal/store"
)

// tarContentType 是快照上传与源码包下载共用的媒体类型（spec §25.1）：
// 判定与写头用同一个常量，改一边不会让另一边悄悄失配。
const tarContentType = "application/x-tar"

// isTarContentType 判定 Content-Type 是否是 application/x-tar（可带参数）。
// 缺失或解析失败都算不合格：spec §25.1 的上传契约只认这一个类型。
func isTarContentType(raw string) bool {
	mt, _, err := mime.ParseMediaType(strings.TrimSpace(raw))
	return err == nil && mt == tarContentType
}

// limits 给客户端一个认证后可读的上限视图。CLI 需要在大文件上传前知道服务端会拒到
// 什么程度：超限的流式上传被服务端中途断开时，客户端只会看到一个网络错误，看不出原因。
func (s *Server) limits(w http.ResponseWriter, r *http.Request) {
	s.writeJSON(w, http.StatusOK, map[string]any{"sourceBytes": s.cfg.MaxSourceBytes})
}

func (s *Server) uploadSnapshot(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	project := r.Header.Get("X-Project")
	if !schema.ValidProjectSlug(project) {
		s.writeErr(w, http.StatusBadRequest, "bad_project", "X-Project header required")
		return
	}
	if !s.can(r.Context(), sub, project, auth.ActionSubmitRun) {
		s.auditDenied(r, sub.ID, "snapshot_upload", project)
		s.writeErr(w, http.StatusForbidden, "forbidden", "submit_run role required")
		return
	}
	if _, gerr := s.cfg.Store.GetProject(r.Context(), project); errors.Is(gerr, store.ErrNotFound) {
		s.writeErr(w, http.StatusNotFound, "not_found", "project not found")
		return
	} else if gerr != nil {
		s.internalErr(w, r, "uploadSnapshot", gerr)
		return
	}
	if s.cfg.Source == nil {
		s.writeErr(w, http.StatusServiceUnavailable, "not_ready", "snapshot store unavailable")
		return
	}
	// spec §25.1：只接受 application/x-tar。带错类型的请求不是「快照太大」也不是「快照坏了」，
	// 回 415 让客户端换 Content-Type，而不是去截文件。
	if !isTarContentType(r.Header.Get("Content-Type")) {
		s.writeErr(w, http.StatusUnsupportedMediaType, "unsupported_media_type",
			"Content-Type must be application/x-tar")
		return
	}
	limit := s.cfg.MaxSourceBytes
	if r.ContentLength > limit {
		s.writeErr(w, http.StatusRequestEntityTooLarge, "snapshot_too_large",
			fmt.Sprintf("snapshot exceeds %d bytes", limit))
		return
	}
	actor := store.ProjectActor{ProjectID: project, ActorID: sub.ID, OrgAdmin: actorGrantsOrgAdmin(sub)}
	row, err := s.cfg.Source.SaveAuthorized(r.Context(), actor, http.MaxBytesReader(w, r.Body, limit), limit)
	switch {
	case errors.Is(err, source.ErrBodyTooLarge):
		// 请求体超过 MaxSourceBytes：客户端能把文件改小或换传输方式，重试同一个包没有意义。
		s.audit(r.Context(), sub.ID, "snapshot_upload", project, "denied", map[string]any{"reason": "too_large"})
		s.writeErr(w, http.StatusRequestEntityTooLarge, "snapshot_too_large", "snapshot exceeds limits")
		return
	case errors.Is(err, source.ErrArchiveTooLarge):
		// tar 结构超限（单条目/总量/条目数）：是坏包，不是大上传 —— spec §25.1 的 400 archive_too_large。
		s.audit(r.Context(), sub.ID, "snapshot_upload", project, "denied", map[string]any{"reason": "archive_too_large"})
		s.writeErr(w, http.StatusBadRequest, "archive_too_large", "snapshot exceeds structural limits")
		return
	case isMaxBytesError(err):
		// 无 Content-Length 的分块上传超限：MaxBytesReader 的错误此前落到通用分支，
		// 回了 400 invalid_snapshot，客户端按「快照坏了」重试同一个必然超限的文件。
		s.audit(r.Context(), sub.ID, "snapshot_upload", project, "denied", map[string]any{"reason": "too_large"})
		s.writeErr(w, http.StatusRequestEntityTooLarge, "snapshot_too_large", "snapshot exceeds limits")
		return
	case errors.Is(err, source.ErrPathEscape):
		s.audit(r.Context(), sub.ID, "snapshot_upload", project, "denied", map[string]any{"reason": "path_escape"})
		s.writeErr(w, http.StatusBadRequest, "path_escape", err.Error())
		return
	case errors.Is(err, source.ErrUnsupportedEntry):
		// 与 path_escape 同口径留痕：换一种坏名字不该绕开拒绝类审计（spec §25.4）。
		// 详情只记原因，不记条目名 —— 那是上传方控制的原文。
		s.audit(r.Context(), sub.ID, "snapshot_upload", project, "denied", map[string]any{"reason": "unsupported_entry"})
		s.writeErr(w, http.StatusBadRequest, "unsupported_entry", err.Error())
		return
	case errors.Is(err, source.ErrSecretDetected):
		// spec §1291：命中固定模式密钥返回 400 secret_detected（审计已由 source.Save 写入）。
		s.writeErr(w, http.StatusBadRequest, "secret_detected", "snapshot contains secrets")
		return
	case errors.Is(err, source.ErrScanBudgetExceeded):
		// 密钥扫描超出估算 CPU 预算：失败关闭（快照不落盘、不登记），且不能报
		// invalid_snapshot——那会让客户端以为归档坏了，原样重试同一个必然超限的文件。
		s.audit(r.Context(), sub.ID, "snapshot_upload", project, "denied", map[string]any{"reason": "scan_budget"})
		s.writeErr(w, http.StatusRequestEntityTooLarge, "snapshot_scan_budget_exceeded",
			"snapshot exceeds the secret-scan work budget")
		return
	case errors.Is(err, store.ErrNotFound):
		s.writeErr(w, http.StatusNotFound, "not_found", "project not found")
		return
	case errors.Is(err, store.ErrForbiddenActor):
		s.auditDenied(r, sub.ID, "snapshot_upload", project)
		s.writeErr(w, http.StatusForbidden, "forbidden", "submit_run role required")
		return
	case err != nil:
		// 只有归档读取本身的意外截断/损坏属于 400（tar 头损坏在 Validate 里归入
		// ErrUnsupportedEntry；这里兜住正文截断的 io.ErrUnexpectedEOF）。
		// 其余（context 取消、磁盘满、SQLite 故障、commit 锁失败）是服务端故障，
		// 必须 500，否则客户端会把服务端故障当成坏归档去原样重试。
		if errors.Is(err, io.ErrUnexpectedEOF) {
			s.writeErr(w, http.StatusBadRequest, "invalid_snapshot", "invalid snapshot archive")
			return
		}
		s.internalErr(w, r, "uploadSnapshot", err)
		return
	}
	s.audit(r.Context(), sub.ID, "snapshot_upload", project, "ok", map[string]any{"tarSha": row.TarSHA})
	s.writeJSON(w, http.StatusCreated, map[string]any{
		"project": row.Project, "tarSha": row.TarSHA, "contentSha": row.ContentSHA, "size": row.Size,
	})
}

// isMaxBytesError 识别 http.MaxBytesReader 的超限错误（分块上传拿不到 Content-Length 时，
// 只有读流才知道超没超）。
func isMaxBytesError(err error) bool {
	var mbe *http.MaxBytesError
	return errors.As(err, &mbe)
}
