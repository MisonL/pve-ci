-- v4：建令牌幂等。POST /v1/projects/{id}/tokens 此前每次调用都铸一枚新 PAT，
-- 重试（超时后客户端重投）会留下多枚有效凭据。按（actor, project, key）记录签发，
-- 同一 key 重放返回 409 而不是再铸一枚。
CREATE TABLE IF NOT EXISTS token_issue (
	actor      TEXT NOT NULL,
	project_id TEXT NOT NULL,
	key        TEXT NOT NULL,
	token_id   TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (actor, project_id, key)
);
