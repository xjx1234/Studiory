-- 000002：把历史手机号清洗成裸 11 位，与服务层 strutil.NormalizePhone、
-- PG 侧 000007_identity_canonical_phone 对齐。
--
-- 为什么单独成版本：mysql/000001 是合并后的初始快照，发布后又往文件尾追加过
-- admin_audit_logs 段（见 000001 末尾注释）——停在 version 1 的库不会重跑，追加
-- 内容静默失效。从本版本起 000001 冻结，任何改动一律新增版本号。
--
-- 执行顺序（与 PG 000007 相同）：
--   1. 只读预检（临时存储过程）：复刻完整清洗链，撞号时 SIGNAL 报出归一化后的
--      phone 与冲突 id，替代难以定位的 1062（phone 唯一键冲突）；
--   2. 三条幂等 UPDATE：去非数字 → 剥 0086 → 剥 86（仅当剩余部分匹配 1[3-9]\d{9}）。
--
-- 说明：
--   - 不需要 DELIMITER——那是 mysql 客户端的概念；迁移整文件经
--     CLIENT_MULTI_STATEMENTS 由服务端解析，存储过程 BEGIN...END 内的分号
--     由服务端语法正常消费；
--   - 迁移账号需要 CREATE ROUTINE 权限（GRANT ALL ON <db>.* 已包含）；
--   - 预检失败时迁移停在 dirty 状态，处理方式见 docs/deploy.md
--     「阻塞性迁移的前置检查」与「迁移失败处置」。

DROP PROCEDURE IF EXISTS tmp_assert_no_phone_collision;

CREATE PROCEDURE tmp_assert_no_phone_collision()
BEGIN
    DECLARE conflicts TEXT DEFAULT NULL;
    DECLARE msg TEXT DEFAULT NULL;

    SELECT GROUP_CONCAT(CONCAT(normalized, ' (ids: ', ids, ')')
                        ORDER BY normalized SEPARATOR '; ')
      INTO conflicts
      FROM (
            SELECT normalized,
                   GROUP_CONCAT(id ORDER BY created_at, id SEPARATOR ',') AS ids
              FROM (
                    SELECT id,
                           created_at,
                           CASE
                               WHEN d REGEXP '^0086(1[3-9][0-9]{9})$' THEN SUBSTRING(d, 5)
                               WHEN d REGEXP '^86(1[3-9][0-9]{9})$' THEN SUBSTRING(d, 3)
                               ELSE d
                           END AS normalized
                      FROM (
                            SELECT id,
                                   created_at,
                                   REGEXP_REPLACE(phone, '[^0-9]', '') AS d
                              FROM users
                             WHERE phone IS NOT NULL
                           ) digits
                   ) cleaned
             GROUP BY normalized
            HAVING COUNT(*) > 1
           ) dup;

    IF conflicts IS NOT NULL THEN
        -- SIGNAL 的 MESSAGE_TEXT 上限 128 字符；截断只影响冲突清单尾部，
        -- 「phone collision after normalization」前缀必须保留（升级测试按它断言）。
        SET msg = LEFT(CONCAT('migration 000002 aborted: phone collision after normalization -> ', conflicts), 128);
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = msg;
    END IF;
END;

CALL tmp_assert_no_phone_collision();

DROP PROCEDURE tmp_assert_no_phone_collision;

-- 1) 去掉分隔符/空格等非数字字符（幂等：只剩纯数字时不再匹配）。
UPDATE users
SET phone = REGEXP_REPLACE(phone, '[^0-9]', '')
WHERE phone IS NOT NULL AND REGEXP_LIKE(phone, '[^0-9]');

-- 2) 剥掉 0086 国家码（仅当剩余部分仍是中国大陆手机号，避免误改其他国家号码）。
UPDATE users
SET phone = SUBSTRING(phone, 5)
WHERE REGEXP_LIKE(phone, '^0086(1[3-9][0-9]{9})$');

-- 3) 剥掉 86 国家码（同上）。
UPDATE users
SET phone = SUBSTRING(phone, 3)
WHERE REGEXP_LIKE(phone, '^86(1[3-9][0-9]{9})$');
