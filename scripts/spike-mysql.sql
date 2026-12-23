-- T3-1 MySQL 方言探针（可回放）：验证 bunstore/mysqldialect 依赖的服务端语义。
-- 结论与证据登记于 docs/archive/db-migration-todos.md（T3-1）与 docs/db-raw-sql-ledger.md（方言相关表）。
--
-- 用法（任意 MySQL 8.x，只需普通 DML 权限；库名 spike_mysql 自建自删，不触碰其他 schema）：
--   mysql --default-character-set=utf8mb4 -h127.0.0.1 -u root < scripts/spike-mysql.sql
--
-- 判定：每条断言的期望值写在语句组之前；输出逐条对照即 pass/fail。
-- 布局约束：mysql 客户端会把独立注释行作为独立语句发送，服务端据此把会话 ROW_COUNT()
-- 重置为 0——因此断言 ROW_COUNT() 的语句必须紧贴其写入语句，中间不得夹注释行。
-- 覆盖四项：sql_mode 前置、客户端/零值 UUID、no-op UPDATE（changed-rows）、
-- 排序规则语义差（ci accent/PAD、_bin 大小写）；JSON 字面量为 bun AppendJSON 的实际生成形态。

CREATE DATABASE IF NOT EXISTS spike_mysql CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci;
USE spike_mysql;

-- 0) sql_mode 前置：mysqldialect.AppendJSON/AppendString 的转义依赖默认反斜杠转义。
--    含 NO_BACKSLASH_ESCAPES 时 T3-2 的工厂校验必须 fail-fast，本脚本其余项也不可信。
-- 期望：PASS
SELECT IF(@@sql_mode LIKE '%NO_BACKSLASH_ESCAPES%', 'FAIL', 'PASS') AS sql_mode_gate;

