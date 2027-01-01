package store

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/MisonL/pve-ci/internal/archive"
	"github.com/MisonL/pve-ci/internal/faults"
	"github.com/MisonL/pve-ci/internal/verdict"
)

//go:embed schema.sql migration_v2.sql migration_v4.sql migration_v5.sql
var schemaFS embed.FS

var (
	ErrNotFound            = errors.New("store: not found")
	ErrDuplicateRun        = errors.New("store: duplicate run")
	ErrIdempotencyConflict = errors.New("store: idempotency conflict")
	ErrStateConflict       = errors.New("store: state conflict")
	ErrNoSlot              = errors.New("store: no queued run")
	ErrLeaseBusy           = errors.New("store: lease busy")
	ErrNoVMID              = errors.New("store: no free vmid")
	ErrNotMember           = errors.New("store: not a project member")
	ErrDuplicateEvent      = errors.New("store: duplicate event")
	// ErrDuplicateUser：账号名或 id 撞唯一索引——是输入冲突，不是存储故障。
	ErrDuplicateUser = errors.New("store: duplicate user")
)

// isUniqueErr 按 sqlite 错误码判定唯一约束冲突（唯一索引或主键），不匹配错误文本：
// 子串匹配会把碰巧含 "UNIQUE" 的其他错误误判成重复。
func isUniqueErr(err error) bool {
	var se *sqlite.Error
	if !errors.As(err, &se) {
		return false
	}
	switch se.Code() {
	case sqlite3.SQLITE_CONSTRAINT_UNIQUE, sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY:
		return true
	}
	return false
}

// Store is the SQLite-backed state database.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

// Options configures a Store.
type Options struct {
	Now func() time.Time
}

// Event is one run event.
type Event struct {
	RunID string
	Epoch int
	Seq   int64
	Type  string
	At    time.Time
	Data  []byte
}

// Run is a logical run row.
type Run struct {
	ID                string
	Project           string
	Actor             string
	State             string
	Cluster           string
	AttachedTo        string
	Priority          int
	EffectivePriority int
	PreKey            string
	FullKey           string
	EnvFingerprint    string
	BuildEnv          string
	TarSHA            string
	ContentSHA        string
	ConfigSHA         string
	FlagsJSON         string
	IdempotencyKey    string
	RequestHash       string
	CancelRequested   bool
	CreatedAt         time.Time
	StartedAt         time.Time
	FinishedAt        time.Time
	Deadline          time.Time
	Epoch             int
	VerdictJSON       []byte
}

// CreateRunParams carries submit-time fields only.
type CreateRunParams struct {
	ID, Project, Actor, Cluster, PreKey, TarSHA, ContentSHA, ConfigSHA,
	FlagsJSON, IdempotencyKey, RequestHash string
	Priority int
	Deadline time.Time
	// Auth 非空时在同一事务里复核提交者仍是项目 runner+（HTTP 提交路径必须给；
	// 内部/测试路径传 nil 保持原语义）。
	Auth *ProjectActor
}

type Project struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type Member struct {
	ProjectID string `json:"projectId"`
	UserID    string `json:"userId"`
	Role      string `json:"role"`
}

type Cluster struct {
	ID   string `json:"id"`
	Node string `json:"node"`
}

type AuditRow struct {
	At         time.Time `json:"at"`
	Actor      string    `json:"actor"`
	Action     string    `json:"action"`
	Target     string    `json:"target"`
	Result     string    `json:"result"`
	DetailJSON string    `json:"detailJson,omitempty"`
}

type SnapshotRow struct {
	Project    string    `json:"project"`
	TarSHA     string    `json:"tarSha"`
	ContentSHA string    `json:"contentSha"`
	Actor      string    `json:"actor"`
	Size       int64     `json:"size"`
	CreatedAt  time.Time `json:"createdAt"`
}

type CIConfigRow struct {
	Project       string    `json:"project"`
	SHA           string    `json:"sha"`
	SchemaVersion string    `json:"schemaVersion"`
	Raw           []byte    `json:"-"`
	CreatedAt     time.Time `json:"createdAt"`
}

type Lease struct {
	Kind       string    `json:"kind"`
	Resource   string    `json:"resource"`
	InstanceID string    `json:"instanceId"`
	Epoch      int       `json:"epoch"`
	ExpiresAt  time.Time `json:"expiresAt"`
}

type Allocation struct {
	Cluster string `json:"cluster"`
	VMID    int    `json:"vmid"`
	RunID   string `json:"runId"`
	State   string `json:"state"`
}

// Open opens (creating if needed) the state database at path.
func Open(path string, opts Options) (*Store, error) {
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("store: mkdir %s: %w", dir, err)
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("store: create %s: %w", path, err)
	}
	_ = f.Close()
	dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open: %w", err)
	}
	db.SetMaxOpenConns(4)
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &Store{db: db, now: now}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// migration 是一条版本化 schema 迁移：把库从 version-1 升到 version。
// 每条只执行一次（进度记在库里的 schema_version 表），效果与版本号在同一事务提交。
type migration struct {
	version int
	apply   func(ctx context.Context, tx *sql.Tx) error
}

func sqlMigration(version int, file string) migration {
	return migration{version: version, apply: func(ctx context.Context, tx *sql.Tx) error {
		raw, err := schemaFS.ReadFile(file)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, string(raw))
		return err
	}}
}

// SchemaTargetVersion 是本二进制认识的最新 schema 版本。
// 加 schema 变更的做法：在 schemaMigrations 末尾追加一条（版本 = 上一条 + 1），
// 并把这里 +1；已发布的迁移文件不再改动（v1 = schema.sql 基线，v2 = 热路径索引）。
const SchemaTargetVersion = 6

var schemaMigrations = []migration{
	sqlMigration(1, "schema.sql"),
	sqlMigration(2, "migration_v2.sql"),
	{version: 3, apply: backfillLegacySnapshotCreatedAt},
	sqlMigration(4, "migration_v4.sql"),
	sqlMigration(5, "migration_v5.sql"),
	{version: 6, apply: addTokenLastUsed},
}

// addTokenLastUsed 给 tokens 补 last_used（spec §25.3：回收孤儿凭据要靠它区分「仍在用」
// 与「半年没用」）。SQLite 没有 ADD COLUMN IF NOT EXISTS，而 Migrate 的契约是幂等
// （版本号被重置或半截迁移重跑时必须能再走一遍），所以先查表结构再决定是否 ALTER。
func addTokenLastUsed(ctx context.Context, tx *sql.Tx) error {
	var n int
	if err := tx.QueryRowContext(ctx,
		`SELECT count(*) FROM pragma_table_info('tokens') WHERE name='last_used'`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `ALTER TABLE tokens ADD COLUMN last_used INTEGER NOT NULL DEFAULT 0`)
	return err
}

// backfillLegacySnapshotCreatedAt：旧版本 PutSnapshot 不填 created_at，存量登记行落成 0，
// 「登记还新鲜」的保留窗口对它们永远不成立。以最早引用该 tar_sha 的 run 的创建时间回填——
// 它不早于真实登记时刻，方向是延长保留窗口（宁可多留，不提前回收）；没有任何 run 引用的
// 登记行保持 0（无事实可依，不编造）。
func backfillLegacySnapshotCreatedAt(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE source_snapshots
		   SET created_at = COALESCE((
		       SELECT MIN(r.created_at) FROM runs r
		        WHERE r.tar_sha = source_snapshots.tar_sha AND r.created_at > 0), created_at)
		 WHERE created_at = 0`)
	return err
}

// Migrate 把库升到本二进制的最新 schema 版本（幂等）。
// schema_version 记录已应用到的版本；每次只执行版本号更大的迁移，每条迁移与版本号
// 在同一事务里提交（失败整条回滚，不留半截结构）。库版本比本二进制新时拒绝
// （fail closed：旧二进制不得在更新的库上继续跑）。
func (s *Store) Migrate(ctx context.Context) error {
	cur, err := s.SchemaVersion(ctx)
	if err != nil {
		return err
	}
	if cur > SchemaTargetVersion {
		return fmt.Errorf("store: database schema version %d is newer than this binary supports (%d)", cur, SchemaTargetVersion)
	}
	for _, m := range schemaMigrations {
		if m.version <= cur {
			continue
		}
		if err := s.applyMigration(ctx, m); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) applyMigration(ctx context.Context, m migration) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := m.apply(ctx, tx); err != nil {
		return fmt.Errorf("store: migrate to schema v%d: %w", m.version, err)
	}
	// schema_version 只保留一行（当前版本）；DELETE+INSERT 兼容旧库可能留下的多行。
	if _, err := tx.ExecContext(ctx, `DELETE FROM schema_version`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO schema_version(version) VALUES(?)`, m.version); err != nil {
		return err
	}
	return tx.Commit()
}

