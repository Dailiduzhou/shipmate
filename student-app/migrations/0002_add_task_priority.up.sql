-- 0002_add_task_priority: 向后兼容 expand 示范（新增可空/带默认值列）。
-- 双版本约束（PR-CI N/N−1 兼容测试）：
--   * 老版本 N−1 代码不感知 priority，INSERT 走列默认 0；
--   * 新版本 N 代码读写 priority；
--   * 新增列必须带 DEFAULT 且不收紧非空——严禁 DROP/改类型（migration-lint 硬阻断）。
ALTER TABLE tasks
    ADD COLUMN priority SMALLINT NOT NULL DEFAULT 0;
