-- 000003：把历史邮箱清洗成 lower(trim(...))，与 PG 000005 的口径对齐。
--
-- 为什么需要：PG 000005 已把历史邮箱按 lower(btrim(email)) 清洗干净；MySQL
-- 侧一直没有对应迁移。MySQL 的 utf8mb4_unicode_ci 只兜住「大小写不敏感」和
-- 行尾空格（PAD SPACE），行首空格与存储形态仍是脏的——服务层归一化后的查询
-- 命中不了这类存量行，而同一条记录在 PG 上能登录。结构对齐检查看不到这类
-- 差异（两边都有 email 唯一约束），只能靠数据清洗 + 行为断言兜住。
--
-- 执行顺序：
--   1. 只读预检（存储过程）：复刻完整清洗链，撞号时直接报出归一化后的 email
--      与冲突 id，替代难以定位的 1062（Duplicate entry）；
--   2. 一条幂等 UPDATE：按 BINARY 逐字节清理。ci 排序规则下 WHERE 会把
--      「仅大小写不同」的行判为相等而漏掉，存储形态就永远不归一。
--
-- 与 PG 000005 的差异：MySQL 不需要 lower(email) 表达式唯一索引——
-- utf8mb4_unicode_ci 的 UNIQUE(email) 语义等价，且唯一索引本就允许多行 NULL。
--
-- 预检失败时迁移会停在 dirty 状态，处理方式见 docs/deploy.md
-- 「阻塞性迁移的前置检查」与「迁移失败处置」。

DROP PROCEDURE IF EXISTS tmp_assert_no_email_collision;
CREATE PROCEDURE tmp_assert_no_email_collision()
BEGIN
    DECLARE conflicts TEXT DEFAULT NULL;
    DECLARE msg TEXT DEFAULT NULL;

    SELECT GROUP_CONCAT(CONCAT(normalized, ' (ids: ', ids, ')') ORDER BY normalized SEPARATOR '; ')
      INTO conflicts
      FROM (SELECT normalized,
                   GROUP_CONCAT(id ORDER BY created_at, id SEPARATOR ',') AS ids
              FROM (SELECT id, created_at, LOWER(TRIM(email)) AS normalized
                      FROM users
                     WHERE email IS NOT NULL) cleaned
             GROUP BY normalized
            HAVING COUNT(*) > 1) dup;

    IF conflicts IS NOT NULL THEN
        SET msg = LEFT(CONCAT('migration 000003 aborted: email collision after normalization -> ', conflicts), 128);
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = msg;
    END IF;
END;
CALL tmp_assert_no_email_collision();
DROP PROCEDURE tmp_assert_no_email_collision;

UPDATE users
SET email = LOWER(TRIM(email))
WHERE email IS NOT NULL AND BINARY email <> BINARY LOWER(TRIM(email));