// SchemaVersion 返回当前库的 schema 版本（0 表示尚未 migrate）。
func (s *Store) SchemaVersion(ctx context.Context) (int, error) {
	var n sql.NullInt64
	err := s.db.QueryRowContext(ctx, "SELECT max(version) FROM schema_version").Scan(&n)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return 0, nil
		}
		return 0, err
	}
	if !n.Valid {
		return 0, nil
	}
	return int(n.Int64), nil
}

func (s *Store) timeToDB(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

func dbToTime(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return time.Unix(0, v).UTC()
}

const runCols = `id, project, actor, state, cluster, attached_to, priority, pre_key, full_key,
	env_fingerprint, build_env, tar_sha, content_sha, config_sha, flags_json,
	idempotency_key, request_hash, cancel_requested, created_at, started_at, finished_at, deadline, epoch, verdict_json`

func scanRun(row interface{ Scan(...any) error }) (*Run, error) {
	var r Run
	var created, started, finished, deadline int64
	var cancel int
	err := row.Scan(&r.ID, &r.Project, &r.Actor, &r.State, &r.Cluster, &r.AttachedTo, &r.Priority,
		&r.PreKey, &r.FullKey, &r.EnvFingerprint, &r.BuildEnv, &r.TarSHA, &r.ContentSHA, &r.ConfigSHA,
		&r.FlagsJSON, &r.IdempotencyKey, &r.RequestHash, &cancel, &created, &started, &finished, &deadline,
		&r.Epoch, &r.VerdictJSON)
	if err != nil {
		return nil, err
	}
	r.CancelRequested = cancel != 0
	r.CreatedAt = dbToTime(created)
	r.StartedAt = dbToTime(started)
	r.FinishedAt = dbToTime(finished)
	r.Deadline = dbToTime(deadline)
	return &r, nil
}

// CreateRun inserts a run, honoring idempotency keys and distinct run ids.
func (s *Store) CreateRun(ctx context.Context, p CreateRunParams) (*Run, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	if p.Auth != nil {
		if err := checkActorTx(ctx, tx, *p.Auth, "runner"); err != nil {
			return nil, false, err
		}
	}
	now := s.now()
	expires := now.Add(24 * time.Hour)

	var existingRun, existingHash string
	// TTL 24h：过期键视为未命中并允许覆盖（spec §11.3）。
	err = tx.QueryRowContext(ctx,
		`SELECT run_id, request_hash FROM idempotency_key WHERE actor=? AND project_id=? AND key=? AND expires_at > ?`,
		p.Actor, p.Project, p.IdempotencyKey, now.UnixNano()).Scan(&existingRun, &existingHash)
	switch {
	case err == nil:
		if existingHash != p.RequestHash {
			return nil, false, ErrIdempotencyConflict
		}
		var run *Run
		run, err = scanRun(tx.QueryRowContext(ctx, `SELECT `+runCols+` FROM runs WHERE id=?`, existingRun))
		if err != nil {
			return nil, false, err
		}
		return run, false, nil
	case !errors.Is(err, sql.ErrNoRows):
		return nil, false, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO runs(`+runCols+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		p.ID, p.Project, p.Actor, "queued", p.Cluster, "", p.Priority, p.PreKey, "", "", "",
		p.TarSHA, p.ContentSHA, p.ConfigSHA, p.FlagsJSON, p.IdempotencyKey, p.RequestHash, 0,
		now.UnixNano(), 0, 0, s.timeToDB(p.Deadline), 0, []byte(nil)); err != nil {
		if isUniqueErr(err) {
			return nil, false, ErrDuplicateRun
		}
		return nil, false, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO idempotency_key(actor, project_id, key, request_hash, run_id, created_at, expires_at)
		 VALUES(?,?,?,?,?,?,?)
		 ON CONFLICT(actor, project_id, key) DO UPDATE SET
		   request_hash=excluded.request_hash, run_id=excluded.run_id,
		   created_at=excluded.created_at, expires_at=excluded.expires_at`,
		p.Actor, p.Project, p.IdempotencyKey, p.RequestHash, p.ID, now.UnixNano(), expires.UnixNano()); err != nil {
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	run, err := s.GetRun(ctx, p.ID)
	return run, true, err
}

// SealRun records post-build identity fields.
//
// 只在 run 仍处于 running 且 epoch 未变时写：被接管（epoch 已变）或已终态的 run，
// 身份字段不能被过期 owner 改写——此前只按 id 匹配，终态 run 的身份会被改写成
// 一次从未发生的构建。返回 false 表示这次写入被拒（正常的竞态，不是错误）。
func (s *Store) SealRun(ctx context.Context, id string, epoch int, preKey, fullKey, envFingerprint, buildEnv string) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE runs SET pre_key=?, full_key=?, env_fingerprint=?, build_env=?
		 WHERE id=? AND state='running' AND epoch=?`,
		preKey, fullKey, envFingerprint, buildEnv, id, epoch)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// AttachRun marks follower as attached to the root leader.
func (s *Store) AttachRun(ctx context.Context, followerID, leaderID string) error {
	root := leaderID
	seen := map[string]bool{root: true}
	for {
		var next string
		err := s.db.QueryRowContext(ctx, `SELECT attached_to FROM runs WHERE id=?`, root).Scan(&next)
		if err != nil {
			return err
		}
		if next == "" {
			break
		}
		if seen[next] {
			return fmt.Errorf("store: attached_to cycle at run %s", next)
		}
		seen[next] = true
		root = next
	}
	// follower 在 leader 的链上（含 leader==follower）：挂上就把链闭成环。
	if seen[followerID] {
		return ErrStateConflict
	}
	// follower 必须还在排队：Submit 建 run 与挂靠之间，worker 可能已经把这条 run 领走开跑，
	// 那时再挂成 follower 会让它既自己跑完、又被当作 leader 的复制对象（重复执行）。
	// 挂不上就按独立 run 继续，交给调用方收敛。
	res, err := s.db.ExecContext(ctx, `UPDATE runs SET attached_to=? WHERE id=? AND attached_to='' AND state='queued'
		AND EXISTS(SELECT 1 FROM runs WHERE id=? AND state IN ('queued','running') AND attached_to='')`, root, followerID, root)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrStateConflict
	}
	return nil
}

func (s *Store) GetRun(ctx context.Context, id string) (*Run, error) {
	if faults.Enabled("run_get_fail") {
		return nil, errors.New("store: injected run read failure")
	}
	run, err := scanRun(s.db.QueryRowContext(ctx, `SELECT `+runCols+` FROM runs WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return run, err
}

// TransitionRun applies a CAS state transition.
func (s *Store) TransitionRun(ctx context.Context, id, from, to string, epoch int) (*Run, error) {
	now := s.now().UnixNano()
	var res sql.Result
	var err error
	switch to {
	case "running":
		res, err = s.db.ExecContext(ctx,
			`UPDATE runs SET state=?, epoch=epoch+1, started_at=CASE WHEN started_at=0 THEN ? ELSE started_at END
			 WHERE id=? AND state=? AND epoch=?`, to, now, id, from, epoch)
	case "done":
		res, err = s.db.ExecContext(ctx,
			`UPDATE runs SET state=?, epoch=epoch+1, finished_at=? WHERE id=? AND state=? AND epoch=?`,
			to, now, id, from, epoch)
	default:
		res, err = s.db.ExecContext(ctx,
			`UPDATE runs SET state=?, epoch=epoch+1 WHERE id=? AND state=? AND epoch=?`, to, id, from, epoch)
	}
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return nil, ErrStateConflict
	}
	return s.GetRun(ctx, id)
}

// SetVerdict 写入终态 verdict，并统一补齐契约字段（schemaVersion/runId/action）。
// worker 的 classVerdict/lostVerdict、reconcile/reap 收口与 pipeline 输出都走这里，
// 避免某一入口只写 status/failureClass 而破坏客户端契约。
func (s *Store) SetVerdict(ctx context.Context, id string, raw []byte) error {
	if faults.Enabled("verdict_fail") {
		return errors.New("store: injected verdict write failure")
	}
	// 存储收口处统一脱敏（与 journal 层幂等）：verdict.errorKind 可能带构建机 stderr、
	// ssh stderr 里的内网地址/路径，不能原样落库随备份离开主机。
	_, err := s.db.ExecContext(ctx, `UPDATE runs SET verdict_json=? WHERE id=?`, archive.Redact(normalizeVerdictJSON(id, raw)), id)
	return err
}

// FinalizeRun 原子收口：把 run 从 fromState 迁到 done 并写入 verdict（同一条 UPDATE，按 epoch CAS）。
//
// ok=false 表示 run 已不在 fromState 或 epoch 已变（已被 Reconcile 接管、或别处已收口）：
// 调用方不得再写 verdict、不得把结果复制给 follower——否则陈旧 owner 会覆盖接管者写下的
// verdict（例如把 adopted teardown 的 aborted 改成自己的 infra_failed）。
func (s *Store) FinalizeRun(ctx context.Context, id, fromState string, epoch int, raw []byte) (*Run, bool, error) {
	if faults.Enabled("verdict_fail") {
		return nil, false, errors.New("store: injected verdict write failure")
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE runs SET state='done', epoch=epoch+1, finished_at=?, verdict_json=?
		 WHERE id=? AND state=? AND epoch=?`,
		s.now().UnixNano(), archive.Redact(normalizeVerdictJSON(id, raw)), id, fromState, epoch)
	if err != nil {
		return nil, false, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		cur, gerr := s.GetRun(ctx, id)
		if gerr != nil {
			return nil, false, gerr
		}
		return cur, false, nil
	}
	cur, err := s.GetRun(ctx, id)
	if err != nil {
		return nil, false, err
	}
	return cur, true, nil
}

func normalizeVerdictJSON(runID string, raw []byte) []byte {
	m := map[string]any{}
	if err := json.Unmarshal(raw, &m); err != nil {
		return raw
	}
	if v, ok := m["schemaVersion"].(float64); !ok || v == 0 {
		m["schemaVersion"] = verdict.SchemaVersion
	}
	// runId 始终按行归属：follower 的 verdict 是从 leader 复制来的，复制的是 leader 的
	// runId。此前只在 runId 为空时补，follower 的终态就带着 leader 的 id——读 follower
	// verdict 的人会被告知错误的归属，而 runId 是事件/归档/缓存的关联键。
	m["runId"] = runID
	if v, _ := m["action"].(string); v == "" {
		m["action"] = "done"
	}
	b, err := json.Marshal(m)
	if err != nil {
		return raw
	}
	return b
}

func (s *Store) RequestCancel(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE runs SET cancel_requested=1 WHERE id=?`, id)
	return err
}

func (s *Store) CancelRequested(ctx context.Context, id string) (bool, error) {
	if faults.Enabled("cancel_check_fail") {
		return false, errors.New("store: injected cancel check failure")
	}
	var v int
	err := s.db.QueryRowContext(ctx, `SELECT cancel_requested FROM runs WHERE id=?`, id).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrNotFound
	}
	return v != 0, err
}

