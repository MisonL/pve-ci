package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/MisonL/pve-ci/internal/faults"
)

// User is a local account row.
type User struct {
	ID, Name, PasswordHash, OrgRole, Status string
	CreatedAt                               time.Time
}

// Session is a cookie session row.
type Session struct {
	ID, UserID, TokenHash, CSRFHash string
	CreatedAt, LastSeen, ExpiresAt  time.Time
	UA, IP                          string
}

// Token is a personal access token row. SecretHash 永不进 JSON 响应。
type Token struct {
	ID         string    `json:"id"`
	ProjectID  string    `json:"projectId"`
	Subject    string    `json:"subject"`
	Role       string    `json:"role"`
	SecretHash string    `json:"-"`
	CreatedAt  time.Time `json:"createdAt"`
	ExpiresAt  time.Time `json:"expiresAt"`
	RevokedAt  time.Time `json:"revokedAt,omitempty"`
	// LastUsed 是这枚 PAT 最近一次通过认证的时间（节流写入，见 TouchToken）。
	// 0/零值表示从未使用过——对外视图里零值省略，不外发 0001-01-01。
	LastUsed time.Time `json:"lastUsed,omitempty"`
}

func (s *Store) CreateUserRow(ctx context.Context, id, name, passwordHash, orgRole string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO users(id, name, password_hash, org_role, status, created_at) VALUES(?,?,?,?, 'active', ?)`,
		id, name, passwordHash, orgRole, s.now().UnixNano())
	if err != nil && isUniqueErr(err) {
		return ErrDuplicateUser
	}
	return err
}

func scanUser(row interface{ Scan(...any) error }) (*User, error) {
	var u User
	var at int64
	err := row.Scan(&u.ID, &u.Name, &u.PasswordHash, &u.OrgRole, &u.Status, &at)
	if err != nil {
		return nil, err
	}
	u.CreatedAt = dbToTime(at)
	return &u, nil
}

// ListUsers 返回全部本地账号，按名字排序。查询里不选 password_hash：账号列表会进
// HTTP 响应与 CLI 输出，哈希一旦进了结构体，离泄漏只差一次序列化。
func (s *Store) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, name, org_role, status, created_at FROM users ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		var u User
		var at int64
		if err := rows.Scan(&u.ID, &u.Name, &u.OrgRole, &u.Status, &at); err != nil {
			return nil, err
		}
		u.CreatedAt = dbToTime(at)
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *Store) GetUserByName(ctx context.Context, name string) (*User, error) {
	if faults.Enabled("user_lookup_notfound") {
		return nil, ErrNotFound
	}
	u, err := scanUser(s.db.QueryRowContext(ctx,
		`SELECT id, name, password_hash, org_role, status, created_at FROM users WHERE name=?`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return u, err
}

func (s *Store) GetUserByID(ctx context.Context, id string) (*User, error) {
	u, err := scanUser(s.db.QueryRowContext(ctx,
		`SELECT id, name, password_hash, org_role, status, created_at FROM users WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return u, err
}

// SetUserOrgRole 修改用户组织角色（授权判定每次按当前角色重算）。
func (s *Store) SetUserOrgRole(ctx context.Context, id, orgRole string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE users SET org_role=? WHERE id=?`, orgRole, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) SetUserStatus(ctx context.Context, id, status string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE users SET status=? WHERE id=?`, status, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) UpdatePasswordHash(ctx context.Context, id, hash string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE users SET password_hash=? WHERE id=?`, hash, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) InsertSession(ctx context.Context, v Session) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO sessions(id, user_id, token_hash, csrf_hash, created_at, last_seen, expires_at, ua, ip)
		 VALUES(?,?,?,?,?,?,?,?,?)`,
		v.ID, v.UserID, v.TokenHash, v.CSRFHash, s.timeToDB(v.CreatedAt), s.timeToDB(v.LastSeen),
		s.timeToDB(v.ExpiresAt), v.UA, v.IP)
	return err
}

func (s *Store) SessionByHash(ctx context.Context, hash string) (*Session, error) {
	var v Session
	var created, last, exp int64
	err := s.db.QueryRowContext(ctx,
		`SELECT id, user_id, token_hash, csrf_hash, created_at, last_seen, expires_at, ua, ip
		 FROM sessions WHERE token_hash=?`, hash).
		Scan(&v.ID, &v.UserID, &v.TokenHash, &v.CSRFHash, &created, &last, &exp, &v.UA, &v.IP)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	v.CreatedAt, v.LastSeen, v.ExpiresAt = dbToTime(created), dbToTime(last), dbToTime(exp)
	return &v, nil
}

func (s *Store) TouchSession(ctx context.Context, id string, lastSeen time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET last_seen=? WHERE id=?`, s.timeToDB(lastSeen), id)
	return err
}

func (s *Store) DeleteSessionByHash(ctx context.Context, hash string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash=?`, hash)
	return err
}

