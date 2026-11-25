-- 初始 Schema：仅新增对象，符合 expand-only 约束
CREATE TABLE IF NOT EXISTS smoke_probes (
    probe_id   TEXT PRIMARY KEY,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