// effectivePriority 是排队选取的唯一公式：eff = priority + 已排队小时数，封顶 10。
// NextQueued / QueueStats / QueuePosition 必须共用它，否则「统计说有 3 条、调度只认 2 条」
// 这类不一致会在两个读法各自演化后出现。
func effectivePriority(priority int, created, now time.Time) int {
	eff := priority + int(now.Sub(created)/time.Hour)
	if eff > 10 {
		return 10
	}
	return eff
}

// queuedCandidates 取出某集群当前参与排队选取的 leader（与 NextQueued 同一套过滤条件），
// 按 created_at、id 升序返回——eff 打平时「更旧的先走」由这个顺序保证。
// projects 为 nil 表示不限项目；空切片表示一个都不取（非组织管理员看不到任何项目时）。
func (s *Store) queuedCandidates(ctx context.Context, cluster string, projects []string, now time.Time) ([]*Run, error) {
	const base = `SELECT ` + runCols + ` FROM runs r
		 WHERE r.cluster=? AND r.state='queued' AND r.attached_to=''
		 AND NOT EXISTS (SELECT 1 FROM lease l WHERE l.kind='run' AND l.resource=r.id AND l.active=1 AND l.expires_at>?)`
	var args []any
	args = append(args, cluster, now.UnixNano())
	sqlText := base
	if projects != nil {
		if len(projects) == 0 {
			return nil, nil
		}
		ph := strings.Repeat("?,", len(projects))
		sqlText = base + " AND r.project IN (" + strings.TrimSuffix(ph, ",") + ")"
		for _, p := range projects {
			args = append(args, p)
		}
	}
	rows, err := s.db.QueryContext(ctx, sqlText+" ORDER BY r.created_at, r.id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Run
	for rows.Next() {
		r, serr := scanRun(rows)
		if serr != nil {
			return nil, serr
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// QueueOverview 是队列的只读概览（容量视图用）。HeadRunID 为空表示队列是空的。
type QueueOverview struct {
	Depth         int            `json:"depth"`
	HeadRunID     string         `json:"headRunId,omitempty"`
	HeadProject   string         `json:"headProject,omitempty"`
	HeadQueuedFor time.Duration  `json:"headQueuedForNanos"`
	ByProject     map[string]int `json:"byProject"`
}

// queueOverview 从一组候选算出概览（长度、队首、队首已排多久、按项目分布）。
// 队首口径与 NextQueued 一致：eff 高者在前，打平时取更旧的（候选集已按 created_at,id 升序，
// 严格 `>` 保证先出现的胜出）。QueueStats 与 QueueSnapshot 共用它，避免两个读法各自演化。
func queueOverview(cands []*Run, now time.Time) QueueOverview {
	ov := QueueOverview{Depth: len(cands), ByProject: map[string]int{}}
	best, bestEff := -1, -1<<31
	for i, r := range cands {
		ov.ByProject[r.Project]++
		if eff := effectivePriority(r.Priority, r.CreatedAt, now); eff > bestEff {
			best, bestEff = i, eff
		}
	}
	if best >= 0 {
		h := cands[best]
		ov.HeadRunID, ov.HeadProject = h.ID, h.Project
		ov.HeadQueuedFor = now.Sub(h.CreatedAt).Truncate(time.Second)
	}
	return ov
}

// QueueStats 返回某集群（可限定项目集合）的排队概览：长度、队首、队首已排多久、按项目分布。
func (s *Store) QueueStats(ctx context.Context, cluster string, projects []string, now time.Time) (QueueOverview, error) {
	cands, err := s.queuedCandidates(ctx, cluster, projects, now)
	if err != nil {
		return QueueOverview{}, err
	}
	return queueOverview(cands, now), nil
}

// QueueSnapshot 用**一次**候选集读取同时给出集群视图与「可见项目」视图。
// capacity 需要这两个视图；分两次读时，两次之间有新提交入队就会在同一份响应里出现
// yourDepth > depth，读者据此做的推演（集群减去自己项目）会算出负数——这与 getRun
// 的「排第 4 / 共 2 条」是同一种病。可见集过滤在内存里做，不改队首口径：
// 集群视图的队首始终是全队列的队首（串行 lane 下你等的就是它）。
func (s *Store) QueueSnapshot(ctx context.Context, cluster string, visible []string, now time.Time) (QueueOverview, QueueOverview, error) {
	cands, err := s.queuedCandidates(ctx, cluster, nil, now)
	if err != nil {
		return QueueOverview{}, QueueOverview{}, err
	}
	clusterWide := queueOverview(cands, now)
	if visible == nil {
		return clusterWide, clusterWide, nil
	}
	allowed := make(map[string]bool, len(visible))
	for _, p := range visible {
		allowed[p] = true
	}
	own := make([]*Run, 0, len(cands))
	for _, r := range cands {
		if allowed[r.Project] {
			own = append(own, r)
		}
	}
	return clusterWide, queueOverview(own, now), nil
}

// QueuePosition 返回某 run 在本集群队列里的排位（1 起）、它所在队列的长度、以及它是否真的在排队。
// 排名口径与 NextQueued 完全一致（eff 高者在前，打平时 created_at/id 靠前者优先）。
//
// 排位与长度**必须来自同一次候选集读取**：分成两次查时，worker 可以在两次之间领走一条，
// 同一份响应就会出现「排第 4 / 共 2 条」这种自相矛盾的数。长度按不受项目限制的集群队列算
// （与 getRun 的对外口径一致），调用方要按可见项目另算深度请改用 QueueStats。
func (s *Store) QueuePosition(ctx context.Context, cluster, runID string, now time.Time) (int, int, bool, error) {
	if faults.Enabled("queue_read_fail") {
		return 0, 0, false, errors.New("store: injected queue read failure")
	}
	cands, err := s.queuedCandidates(ctx, cluster, nil, now)
	if err != nil {
		return 0, 0, false, err
	}
	// 先按选取顺序排一遍：稳定排序保留 created_at 升序这个既有次序。
	type ranked struct {
		run *Run
		eff int
	}
	list := make([]ranked, 0, len(cands))
	for _, r := range cands {
		list = append(list, ranked{run: r, eff: effectivePriority(r.Priority, r.CreatedAt, now)})
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].eff > list[j].eff })
	for i, it := range list {
		if it.run.ID == runID {
			return i + 1, len(list), true, nil
		}
	}
	return 0, len(list), false, nil
}

// NextQueued returns the highest effective-priority queued leader.
// 有效优先级打平时按「排队更久的先走」决胜（ORDER BY created_at，再按 id 收尾保证
// 同一纳秒也确定）：SQL 无序时选取循环取的是第一个最大值，等于让入库顺序决定谁先跑，
// 而在此之前服务端提交路径上 priority 恒为 0、同一小时内的 run 有效优先级完全相同。
// 排序只在 eff 相同时生效——按 created_at 直接取队首会让优先级失效。
func (s *Store) NextQueued(ctx context.Context, cluster string, now time.Time) (*Run, error) {
	// 排除仍有未过期租约的 queued run：崩溃可能在 ClaimLease 与 queued→running 之间，
	// 其长 TTL 租约若仍参与选取会堵住整个队列（ErrLeaseBusy → 本轮空转，反复到租约过期）。
	cands, err := s.queuedCandidates(ctx, cluster, nil, now)
	if err != nil {
		return nil, err
	}
	var best *Run
	bestEff := -1 << 31
	for _, r := range cands {
		eff := effectivePriority(r.Priority, r.CreatedAt, now)
		r.EffectivePriority = eff
		if eff > bestEff {
			best, bestEff = r, eff
		}
	}
	if best == nil {
		return nil, ErrNoSlot
	}
	return best, nil
}

// OverdueQueued 返回本集群里「queued、未挂靠、已设 deadline 且已过期」的 run，按 deadline 升序。
// NextQueued 只按有效优先级返回队首，优先级低的过期 run 不会被看到；worker 降级期间
// （宿主实况未知、不认领新 run）靠这个方法把该拒的队列截止照常收口。
// follower 不在此列——它们的结算是 settleQueuedFollowers 的职责。
func (s *Store) OverdueQueued(ctx context.Context, cluster string, now time.Time) ([]*Run, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+runCols+` FROM runs r WHERE r.cluster=? AND r.state='queued' AND r.attached_to=''
		 AND r.deadline>0 AND r.deadline<=? ORDER BY r.deadline`,
		cluster, now.UnixNano())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) ActiveRunByKey(ctx context.Context, project, preKey, flagsJSON string) (*Run, error) {
	run, err := scanRun(s.db.QueryRowContext(ctx,
		`SELECT `+runCols+` FROM runs WHERE project=? AND pre_key=? AND flags_json=? AND attached_to='' AND state IN ('queued','running') ORDER BY created_at LIMIT 1`,
		project, preKey, flagsJSON))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return run, err
}

// QueuedFollowers 返回所有仍挂在 leader 名下、等待终态的 follower。
func (s *Store) QueuedFollowers(ctx context.Context) ([]*Run, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+runCols+` FROM runs WHERE state='queued' AND attached_to<>'' ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) FollowersOf(ctx context.Context, leaderID string) ([]*Run, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+runCols+` FROM runs WHERE attached_to=?`, leaderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) RecordAttempt(ctx context.Context, runID, outcome, errText string) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	var maxN sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT max(n) FROM run_attempt WHERE run_id=?`, runID).Scan(&maxN); err != nil {
		return 0, err
	}
	n := int(maxN.Int64) + 1
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO run_attempt(run_id, n, outcome, err_text, at) VALUES(?,?,?,?,?)`,
		runID, n, outcome, string(archive.Redact([]byte(errText))), s.now().UnixNano()); err != nil {
		return 0, err
	}
	return n, tx.Commit()
}

func (s *Store) Attempts(ctx context.Context, runID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM run_attempt WHERE run_id=?`, runID).Scan(&n)
	return n, err
}