func (s *Store) DeleteUserSessions(ctx context.Context, userID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE user_id=?`, userID)
	return err
}

// TouchTokenInterval 是 last_used 的最小推进间隔。认证是热路径：一发一行 UPDATE 会把
// SQLite 变成串行瓶颈，而「多久没用」的判断精度到分钟就够了。
const TouchTokenInterval = 60 * time.Second

// TouchToken 记录令牌被使用的时间，节流放在 SQL 里（只有超过间隔才写），因此既不需要
// 读改写，也不怕并发重复推进。窗口内被跳过不算错误。
func (s *Store) TouchToken(ctx context.Context, id string, at time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE tokens SET last_used=? WHERE id=? AND last_used <= ?`,
		s.timeToDB(at), id, s.timeToDB(at.Add(-TouchTokenInterval)))
	return err
}

func (s *Store) InsertToken(ctx context.Context, v Token) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO tokens(id, project_id, subject, role, secret_hash, created_at, expires_at, revoked_at)
		 VALUES(?,?,?,?,?,?,?,0)`,
		v.ID, v.ProjectID, v.Subject, v.Role, v.SecretHash, s.timeToDB(v.CreatedAt), s.timeToDB(v.ExpiresAt))
	return err
}

// InsertTokenAudited 在同一事务里插令牌与审计行：审计写失败不会留下孤儿令牌。
func (s *Store) InsertTokenAudited(ctx context.Context, v Token, actor, action, target string) error {
	if faults.Enabled("audit_fail") {
		return errors.New("store: injected audit write failure")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO tokens(id, project_id, subject, role, secret_hash, created_at, expires_at, revoked_at)
		 VALUES(?,?,?,?,?,?,?,0)`,
		v.ID, v.ProjectID, v.Subject, v.Role, v.SecretHash, s.timeToDB(v.CreatedAt), s.timeToDB(v.ExpiresAt)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO audit_log(at, actor, action, target, result, detail_json) VALUES(?,?,?,?,?,?)`,
		s.now().UnixNano(), boundAuditField(actor, MaxAuditFieldLen), action,
		boundAuditField(target, MaxAuditFieldLen), "ok", "{}"); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) TokenByHash(ctx context.Context, hash string) (*Token, error) {
	var v Token
	var created, exp, rev, used int64
	err := s.db.QueryRowContext(ctx,
		`SELECT id, project_id, subject, role, secret_hash, created_at, expires_at, revoked_at, last_used
		 FROM tokens WHERE secret_hash=?`, hash).
		Scan(&v.ID, &v.ProjectID, &v.Subject, &v.Role, &v.SecretHash, &created, &exp, &rev, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	v.CreatedAt, v.ExpiresAt, v.RevokedAt = dbToTime(created), dbToTime(exp), dbToTime(rev)
	v.LastUsed = dbToTime(used)
	return &v, nil
}

// RevokeToken 撤销指定项目下的 token；项目不匹配即 ErrNotFound，不能跨项目撤销。
func (s *Store) RevokeToken(ctx context.Context, projectID, id string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE tokens SET revoked_at=? WHERE id=? AND project_id=? AND revoked_at=0`,
		s.now().UnixNano(), id, projectID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return nil
	}
	// 影响 0 行有两种意思：这枚令牌不存在，或者已经吊销过。后者是幂等重跑
	// （对齐 spec §20.1「取消终态：200 no-op」），报 404 会让清理脚本把重跑当失败。
	var exists int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM tokens WHERE id=? AND project_id=?`, id, projectID).Scan(&exists); err != nil {
		return err
	}
	if exists == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) RevokeTokensForSubject(ctx context.Context, subject string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE tokens SET revoked_at=? WHERE subject=? AND revoked_at=0`, s.now().UnixNano(), subject)
	return err
}

func (s *Store) ListTokens(ctx context.Context, projectID string) ([]Token, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, project_id, subject, role, secret_hash, created_at, expires_at, revoked_at, last_used
		 FROM tokens WHERE (?='' OR project_id=?) ORDER BY created_at DESC`, projectID, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Token
	for rows.Next() {
		var v Token
		var created, exp, rev, used int64
		if err := rows.Scan(&v.ID, &v.ProjectID, &v.Subject, &v.Role, &v.SecretHash, &created, &exp, &rev, &used); err != nil {
			return nil, err
		}
		v.CreatedAt, v.ExpiresAt, v.RevokedAt = dbToTime(created), dbToTime(exp), dbToTime(rev)
		v.LastUsed = dbToTime(used)
		out = append(out, v)
	}
	return out, rows.Err()
}

// DisableUserTx 在同一事务里停用账号、删会话、吊销 PAT：中途失败不会让旧凭据复活。
func (s *Store) DisableUserTx(ctx context.Context, id string, at time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `UPDATE users SET status='disabled' WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id=?`, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tokens SET revoked_at=? WHERE subject=? AND revoked_at=0`, at.UnixNano(), id); err != nil {
		return err
	}
	return tx.Commit()
}

// ChangePasswordTx 在同一事务里改口令、删会话、吊销 PAT。
func (s *Store) ChangePasswordTx(ctx context.Context, id, hash string, at time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `UPDATE users SET password_hash=? WHERE id=?`, hash, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id=?`, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tokens SET revoked_at=? WHERE subject=? AND revoked_at=0`, at.UnixNano(), id); err != nil {
		return err
	}
	return tx.Commit()
}
