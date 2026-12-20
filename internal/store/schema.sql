CREATE TABLE IF NOT EXISTS schema_version (
	version INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS runs (
	id              TEXT PRIMARY KEY,
	project         TEXT NOT NULL,
	actor           TEXT NOT NULL,
	state           TEXT NOT NULL DEFAULT 'submitted',
	cluster         TEXT NOT NULL DEFAULT '',
	attached_to     TEXT NOT NULL DEFAULT '',
	priority        INTEGER NOT NULL DEFAULT 0,
	pre_key         TEXT NOT NULL DEFAULT '',
	full_key        TEXT NOT NULL DEFAULT '',
	env_fingerprint TEXT NOT NULL DEFAULT '',
	build_env       TEXT NOT NULL DEFAULT '',
	tar_sha         TEXT NOT NULL DEFAULT '',
	content_sha     TEXT NOT NULL DEFAULT '',
	config_sha      TEXT NOT NULL DEFAULT '',
	flags_json      TEXT NOT NULL DEFAULT '{}',
	idempotency_key TEXT NOT NULL DEFAULT '',
	request_hash    TEXT NOT NULL DEFAULT '',
	cancel_requested INTEGER NOT NULL DEFAULT 0,
	created_at      INTEGER NOT NULL DEFAULT 0,
	started_at      INTEGER NOT NULL DEFAULT 0,
	finished_at     INTEGER NOT NULL DEFAULT 0,
	deadline        INTEGER NOT NULL DEFAULT 0,
	epoch           INTEGER NOT NULL DEFAULT 0,
	verdict_json    BLOB
);

CREATE TABLE IF NOT EXISTS run_attempt (
	id       INTEGER PRIMARY KEY AUTOINCREMENT,
	run_id   TEXT NOT NULL,
	n        INTEGER NOT NULL,
	outcome  TEXT NOT NULL,
	err_text TEXT NOT NULL DEFAULT '',
	at       INTEGER NOT NULL,
	UNIQUE (run_id, n)
);

CREATE TABLE IF NOT EXISTS event (
	run_id TEXT NOT NULL,
	epoch  INTEGER NOT NULL,
	seq    INTEGER NOT NULL,
	type   TEXT NOT NULL,
	at     INTEGER NOT NULL,
	data   BLOB,
	UNIQUE (run_id, epoch, seq)
);

CREATE TABLE IF NOT EXISTS lease (
	kind        TEXT NOT NULL,
	resource    TEXT NOT NULL,
	instance_id TEXT NOT NULL,
	epoch       INTEGER NOT NULL,
	expires_at  INTEGER NOT NULL,
	active      INTEGER NOT NULL DEFAULT 1
);
CREATE UNIQUE INDEX IF NOT EXISTS lease_active ON lease (kind, resource) WHERE active = 1;

CREATE TABLE IF NOT EXISTS vm_allocation (
	cluster TEXT NOT NULL,
	vmid    INTEGER NOT NULL,
	run_id  TEXT NOT NULL,
	state   TEXT NOT NULL DEFAULT 'allocated'
);
CREATE UNIQUE INDEX IF NOT EXISTS vm_allocation_active ON vm_allocation (cluster, vmid) WHERE state <> 'released';

CREATE TABLE IF NOT EXISTS idempotency_key (
	actor        TEXT NOT NULL,
	project_id   TEXT NOT NULL,
	key          TEXT NOT NULL,
	request_hash TEXT NOT NULL,
	run_id       TEXT NOT NULL,
	created_at   INTEGER NOT NULL,
	expires_at   INTEGER NOT NULL,
	UNIQUE (actor, project_id, key)
);

CREATE TABLE IF NOT EXISTS users (
	id            TEXT PRIMARY KEY,
	name          TEXT NOT NULL UNIQUE,
	password_hash TEXT NOT NULL,
	org_role      TEXT NOT NULL,
	status        TEXT NOT NULL DEFAULT 'active',
	created_at    INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS sessions (
	id         TEXT PRIMARY KEY,
	user_id    TEXT NOT NULL,
	token_hash TEXT NOT NULL UNIQUE,
	csrf_hash  TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	last_seen  INTEGER NOT NULL,
	expires_at INTEGER NOT NULL,
	ua         TEXT NOT NULL DEFAULT '',
	ip         TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS sessions_user ON sessions (user_id);

CREATE TABLE IF NOT EXISTS tokens (
	id          TEXT PRIMARY KEY,
	project_id  TEXT NOT NULL,
	subject     TEXT NOT NULL,
	role        TEXT NOT NULL,
	secret_hash TEXT NOT NULL UNIQUE,
	created_at  INTEGER NOT NULL,
	expires_at  INTEGER NOT NULL,
	revoked_at  INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS projects (
	id   TEXT PRIMARY KEY,
	name TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS project_members (
	project_id TEXT NOT NULL,
	user_id    TEXT NOT NULL,
	role       TEXT NOT NULL,
	PRIMARY KEY (project_id, user_id)
);

CREATE TABLE IF NOT EXISTS clusters (
	id   TEXT PRIMARY KEY,
	node TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS ci_configs (
	project        TEXT NOT NULL,
	sha            TEXT NOT NULL,
	schema_version TEXT NOT NULL DEFAULT '',
	raw            BLOB NOT NULL,
	created_at     INTEGER NOT NULL,
	UNIQUE (project, sha)
);

CREATE TABLE IF NOT EXISTS source_snapshots (
	project     TEXT NOT NULL,
	tar_sha     TEXT NOT NULL,
	content_sha TEXT NOT NULL,
	actor       TEXT NOT NULL,
	size        INTEGER NOT NULL,
	created_at  INTEGER NOT NULL,
	UNIQUE (project, tar_sha)
);

CREATE TABLE IF NOT EXISTS audit_log (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	at          INTEGER NOT NULL,
	actor       TEXT NOT NULL,
	action      TEXT NOT NULL,
	target      TEXT NOT NULL,
	result      TEXT NOT NULL,
	detail_json TEXT NOT NULL DEFAULT '{}'
);

CREATE TRIGGER IF NOT EXISTS audit_log_no_update
BEFORE UPDATE ON audit_log
BEGIN
	SELECT RAISE(ABORT, 'audit_log is append-only');
END;

CREATE TRIGGER IF NOT EXISTS audit_log_no_delete
BEFORE DELETE ON audit_log
BEGIN
	SELECT RAISE(ABORT, 'audit_log is append-only');
END;
-- 热路径索引：worker 每轮轮询/提交合并/收敛、归档 GC 与审计查询都按这些键过滤；
-- 缺索引时 runs/audit_log 随历史增长全表扫（NextQueued、OverdueQueued、ActiveRunByKey、
-- QueuedFollowers、FollowersOf、NonTerminalRuns、UnfinishedForTarSHA、ListRuns、审计查询）。
CREATE INDEX IF NOT EXISTS runs_cluster_state ON runs (cluster, state, attached_to, deadline);
CREATE INDEX IF NOT EXISTS runs_state_created ON runs (state, created_at);
CREATE INDEX IF NOT EXISTS runs_project_prekey ON runs (project, pre_key, flags_json, created_at);
CREATE INDEX IF NOT EXISTS runs_attached_to ON runs (attached_to);
CREATE INDEX IF NOT EXISTS runs_tar_sha ON runs (tar_sha);
CREATE INDEX IF NOT EXISTS runs_project_created ON runs (project, created_at);
CREATE INDEX IF NOT EXISTS runs_created ON runs (created_at);
CREATE INDEX IF NOT EXISTS audit_log_action ON audit_log (action);
CREATE INDEX IF NOT EXISTS audit_log_target_action ON audit_log (target, action);
CREATE INDEX IF NOT EXISTS lease_kind_resource ON lease (kind, resource, epoch);