func (s *Store) AppendEvent(ctx context.Context, ev Event) (int64, error) {
	// 按事件类型的定向故障注入（如 event_fail_destroyed）：用于验证终态证据写失败时的失败关闭路径。
	if faults.Enabled("event_fail_" + ev.Type) {
		return 0, errors.New("store: injected event failure")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	// seq 在 run 内全局单调（跨 epoch 连续）：客户端用 after=<seq> 增量拉取时
	// epoch 2 从 1 重新编号会漏事件（spec §25.6 事件按 (run_id,epoch,seq) 唯一，不要求按 epoch 归零）。
	var maxSeq sql.NullInt64
	if err := tx.QueryRowContext(ctx,
		`SELECT max(seq) FROM event WHERE run_id=?`, ev.RunID).Scan(&maxSeq); err != nil {
		return 0, err
	}
	seq := maxSeq.Int64 + 1
	// worker/reconcile/reap 直接调 AppendEvent，不走 journal 层的 Redact：这里再收口一次
	// （与 journal 的脱敏幂等），保证事件原文不落库。
	// 没填 At 就用当前时间：worker/reconcile/reap 直接调 AppendEvent 时不填 At，
	// 落库就成了 year 1——运维看事件流时排序与时间全废。
	at := ev.At
	if at.IsZero() {
		at = s.now()
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO event(run_id, epoch, seq, type, at, data) VALUES(?,?,?,?,?,?)`,
		ev.RunID, ev.Epoch, seq, ev.Type, s.timeToDB(at), archive.Redact(ev.Data)); err != nil {
		if isUniqueErr(err) {
			return 0, ErrDuplicateEvent
		}
		return 0, err
	}
	return seq, tx.Commit()
}

func (s *Store) Events(ctx context.Context, runID string, afterSeq int64) ([]Event, error) {
	return s.queryEvents(ctx, `SELECT run_id, epoch, seq, type, at, data FROM event WHERE run_id=? AND seq>? ORDER BY epoch, seq`, runID, afterSeq)
}

// EventsAfter 是带 epoch 的游标：seq 在 run 内跨 epoch 全局单调（见 AppendEvent），
// epoch 游标用于显式表达"已消费到某个 epoch 的某个 seq"。返回 epoch > afterEpoch
// 的全部事件，加上同 epoch 内 seq > afterSeq 的事件；旧客户端只带 after=<seq>
// 仍走 Events 的全局 seq 语义。
func (s *Store) EventsAfter(ctx context.Context, runID string, afterEpoch, afterSeq int64) ([]Event, error) {
	return s.queryEvents(ctx,
		`SELECT run_id, epoch, seq, type, at, data FROM event WHERE run_id=? AND (epoch>? OR (epoch=? AND seq>?)) ORDER BY epoch, seq`,
		runID, afterEpoch, afterEpoch, afterSeq)
}

// LastEventTimes 返回所有 run 的最后事件时间（一次 GROUP BY）：审计给非 done 的 run
// 闭窗用它，避免逐 run 查询（上千个未收口 run 时是 N 次扫表）。
func (s *Store) LastEventTimes(ctx context.Context) (map[string]time.Time, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT run_id, max(at) FROM event GROUP BY run_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var id string
		var at int64
		if err := rows.Scan(&id, &at); err != nil {
			return nil, err
		}
		out[id] = dbToTime(at)
	}
	return out, rows.Err()
}

// EventsPage / EventsAfterPage 是带 LIMIT 的读法（HTTP 出口用）：event 表按 run 增长，
// 无上限的读会把整段事件流一次读进内存。
func (s *Store) EventsPage(ctx context.Context, runID string, afterSeq int64, limit int) ([]Event, error) {
	return s.queryEvents(ctx,
		`SELECT run_id, epoch, seq, type, at, data FROM event WHERE run_id=? AND seq>? ORDER BY epoch, seq LIMIT ?`,
		runID, afterSeq, limit)
}

func (s *Store) EventsAfterPage(ctx context.Context, runID string, afterEpoch, afterSeq int64, limit int) ([]Event, error) {
	return s.queryEvents(ctx,
		`SELECT run_id, epoch, seq, type, at, data FROM event WHERE run_id=? AND (epoch>? OR (epoch=? AND seq>?)) ORDER BY epoch, seq LIMIT ?`,
		runID, afterEpoch, afterEpoch, afterSeq, limit)
}

func (s *Store) queryEvents(ctx context.Context, q string, args ...any) ([]Event, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var at int64
		if err := rows.Scan(&e.RunID, &e.Epoch, &e.Seq, &e.Type, &at, &e.Data); err != nil {
			return nil, err
		}
		e.At = dbToTime(at)
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) ClaimLease(ctx context.Context, kind, resource, instanceID string, ttl time.Duration, now time.Time) (*Lease, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE lease SET active=0 WHERE active=1 AND expires_at<=?`, now.UnixNano()); err != nil {
		return nil, err
	}
	var cur Lease
	var exp int64
	err = tx.QueryRowContext(ctx, `SELECT instance_id, epoch, expires_at FROM lease WHERE kind=? AND resource=? AND active=1`,
		kind, resource).Scan(&cur.InstanceID, &cur.Epoch, &exp)
	if err == nil {
		return nil, ErrLeaseBusy
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	var maxEpoch sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT max(epoch) FROM lease WHERE kind=? AND resource=?`, kind, resource).Scan(&maxEpoch); err != nil {
		return nil, err
	}
	epoch := int(maxEpoch.Int64) + 1
	expires := now.Add(ttl)
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO lease(kind, resource, instance_id, epoch, expires_at, active) VALUES(?,?,?,?,?,1)`,
		kind, resource, instanceID, epoch, expires.UnixNano()); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &Lease{Kind: kind, Resource: resource, InstanceID: instanceID, Epoch: epoch, ExpiresAt: expires}, nil
}

// RenewLease 续租：只对未过期的活动租约生效（expires_at>now）。过期不可再续——
// 否则被接管的陈旧 owner 还能续上租约，watchLease 永远等不到 ErrNotFound、不会取消执行。
func (s *Store) RenewLease(ctx context.Context, kind, resource, instanceID string, ttl time.Duration, now time.Time) error {
	if faults.Enabled("lease_renew_fail") {
		// 故障注入：模拟 DB 抖动这类瞬时错误（不是 ErrNotFound）。
		return errors.New("store: lease renew failed (injected)")
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE lease SET expires_at=? WHERE kind=? AND resource=? AND instance_id=? AND active=1 AND expires_at>?`,
		now.Add(ttl).UnixNano(), kind, resource, instanceID, now.UnixNano())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) LeaseOf(ctx context.Context, kind, resource string) (*Lease, error) {
	var l Lease
	var exp int64
	err := s.db.QueryRowContext(ctx,
		`SELECT instance_id, epoch, expires_at FROM lease WHERE kind=? AND resource=? AND active=1`,
		kind, resource).Scan(&l.InstanceID, &l.Epoch, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	l.Kind, l.Resource, l.ExpiresAt = kind, resource, dbToTime(exp)
	return &l, nil
}

func (s *Store) ActiveLeases(ctx context.Context, kind string) ([]Lease, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT resource, instance_id, epoch, expires_at FROM lease WHERE kind=? AND active=1`, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Lease
	for rows.Next() {
		l := Lease{Kind: kind}
		var exp int64
		if err := rows.Scan(&l.Resource, &l.InstanceID, &l.Epoch, &exp); err != nil {
			return nil, err
		}
		l.ExpiresAt = dbToTime(exp)
		out = append(out, l)
	}
	return out, rows.Err()
}

func (s *Store) ReleaseLease(ctx context.Context, kind, resource, instanceID string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE lease SET active=0 WHERE kind=? AND resource=? AND instance_id=? AND active=1`,
		kind, resource, instanceID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) AllocateVMID(ctx context.Context, cluster, runID string, from, to int) (int, error) {
	return s.AllocateVMIDExcluding(ctx, cluster, runID, from, to, nil)
}

// AllocateVMIDExcluding 在跳过 exclude 里已占用的号（PVE 侧现存 VM）后分配。
// 只查数据库不够：外部 VM / 无标记残留占着池首号时，每次都会分到同一个号，
// pipeline 拒用、释放、下次再分到——确定性失败循环。
func (s *Store) AllocateVMIDExcluding(ctx context.Context, cluster, runID string, from, to int, exclude map[int]bool) (int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT vmid FROM vm_allocation WHERE cluster=? AND state<>'released'`, cluster)
	if err != nil {
		return 0, err
	}
	used := map[int]bool{}
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			rows.Close()
			return 0, err
		}
		used[v] = true
	}
	rows.Close()
	for v := from; v <= to; v++ {
		if used[v] || exclude[v] {
			continue
		}
		_, err := s.db.ExecContext(ctx,
			`INSERT INTO vm_allocation(cluster, vmid, run_id, state) VALUES(?,?,?,'allocated')`, cluster, v, runID)
		if err != nil {
			if isUniqueErr(err) {
				continue
			}
			return 0, err
		}
		return v, nil
	}
	return 0, ErrNoVMID
}

