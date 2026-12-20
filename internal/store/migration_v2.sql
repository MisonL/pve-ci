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
