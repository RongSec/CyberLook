-- 053：执行质量修复（可重复执行，服务每次启动都会重跑全部迁移）

-- 1) 活跃/睡眠结算幂等键：task_id → 执行轮次 task_runs.id
--    同一任务定时重跑时，旧逻辑用 host_states.last_task_id == task_id 判「已结算」，
--    首轮写完之后所有重跑的收尾结算都被跳过（活跃度冻结在 12-01）。
ALTER TABLE host_states ADD COLUMN IF NOT EXISTS last_run_id      BIGINT NOT NULL DEFAULT 0;
ALTER TABLE services    ADD COLUMN IF NOT EXISTS last_miss_run_id BIGINT NOT NULL DEFAULT 0;

-- 2) scan_snapshots 口径是「每个任务×每个 IP 一条」（IP 历史页按它画趋势），
--    但入库路径每批结果都 INSERT 一条，实测 85034 行只覆盖 1823 个 (task, ip)。
--    先按 (task_id, ip) 只留 id 最大（最新）的一条去重，再建唯一索引兜底。
DELETE FROM scan_snapshots a
USING scan_snapshots b
WHERE a.task_id = b.task_id AND a.ip = b.ip AND a.id < b.id;
CREATE UNIQUE INDEX IF NOT EXISTS idx_scan_snapshots_task_ip ON scan_snapshots(task_id, ip);