func (s *Store) ReleaseVMID(ctx context.Context, cluster string, vmid int, runID string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE vm_allocation SET state='released' WHERE cluster=? AND vmid=? AND run_id=? AND state<>'released'`,
		cluster, vmid, runID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) Allocations(ctx context.Context, cluster string) ([]Allocation, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT cluster, vmid, run_id, state FROM vm_allocation WHERE cluster=? AND state<>'released'`, cluster)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Allocation
	for rows.Next() {
		var a Allocation
		if err := rows.Scan(&a.Cluster, &a.VMID, &a.RunID, &a.State); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) AllocationOf(ctx context.Context, cluster string, vmid int) (*Allocation, error) {
	var a Allocation
	err := s.db.QueryRowContext(ctx,
		`SELECT cluster, vmid, run_id, state FROM vm_allocation WHERE cluster=? AND vmid=? AND state<>'released'`,
		cluster, vmid).Scan(&a.Cluster, &a.VMID, &a.RunID, &a.State)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &a, err
}

// snapshotCreatedAt 是两条登记路径（PutSnapshot / PutSnapshotChecked）共用的缺省：
// created_at 是「这份快照什么时候被登记」的唯一依据，SnapshotFreshRefs 按它判断登记是否
// 仍然有效。落成 0 会让一条刚写入的登记看起来永远陈旧，GC 于是删掉在用的 tar。
func (s *Store) snapshotCreatedAt(at time.Time) time.Time {
	if at.IsZero() {
		return s.now()
	}
	return at
}

