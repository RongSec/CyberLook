-- SimHash 是 64 位无符号整数，约一半取值超过 BIGINT 上限（9.22e18）。
-- page_simhash/confirmed_simhash 原为 BIGINT：溢出的行 INSERT 直接报
-- integer out of range，而入库代码未检查错误 → 服务静默丢行
-- （干净环境验证抓到：识别成功但 services 0 行）。
-- 改 NUMERIC(20,0)：uint64 全域可存；比较/距离计算都在 Go 内存里做，不受影响。
ALTER TABLE services  ALTER COLUMN page_simhash      TYPE NUMERIC(20,0),
                      ALTER COLUMN confirmed_simhash TYPE NUMERIC(20,0);
ALTER TABLE assets    ALTER COLUMN confirmed_simhash TYPE NUMERIC(20,0);
