// 受保护写操作的事务内授权复核。
//
// 只在 HTTP 层判权、再到 store 盲写，会留下 TOCTOU 窗口：请求通过检查后成员被并发移除、
// 项目被删除重建、账号被停用，旧授权仍会落库。这里把「项目存在 + actor 仍够格 + 目标账号有效 +
// 最后一名 admin 保护」和实际写入放进同一个 IMMEDIATE 事务（见 Open 的 _txlock=immediate），
// 让判定与写入之间没有可插进去的并发写。
package store

import (
	"context"
	"database/sql"
	"errors"
)

// ProjectActor 描述一次受保护写入的授权主体。
type ProjectActor struct {
	ProjectID string
	ActorID   string
	// OrgAdmin：组织管理员，可跨项目操作，但仍要求项目存在、账号 active。
	OrgAdmin bool
}

var (
	// ErrForbiddenActor：事务内复核时授权已不成立（被移除/降权/停用）。
	ErrForbiddenActor = errors.New("store: actor not permitted")
	// ErrUnknownUser：目标账号不存在或已停用。
	ErrUnknownUser = errors.New("store: unknown or inactive user")
	// ErrLastAdmin：项目最后一名在职 admin 不能被降级或移除（spec §12.4）。
	ErrLastAdmin = errors.New("store: last project admin")
	// ErrBadRole：不是本项目合法的角色名。
	ErrBadRole = errors.New("store: invalid project role")
)

// roleRanks 与 auth.RoleRank 同源（auth 依赖 store，不能在 store 里反向 import）。
var roleRanks = map[string]int{"viewer": 1, "runner": 2, "maintainer": 3, "admin": 4}

func roleAtLeast(role, min string) bool {
	r, ok := roleRanks[role]
	m, ok2 := roleRanks[min]
	return ok && ok2 && r >= m
}

// checkActorTx：项目存在 + actor 账号 active +（非 org admin 时）项目角色 >= minRole。
func checkActorTx(ctx context.Context, tx *sql.Tx, a ProjectActor, minRole string) error {
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM projects WHERE id=?`, a.ProjectID).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	var status, orgRole string
	err := tx.QueryRowContext(ctx, `SELECT status, org_role FROM users WHERE id=?`, a.ActorID).Scan(&status, &orgRole)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrForbiddenActor
	}
	if err != nil {
		return err
	}
	if status != "active" {
		return ErrForbiddenActor
	}
	if a.OrgAdmin {
		// 组织管理员身份也必须在事务里仍然成立（并发降级/停用能立刻收回）。
		if orgRole != "admin" {
			return ErrForbiddenActor
		}
		return nil
	}
	var role string
	err = tx.QueryRowContext(ctx,
		`SELECT role FROM project_members WHERE project_id=? AND user_id=?`, a.ProjectID, a.ActorID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrForbiddenActor
	}
	if err != nil {
		return err
	}
	if !roleAtLeast(role, minRole) {
		return ErrForbiddenActor
	}
	return nil
}

// CheckProjectActor 单独复核授权（供上传流等"先判权再写盘"的调用方使用）。
func (s *Store) CheckProjectActor(ctx context.Context, a ProjectActor, minRole string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	return checkActorTx(ctx, tx, a, minRole)
}

// countActiveOtherAdmins 数项目里除 exclude 之外仍在职（账号 active）的 admin 成员。
func countActiveOtherAdmins(ctx context.Context, tx *sql.Tx, projectID, exclude string) (int, error) {
	var n int
	err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM project_members m JOIN users u ON u.id = m.user_id
		 WHERE m.project_id=? AND m.role='admin' AND m.user_id<>? AND u.status='active'`,
		projectID, exclude).Scan(&n)
	return n, err
}

// AddMemberChecked 在同一事务内复核 actor 授权（admin）、目标账号有效、最后一名 admin 保护，
// 然后写入成员（新增或改角色）。
func (s *Store) AddMemberChecked(ctx context.Context, a ProjectActor, userID, role string) error {
	if _, ok := roleRanks[role]; !ok {
		return ErrBadRole
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := checkActorTx(ctx, tx, a, "admin"); err != nil {
		return err
	}
	var n int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM users WHERE id=? AND status='active'`, userID).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return ErrUnknownUser
	}
	if !a.OrgAdmin {
		var cur string
		err := tx.QueryRowContext(ctx,
			`SELECT role FROM project_members WHERE project_id=? AND user_id=?`, a.ProjectID, userID).Scan(&cur)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if cur == "admin" && role != "admin" {
			others, cerr := countActiveOtherAdmins(ctx, tx, a.ProjectID, userID)
			if cerr != nil {
				return cerr
			}
			if others == 0 {
				return ErrLastAdmin
			}
		}
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO project_members(project_id, user_id, role) VALUES(?,?,?)
		 ON CONFLICT(project_id, user_id) DO UPDATE SET role=excluded.role`,
		a.ProjectID, userID, role); err != nil {
		return err
	}
	return tx.Commit()
}

// RemoveMemberChecked 在同一事务内复核授权与最后一名 admin 保护；成员不存在返回 ErrNotFound。
func (s *Store) RemoveMemberChecked(ctx context.Context, a ProjectActor, userID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := checkActorTx(ctx, tx, a, "admin"); err != nil {
		return err
	}
	var cur string
	err = tx.QueryRowContext(ctx,
		`SELECT role FROM project_members WHERE project_id=? AND user_id=?`, a.ProjectID, userID).Scan(&cur)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if cur == "admin" && !a.OrgAdmin {
		others, cerr := countActiveOtherAdmins(ctx, tx, a.ProjectID, userID)
		if cerr != nil {
			return cerr
		}
		if others == 0 {
			return ErrLastAdmin
		}
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM project_members WHERE project_id=? AND user_id=?`, a.ProjectID, userID); err != nil {
		return err
	}
	return tx.Commit()
}

// PutCIConfigChecked 复核 actor 具备 maintainer 及以上后写入 ci.json。
func (s *Store) PutCIConfigChecked(ctx context.Context, a ProjectActor, sha, schemaVersion string, raw []byte) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := checkActorTx(ctx, tx, a, "maintainer"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO ci_configs(project, sha, schema_version, raw, created_at) VALUES(?,?,?,?,?)
		 ON CONFLICT(project, sha) DO NOTHING`,
		a.ProjectID, sha, schemaVersion, raw, s.now().UnixNano()); err != nil {
		return err
	}
	return tx.Commit()
}

// PutSnapshotChecked 复核 actor 具备 runner 及以上后登记源码快照。
func (s *Store) PutSnapshotChecked(ctx context.Context, p SnapshotRow, a ProjectActor) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := checkActorTx(ctx, tx, a, "runner"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		// 同内容重传刷新 created_at（fresh 判据按登记时间算）。
		`INSERT INTO source_snapshots(project, tar_sha, content_sha, actor, size, created_at)
		 VALUES(?,?,?,?,?,?) ON CONFLICT(project, tar_sha) DO UPDATE SET created_at=excluded.created_at`,
		p.Project, p.TarSHA, p.ContentSHA, p.Actor, p.Size,
		s.timeToDB(s.snapshotCreatedAt(p.CreatedAt))); err != nil {
		return err
	}
	return tx.Commit()
}