func (s *Store) PutSnapshot(ctx context.Context, p SnapshotRow) error {
	at := s.snapshotCreatedAt(p.CreatedAt)
	_, err := s.db.ExecContext(ctx,
		// 同内容重传要刷新 created_at：fresh 判据按登记时间算，DO NOTHING 会让
		// 「刚上传」的快照仍显示为过期，GC 随后把它删掉。
		`INSERT INTO source_snapshots(project, tar_sha, content_sha, actor, size, created_at)
		 VALUES(?,?,?,?,?,?) ON CONFLICT(project, tar_sha) DO UPDATE SET created_at=excluded.created_at`,
		p.Project, p.TarSHA, p.ContentSHA, p.Actor, p.Size, s.timeToDB(at))
	return err
}

func (s *Store) GetSnapshot(ctx context.Context, project, tarSHA string) (*SnapshotRow, error) {
	var r SnapshotRow
	var at int64
	err := s.db.QueryRowContext(ctx,
		`SELECT project, tar_sha, content_sha, actor, size, created_at FROM source_snapshots WHERE project=? AND tar_sha=?`,
		project, tarSHA).Scan(&r.Project, &r.TarSHA, &r.ContentSHA, &r.Actor, &r.Size, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	r.CreatedAt = dbToTime(at)
	return &r, err
}

// SnapshotRefs 返回某个 tarSHA 在所有项目中的登记行数。
// 快照文件按 tarSHA 跨项目共享，回收必须使用全局引用数，不能只看一个项目。
//
// 注意：登记行只说明「某项目曾上传过这份快照」，不是文件的活性引用——
// 项目存活期间登记行一直在，拿它当引用计数会让快照文件永远回收不掉。
// 文件的活性引用看 SnapshotActiveRefs。
func (s *Store) SnapshotRefs(ctx context.Context, tarSHA string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM source_snapshots WHERE tar_sha=?`, tarSHA).Scan(&n)
	return n, err
}

// SnapshotActiveRefs 返回仍在引用某个 tarSHA 的非终态 run 数（跨项目）。
// 终态 run 不再需要源码：证据在归档里，源码快照可以回收。
func (s *Store) SnapshotActiveRefs(ctx context.Context, tarSHA string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM runs WHERE tar_sha=? AND state<>'done'`, tarSHA).Scan(&n)
	return n, err
}

// SnapshotFreshRefs 返回 since 之后登记过某个 tarSHA 的行数（跨项目）。
// 「刚登记」也是文件的引用：用户上传后可能过几天才提交 run，期间文件不能被回收。
func (s *Store) SnapshotFreshRefs(ctx context.Context, tarSHA string, since time.Time) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM source_snapshots WHERE tar_sha=? AND created_at>=?`,
		tarSHA, s.timeToDB(since)).Scan(&n)
	return n, err
}

// DeleteSnapshotRows 删除某个 tarSHA 的全部登记行（快照文件被回收时一起清掉）。
func (s *Store) DeleteSnapshotRows(ctx context.Context, tarSHA string) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM source_snapshots WHERE tar_sha=?`, tarSHA)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *Store) PutCIConfig(ctx context.Context, project, sha, schemaVersion string, raw []byte) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO ci_configs(project, sha, schema_version, raw, created_at) VALUES(?,?,?,?,?)
		 ON CONFLICT(project, sha) DO NOTHING`,
		project, sha, schemaVersion, raw, s.now().UnixNano())
	return err
}

func (s *Store) GetCIConfig(ctx context.Context, project, sha string) (*CIConfigRow, error) {
	var r CIConfigRow
	var at int64
	err := s.db.QueryRowContext(ctx,
		`SELECT project, sha, schema_version, raw, created_at FROM ci_configs WHERE project=? AND sha=?`,
		project, sha).Scan(&r.Project, &r.SHA, &r.SchemaVersion, &r.Raw, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	r.CreatedAt = dbToTime(at)
	return &r, err
}

func (s *Store) ListCIConfigs(ctx context.Context, project string) ([]CIConfigRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT project, sha, schema_version, raw, created_at FROM ci_configs WHERE project=? ORDER BY created_at DESC`, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CIConfigRow
	for rows.Next() {
		var r CIConfigRow
		var at int64
		if err := rows.Scan(&r.Project, &r.SHA, &r.SchemaVersion, &r.Raw, &at); err != nil {
			return nil, err
		}
		r.CreatedAt = dbToTime(at)
		out = append(out, r)
	}
	return out, rows.Err()
}

// RetainedRunIDs 返回 state=done 且 verdict.cleanup.retainUntil 尚未到期（> now）的 run id。
// 这些 run 的归档是保留现场的证据，GC 不得因保留期/磁盘压力整份回收。
func (s *Store) RetainedRunIDs(ctx context.Context, now time.Time) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, verdict_json FROM runs
		 WHERE state='done' AND verdict_json IS NOT NULL AND CAST(verdict_json AS TEXT) LIKE '%retainUntil%'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		var v struct {
			Cleanup struct {
				RetainUntil *time.Time `json:"retainUntil"`
			} `json:"cleanup"`
		}
		if json.Unmarshal(raw, &v) != nil {
			continue
		}
		if v.Cleanup.RetainUntil != nil && v.Cleanup.RetainUntil.After(now) {
			out = append(out, id)
		}
	}
	return out, rows.Err()
}

// NonTerminalRuns 返回全部非终态 run（不按项目/条数截断），供 Reconcile 收敛。
func (s *Store) NonTerminalRuns(ctx context.Context) ([]*Run, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+runCols+` FROM runs WHERE state IN ('running','unreachable') ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) ListRuns(ctx context.Context, project string, limit int) ([]*Run, error) {
	return s.listRuns(ctx, project, limit, 0)
}

// ListRunsPage 按 created_at DESC, rowid DESC 取一页。rowid 兜底不是可有可无的：
// 同一秒入库的多条 run 只按 created_at 排序时顺序不确定，OFFSET 翻页会重复或漏行。
func (s *Store) ListRunsPage(ctx context.Context, project string, limit, offset int) ([]*Run, error) {
	return s.listRuns(ctx, project, limit, offset)
}

func (s *Store) listRuns(ctx context.Context, project string, limit, offset int) ([]*Run, error) {
	if limit <= 0 {
		limit = -1
	}
	if offset < 0 {
		offset = 0
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+runCols+` FROM runs WHERE (?='' OR project=?) ORDER BY created_at DESC, rowid DESC LIMIT ? OFFSET ?`,
		project, project, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) CreateProject(ctx context.Context, id, name string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO projects(id, name) VALUES(?,?) ON CONFLICT(id) DO UPDATE SET name=excluded.name`, id, name)
	return err
}

