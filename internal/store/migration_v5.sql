-- v5：审计窗口查询（按 run 取最后事件时间）走 (run_id, at) 索引：
-- `SELECT run_id, max(at) FROM event GROUP BY run_id` 需要按 run 取 at 极值，
-- UNIQUE(run_id, epoch, seq) 只能帮到前缀。
CREATE INDEX IF NOT EXISTS event_run_at ON event(run_id, at);