-- 列型/排序规则镜像 backend/migrations/mysql 的 HEAD（CHAR(36) 主键、DATETIME(6) 默认、
-- ci 身份列 vs _bin 敏感列）。
CREATE TABLE users (
    id            CHAR(36) NOT NULL PRIMARY KEY,
    phone         VARCHAR(20) NULL UNIQUE,
    email         VARCHAR(255) NULL UNIQUE,
    password_hash VARCHAR(255) NULL,
    nickname      VARCHAR(100) NOT NULL DEFAULT '',
    role          VARCHAR(20) NOT NULL DEFAULT 'user',
    created_at    DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at    DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
ALTER TABLE users MODIFY password_hash VARCHAR(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NULL;
ALTER TABLE users MODIFY role VARCHAR(20) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL DEFAULT 'user';

CREATE TABLE todos (
    id         CHAR(36) NOT NULL PRIMARY KEY,
    user_id    CHAR(36) NOT NULL,
    title      VARCHAR(200) NOT NULL,
    done       BOOLEAN NOT NULL DEFAULT FALSE,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

CREATE TABLE admin_audit_logs (
    id           CHAR(36) NOT NULL PRIMARY KEY,
    action       VARCHAR(64) NOT NULL,
    before_value JSON NULL,
    created_at   DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

-- 1) 客户端 UUID：bun 内联的字面量就是 uuid 文本，CHAR(36) 原样存取。期望：1
INSERT INTO users (id, phone, email, password_hash, nickname, role)
VALUES ('0f3a6c1e-8a43-4b0e-9a51-2c7d9e6f4a10', '13900000001', 'probe@example.com', 'hash', 'Probe', 'user');
SELECT id = '0f3a6c1e-8a43-4b0e-9a51-2c7d9e6f4a10' AS uuid_roundtrip FROM users WHERE phone = '13900000001';

-- 零值 UUID：库不拒绝全零主键（静默落库）→ 不变量在构造侧 uuid.New()。期望：1
INSERT INTO users (id, phone) VALUES ('00000000-0000-0000-0000-000000000000', '13900000002');
SELECT COUNT(*) AS zero_uuid_stored FROM users WHERE id = '00000000-0000-0000-0000-000000000000';

-- 2) changed-rows 语义：MySQL RowsAffected（= ROW_COUNT()）是「实际变更行数」，
--    值未变化返回 0，但行仍存在 → 生产写路径必须 Exec 后回查，不能拿 RowsAffected 判 not found。
--    期望：首更（真实变更）1，随后同值更新 0，行仍在 1。
INSERT INTO todos (id, user_id, title) VALUES ('a1b2c3d4-0000-4000-8000-000000000001', '0f3a6c1e-8a43-4b0e-9a51-2c7d9e6f4a10', 'x');
UPDATE todos SET title = 'y' WHERE id = 'a1b2c3d4-0000-4000-8000-000000000001';
SELECT ROW_COUNT() AS changed_update_rows;
UPDATE todos SET title = 'y' WHERE id = 'a1b2c3d4-0000-4000-8000-000000000001';
SELECT ROW_COUNT() AS noop_update_rows;
SELECT COUNT(*) AS noop_row_exists FROM todos WHERE id = 'a1b2c3d4-0000-4000-8000-000000000001';

-- DATETIME(6) 默认 CURRENT_TIMESTAMP(6)：2ms 间隔后 µs 级推进。期望：1
DO SLEEP(0.002);
UPDATE todos SET updated_at = CURRENT_TIMESTAMP(6) WHERE id = 'a1b2c3d4-0000-4000-8000-000000000001';
SELECT (TIMESTAMPDIFF(MICROSECOND, created_at, updated_at) > 0) AS updated_at_us_advances
FROM todos WHERE id = 'a1b2c3d4-0000-4000-8000-000000000001';

-- 3) JSON：以下字面量即 bun AppendJSON 的生成形态（单引号双写、反斜杠双写）。
--    Go 值 it's → JSON 文本 {"k":"it's"} → SQL 字面量 '{"k":"it''s"}'。期望：1
INSERT INTO admin_audit_logs (id, action, before_value)
VALUES ('b1b2c3d4-0000-4000-8000-000000000001', 'probe.quote', '{"k":"it''s"}');
SELECT JSON_UNQUOTE(JSON_EXTRACT(before_value, '$.k')) = 'it''s' AS json_quote_roundtrip
FROM admin_audit_logs WHERE id = 'b1b2c3d4-0000-4000-8000-000000000001';

--    Go 值 a\b → JSON 文本 {"k":"a\\b"} → SQL 字面量 '{"k":"a\\\\b"}'。期望：1
INSERT INTO admin_audit_logs (id, action, before_value)
VALUES ('b1b2c3d4-0000-4000-8000-000000000002', 'probe.backslash', '{"k":"a\\\\b"}');
SELECT HEX(JSON_UNQUOTE(JSON_EXTRACT(before_value, '$.k'))) = HEX('a\\b') AS json_backslash_roundtrip
FROM admin_audit_logs WHERE id = 'b1b2c3d4-0000-4000-8000-000000000002';

--    Go 值 a<NUL>b → JSON 文本 {"k":"a\u0000b"}（JSON 层转义）→ SQL 字面量 '{"k":"a\\u0000b"}'。期望：1
INSERT INTO admin_audit_logs (id, action, before_value)
VALUES ('b1b2c3d4-0000-4000-8000-000000000003', 'probe.nul', '{"k":"a\\u0000b"}');
SELECT HEX(JSON_UNQUOTE(JSON_EXTRACT(before_value, '$.k'))) = '610062' AS json_nul_roundtrip
FROM admin_audit_logs WHERE id = 'b1b2c3d4-0000-4000-8000-000000000003';

-- nil map 经 encodeAuditValues 落 JSON 文本 null。期望：JSON_TYPE=NULL、is_sql_null=0
INSERT INTO admin_audit_logs (id, action, before_value)
VALUES ('b1b2c3d4-0000-4000-8000-000000000004', 'probe.json_null', 'null');
SELECT JSON_TYPE(before_value) AS json_null_type, before_value IS NULL AS is_sql_null
FROM admin_audit_logs WHERE id = 'b1b2c3d4-0000-4000-8000-000000000004';

-- 4) 排序规则语义差（legacy 既有行为；T3-2 决策：保留 ci 口径）。
--    utf8mb4_unicode_ci = accent-insensitive + PAD SPACE，均比 PG lower() 更宽。
--    é 与 e 视为同一字母。期望：1（PG lower(email)=lower(?) 认为两者不同）
SELECT ('josé@x.com' COLLATE utf8mb4_unicode_ci) = ('jose@x.com' COLLATE utf8mb4_unicode_ci) AS ci_accent_eq;
--    LIKE 同口径折叠重音。期望：1（PG ILIKE 不会）
SELECT ('josé' COLLATE utf8mb4_unicode_ci) LIKE ('jose' COLLATE utf8mb4_unicode_ci) AS ci_like_accent;
--    PAD SPACE：尾随空格被忽略。期望：1（PG text = 不忽略）
SELECT ('a@x.com ' COLLATE utf8mb4_unicode_ci) = ('a@x.com' COLLATE utf8mb4_unicode_ci) AS ci_trailing_space_eq;

-- 唯一索引因此比 PG 更严：insert josé 后 insert jose 撞 email unique。
-- 期望：两条 INSERT IGNORE 中第二条被判重（ROW_COUNT=0；MySQL 会 1062，PG 允许两者共存）。
INSERT IGNORE INTO users (id, email) VALUES ('c1b2c3d4-0000-4000-8000-000000000001', 'josé@x.com');
INSERT IGNORE INTO users (id, email) VALUES ('c1b2c3d4-0000-4000-8000-000000000002', 'jose@x.com');
SELECT ROW_COUNT() AS accent_unique_conflict_ignored;

--    utf8mb4_bin = 大小写/字节敏感。期望：0
SELECT ('ABC' COLLATE utf8mb4_bin) = ('abc' COLLATE utf8mb4_bin) AS bin_case_eq;
--    utf8mb4_bin 仍是 PAD SPACE：尾随空格同样被忽略。期望：1
SELECT ('a ' COLLATE utf8mb4_bin) = ('a' COLLATE utf8mb4_bin) AS bin_trailing_space_eq;

DROP DATABASE spike_mysql;