// GetProject 取单个项目；不存在返回 ErrNotFound。
func (s *Store) GetProject(ctx context.Context, id string) (*Project, error) {
	var p Project
	err := s.db.QueryRowContext(ctx, `SELECT id, name FROM projects WHERE id=?`, id).Scan(&p.ID, &p.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

func (s *Store) ListProjects(ctx context.Context) ([]Project, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name FROM projects ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Project
	for rows.Next() {
		var p Project
		if err := rows.Scan(&p.ID, &p.Name); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ErrProjectBusy：project 仍有非终态 run，删除会让 run 失去项目归属与配置来源。
var ErrProjectBusy = errors.New("store: project has non-terminal runs")

// ErrProjectHeld：project 的某个 run 仍占着未释放的 vm_allocation。
// 删除 run 行会让分配失联（reconcile 不再收口该 vmid），宁可拒绝删除。
var ErrProjectHeld = errors.New("store: project still holds active VM allocations")

// DeleteProject 在同一事务里清掉所有 project 级数据：成员、令牌、配置、快照、幂等键、
// run 及其事件/attempt/租约/已释放分配。同名重建的项目不会继承旧证据或旧凭据。
// 审计表 audit_log 是全局追加-only 记录（trigger 禁止删除），不在清理范围。
// ProjectImpact 是删除项目前的只读预览：逐张表数出「这次会带走多少行」，
// 表清单与下面 DeleteProject 的级联完全对应（多一张少一张都会让预览骗人）。
type ProjectImpact struct {
	Project         string `json:"project"`
	Runs            int    `json:"runs"`
	NonTerminalRuns int    `json:"nonTerminalRuns"`
	Events          int    `json:"events"`
	RunAttempts     int    `json:"runAttempts"`
	Leases          int    `json:"leases"`
	Allocations     int    `json:"allocations"`
	Tokens          int    `json:"tokens"`
	TokenIssue      int    `json:"tokenIssue"`
	CIConfigs       int    `json:"ciConfigs"`
	SourceSnapshots int    `json:"sourceSnapshots"`
	IdempotencyKeys int    `json:"idempotencyKeys"`
	Members         int    `json:"members"`
}

// 一次往返拿全部计数：这些 count 都是走 runs(project)/event(run_id) 一类既有索引的子查询。
const projectImpactSQL = `
SELECT 'project', 1
UNION ALL SELECT 'runs', COUNT(*) FROM runs WHERE project=?
UNION ALL SELECT 'non_terminal', COUNT(*) FROM runs WHERE project=? AND state<>'done'
UNION ALL SELECT 'events', COUNT(*) FROM event WHERE run_id IN (SELECT id FROM runs WHERE project=?)
UNION ALL SELECT 'attempts', COUNT(*) FROM run_attempt WHERE run_id IN (SELECT id FROM runs WHERE project=?)
UNION ALL SELECT 'leases', COUNT(*) FROM lease WHERE kind='run' AND resource IN (SELECT id FROM runs WHERE project=?)
UNION ALL SELECT 'allocations', COUNT(*) FROM vm_allocation WHERE run_id IN (SELECT id FROM runs WHERE project=?)
UNION ALL SELECT 'tokens', COUNT(*) FROM tokens WHERE project_id=?
UNION ALL SELECT 'token_issue', COUNT(*) FROM token_issue WHERE project_id=?
UNION ALL SELECT 'configs', COUNT(*) FROM ci_configs WHERE project=?
UNION ALL SELECT 'snapshots', COUNT(*) FROM source_snapshots WHERE project=?
UNION ALL SELECT 'idempotency', COUNT(*) FROM idempotency_key WHERE project_id=?
UNION ALL SELECT 'members', COUNT(*) FROM project_members WHERE project_id=?`

func (s *Store) ProjectImpact(ctx context.Context, id string) (ProjectImpact, error) {
	// 存在性检查与全部计数必须在**同一个事务**里：分两次读时，并发删除可以在
	// 「项目还在」与「数完了 0 行」之间提交，接口就会对一个已不存在的项目返回
	// 全零预览——看起来像「这个项目没有历史」，而不是「项目已经没了」。
	// 本库 DSN（见 open()）带 `_txlock=immediate`，所以 BeginTx 发出的是 BEGIN IMMEDIATE：
	// 事务一开始就拿写锁，并发的 DeleteProject 被挡到本事务结束（争用不过 busy_timeout
	// 就显式报错），一致快照与写互斥同时成立，不靠「deferred 首读定快照」这种弱性质。
	// 注意：这里刻意不用 TxOptions{ReadOnly:true}——modernc.org/sqlite 接受该选项
	// 但**并不阻止**事务内写入（实测写语句照样成功），拿它当保证是假的；
	// 本事务只跑 SELECT 是由代码本身约束的。
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ProjectImpact{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var one int
	if gerr := tx.QueryRowContext(ctx, `SELECT 1 FROM projects WHERE id=?`, id).Scan(&one); gerr != nil {
		if errors.Is(gerr, sql.ErrNoRows) {
			return ProjectImpact{}, ErrNotFound
		}
		return ProjectImpact{}, gerr
	}
	imp := ProjectImpact{Project: id}
	rows, err := tx.QueryContext(ctx, projectImpactSQL, id, id, id, id, id, id, id, id, id, id, id, id)
	if err != nil {
		return ProjectImpact{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var n int
		if err := rows.Scan(&key, &n); err != nil {
			return ProjectImpact{}, err
		}
		switch key {
		case "project":
			// 就是被删的那一行 projects 本身；Project 字段已点名，这里不另设计数
		case "runs":
			imp.Runs = n
		case "non_terminal":
			imp.NonTerminalRuns = n
		case "events":
			imp.Events = n
		case "attempts":
			imp.RunAttempts = n
		case "leases":
			imp.Leases = n
		case "allocations":
			imp.Allocations = n
		case "tokens":
			imp.Tokens = n
		case "token_issue":
			imp.TokenIssue = n
		case "configs":
			imp.CIConfigs = n
		case "snapshots":
			imp.SourceSnapshots = n
		case "idempotency":
			imp.IdempotencyKeys = n
		case "members":
			imp.Members = n
		}
	}
	if rerr := rows.Err(); rerr != nil {
		return ProjectImpact{}, rerr
	}
	return imp, tx.Commit()
}

// RaisePriority 只把优先级往上抬（取 max），不会压低已有值，且只对还在排队的 run 生效。
// 用于请求合并：后到的更高优先级提交会挂靠成 follower，它自己的 priority 不参与选取，
// 所以必须抬到 leader 上，否则「抬优先级」在合并路径上是静默失效的。
// 状态条件写在 UPDATE 里而不是交给调用方判断：调用方读到的 leader 快照与这条 UPDATE
// 之间，worker 可以把它领走开跑——那时改 priority 既不影响选取，又会让 run get 回显一个
// 对调度无效的数。抢输了就什么也不改，并且不报错：那一轮已经开始，优先级无从生效，
// 把一次成功的提交报成失败才是更糟的结果。
func (s *Store) RaisePriority(ctx context.Context, runID string, prio int) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE runs SET priority=? WHERE id=? AND priority<? AND state='queued'`, prio, runID, prio)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	if _, gerr := s.GetRun(ctx, runID); gerr != nil {
		return gerr
	}
	return nil // 已有值不低于它：只升不降
}

func (s *Store) DeleteProject(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var n int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM runs WHERE project=? AND state<>'done'`, id).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return ErrProjectBusy
	}
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM vm_allocation a JOIN runs r ON r.id=a.run_id
		 WHERE r.project=? AND a.state<>'released'`, id).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return ErrProjectHeld
	}
	for _, q := range []string{
		`DELETE FROM lease WHERE kind='run' AND resource IN (SELECT id FROM runs WHERE project=?)`,
		`DELETE FROM vm_allocation WHERE run_id IN (SELECT id FROM runs WHERE project=?)`,
		`DELETE FROM run_attempt WHERE run_id IN (SELECT id FROM runs WHERE project=?)`,
		`DELETE FROM event WHERE run_id IN (SELECT id FROM runs WHERE project=?)`,
		`DELETE FROM runs WHERE project=?`,
		`DELETE FROM tokens WHERE project_id=?`,
		`DELETE FROM token_issue WHERE project_id=?`,
		`DELETE FROM ci_configs WHERE project=?`,
		`DELETE FROM source_snapshots WHERE project=?`,
		`DELETE FROM idempotency_key WHERE project_id=?`,
		`DELETE FROM project_members WHERE project_id=?`,
		`DELETE FROM projects WHERE id=?`,
	} {
		if _, err := tx.ExecContext(ctx, q, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) AddMember(ctx context.Context, projectID, userID, role string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO project_members(project_id, user_id, role) VALUES(?,?,?)
		 ON CONFLICT(project_id, user_id) DO UPDATE SET role=excluded.role`, projectID, userID, role)
	return err
}

func (s *Store) ListMembers(ctx context.Context, projectID string) ([]Member, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT project_id, user_id, role FROM project_members WHERE project_id=? ORDER BY user_id`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Member
	for rows.Next() {
		var m Member
		if err := rows.Scan(&m.ProjectID, &m.UserID, &m.Role); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) RemoveMember(ctx context.Context, projectID, userID string) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM project_members WHERE project_id=? AND user_id=?`, projectID, userID)
	return err
}

func (s *Store) ProjectRole(ctx context.Context, userID, projectID string) (string, error) {
	var role string
	err := s.db.QueryRowContext(ctx,
		`SELECT role FROM project_members WHERE project_id=? AND user_id=?`, projectID, userID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotMember
	}
	return role, err
}

func (s *Store) CreateCluster(ctx context.Context, id, node string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO clusters(id, node) VALUES(?,?) ON CONFLICT(id) DO UPDATE SET node=excluded.node`, id, node)
	return err
}

// GetCluster 取单个集群登记（ErrNotFound 表示未注册）。CreateCluster 是 UPSERT：
// 同 id 可以直接把集群指到另一个节点，调用方要靠这里拿到改之前的节点才能留痕。
func (s *Store) GetCluster(ctx context.Context, id string) (*Cluster, error) {
	var c Cluster
	err := s.db.QueryRowContext(ctx, `SELECT id, node FROM clusters WHERE id=?`, id).Scan(&c.ID, &c.Node)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func (s *Store) ListClusters(ctx context.Context) ([]Cluster, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, node FROM clusters ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Cluster
	for rows.Next() {
		var c Cluster
		if err := rows.Scan(&c.ID, &c.Node); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// MaxAuditFieldLen 是 audit_log.actor/target 的硬上限（字节）。这两个字段有来自
// 未认证输入的调用方（登录用户名、URL 参数），不兜底就能把 MiB 级的行写进永久表，
// 备份体积与 /v1/audit 的按页组装都会跟着放大。
const MaxAuditFieldLen = 256

// boundAuditField 截到 max 字节，并回退到 UTF-8 字符边界，不把多字节字符切一半。
func boundAuditField(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func (s *Store) AppendAudit(ctx context.Context, actor, action, target, result string, detail map[string]any) error {
	if faults.Enabled("audit_fail") {
		return errors.New("store: injected audit write failure")
	}
	raw := []byte("{}")
	if detail != nil {
		if b, err := json.Marshal(detail); err == nil {
			raw = b
		}
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO audit_log(at, actor, action, target, result, detail_json) VALUES(?,?,?,?,?,?)`,
		s.now().UnixNano(), boundAuditField(redactAuditField(actor), MaxAuditFieldLen), action,
		boundAuditField(redactAuditField(target), MaxAuditFieldLen), result, string(archive.Redact(raw)))
	return err
}

