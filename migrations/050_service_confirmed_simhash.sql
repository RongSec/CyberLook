-- 端口级页面指纹基线：确认端口时同时记下当时的标题与 SimHash。
-- 「新变更」的判定改成双重证据（指纹 + 标题同义），只有标题时中英两种写法
-- 会互相被判成变更，线上实测 928 条假"新变更"。
ALTER TABLE services ADD COLUMN IF NOT EXISTS confirmed_simhash BIGINT NOT NULL DEFAULT 0;
