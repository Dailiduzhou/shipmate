-- agent_sessions：编排会话记录（State.to_record 的原始 JSON），按 session_id 读写。
-- 由库属主在平台可访问的库上一次性执行；运行时账号只需该表的 SELECT / INSERT / UPDATE。
CREATE TABLE IF NOT EXISTS agent_sessions (
    session_id  text        PRIMARY KEY,
    record      json        NOT NULL,
    updated_at  timestamptz NOT NULL DEFAULT now()
);