// redactAuditField 清掉 actor/target 里凭据形态的片段；先脱敏再截长度，
// 截断会把 pattern 切碎。读出侧同样过这一层，兜住脱敏上线前写入的旧行。
func redactAuditField(s string) string {
	return string(archive.Redact([]byte(s)))
}

// ListAuditForProject 返回与项目相关的审计行：target 是项目本身（项目/配置/成员类动作）
// 或 target 是该项目下的 run id（run 类动作）。
// ReserveTokenIssue 抢占（actor, project, key）以便幂等建令牌：同一 key 在 1 小时内
// 重放时返回已有记录（token_id 可能是 "pending"，说明首次请求还在进行）。
// reserved=false 表示该 key 已被用过，调用方不得再铸新令牌。
func (s *Store) ReserveTokenIssue(ctx context.Context, actor, project, key, placeholder string) (existing string, reserved bool, err error) {
	now := s.now()
	// 顺手清 30 天前的签发记录（表随令牌数量线性增长；令牌本身 90 天 TTL，
	// 重放保护只需覆盖"客户端还没拿到响应就重投"的窗口）。
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM token_issue WHERE created_at<?`, now.Add(-30*24*time.Hour).UnixNano()); err != nil {
		return "", false, err
	}
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM token_issue WHERE actor=? AND project_id=? AND key=? AND created_at<?`,
		actor, project, key, now.Add(-time.Hour).UnixNano()); err != nil {
		return "", false, err
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO token_issue(actor, project_id, key, token_id, created_at) VALUES(?,?,?,?,?)
		 ON CONFLICT(actor, project_id, key) DO NOTHING`,
		actor, project, key, placeholder, now.UnixNano())
	if err != nil {
		return "", false, err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return "", true, nil
	}
	var tok string
	if err := s.db.QueryRowContext(ctx,
		`SELECT token_id FROM token_issue WHERE actor=? AND project_id=? AND key=?`,
		actor, project, key).Scan(&tok); err != nil {
		return "", false, err
	}
	return tok, false, nil
}

// CompleteTokenIssue 把抢占行补上真实令牌 id。
func (s *Store) CompleteTokenIssue(ctx context.Context, actor, project, key, tokenID string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE token_issue SET token_id=? WHERE actor=? AND project_id=? AND key=?`,
		tokenID, actor, project, key)
	return err
}

// AbortTokenIssue 在铸令牌失败后释放抢占，允许同 key 重试。
func (s *Store) AbortTokenIssue(ctx context.Context, actor, project, key string) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM token_issue WHERE actor=? AND project_id=? AND key=?`, actor, project, key)
	return err
}

func (s *Store) ListAuditForProject(ctx context.Context, project string, limit int) ([]AuditRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT at, actor, action, target, result, detail_json FROM audit_log
		 WHERE target=? OR target IN (SELECT id FROM runs WHERE project=?)
		 ORDER BY id DESC LIMIT ?`, project, project, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditRow
	for rows.Next() {
		var a AuditRow
		var at int64
		if err := rows.Scan(&at, &a.Actor, &a.Action, &a.Target, &a.Result, &a.DetailJSON); err != nil {
			return nil, err
		}
		a.At = dbToTime(at)
		a.Actor = redactAuditField(a.Actor)
		a.Target = redactAuditField(a.Target)
		a.DetailJSON = string(archive.Redact([]byte(a.DetailJSON)))
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) ListAudit(ctx context.Context, limit int) ([]AuditRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT at, actor, action, target, result, detail_json FROM audit_log ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditRow
	for rows.Next() {
		var a AuditRow
		var at int64
		if err := rows.Scan(&at, &a.Actor, &a.Action, &a.Target, &a.Result, &a.DetailJSON); err != nil {
			return nil, err
		}
		a.At = dbToTime(at)
		a.Actor = redactAuditField(a.Actor)
		a.Target = redactAuditField(a.Target)
		a.DetailJSON = string(archive.Redact([]byte(a.DetailJSON)))
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) CountAudit(ctx context.Context, action string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM audit_log WHERE action=?`, action).Scan(&n)
	return n, err
}

// LastAuditAction 返回目标（target）最近一条 action 属于 actions 的审计。
// 用于「同一场事故只写一条」判重：进程重启后内存里的标记没了，
// 审计表里的最近事件才是事实。
func (s *Store) LastAuditAction(ctx context.Context, target string, actions ...string) (AuditRow, bool, error) {
	if len(actions) == 0 {
		return AuditRow{}, false, nil
	}
	ph := make([]string, len(actions))
	args := make([]any, 0, len(actions)+1)
	args = append(args, target)
	for i, a := range actions {
		ph[i] = "?"
		args = append(args, a)
	}
	q := `SELECT at, actor, action, target, result, detail_json FROM audit_log ` +
		`WHERE target=? AND action IN (` + strings.Join(ph, ",") + `) ORDER BY id DESC LIMIT 1`
	var a AuditRow
	var at int64
	err := s.db.QueryRowContext(ctx, q, args...).Scan(&at, &a.Actor, &a.Action, &a.Target, &a.Result, &a.DetailJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return AuditRow{}, false, nil
	}
	if err != nil {
		return AuditRow{}, false, err
	}
	a.At = dbToTime(at)
	return a, true, nil
}

func (s *Store) PruneIdempotency(ctx context.Context, before time.Time) (int, error) {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM idempotency_key WHERE expires_at<=?`, before.UnixNano())
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}
