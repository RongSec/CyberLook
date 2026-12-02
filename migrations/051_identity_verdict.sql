-- 「同系统判定」的模型仲裁结论：
--   same    = 模型判定前后两个名字指同一套系统（已自动沿用旧标题，不再打扰）
--   diff    = 模型判定确实换了系统（留在待处置，人工核对）
--   unclear = 信息不足（留在待处置）
-- 判定给出后标题再变化会重置为空，等待下一轮仲裁。
ALTER TABLE services ADD COLUMN IF NOT EXISTS identity_verdict TEXT NOT NULL DEFAULT '';
ALTER TABLE services ADD COLUMN IF NOT EXISTS identity_verdict_note TEXT NOT NULL DEFAULT '';
ALTER TABLE services ADD COLUMN IF NOT EXISTS identity_checked_at TIMESTAMPTZ NULL;
