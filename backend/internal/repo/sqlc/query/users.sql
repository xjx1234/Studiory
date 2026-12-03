-- name: GetUserByID :one
SELECT *
FROM users
WHERE id = $1
LIMIT 1;

-- name: GetUserByPhone :one
SELECT *
FROM users
WHERE phone = $1
LIMIT 1;

-- name: GetUserByEmail :one
-- 与 000005 的 lower(email) 唯一索引、MySQL 的 utf8mb4_unicode_ci 对齐：
-- 邮箱是大小写不敏感标识，查询也必须用 lower() 归一，不能依赖调用方一定传小写。
SELECT *
FROM users
WHERE lower(email) = lower(sqlc.arg(email))
LIMIT 1;

-- name: CreateUser :one
INSERT INTO users (phone, email, password_hash, nickname, avatar, role)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING *;

-- name: UpdateUserPassword :one
UPDATE users
SET password_hash = $2,
    updated_at = now()
WHERE id = $1
RETURNING *;

-- name: UpdateUserPasswordIfUnchanged :execrows
-- 仅当库内 hash 仍是 expected（$3）时才写入：登录时的 bcrypt 升级用它做 CAS，
-- 避免并发的改密被这次「旧密码的 rehash」覆盖回去。
UPDATE users
SET password_hash = $2,
    updated_at = now()
WHERE id = $1
  AND password_hash = $3;

-- name: UpdateUserProfile :one
UPDATE users
SET nickname = $2,
    avatar = $3,
    updated_at = now()
WHERE id = $1
RETURNING *;

-- name: UpdateUserRole :one
-- “最后一个管理员”守卫在 repo 层完成：UpdateRole 先锁定全部 active admin 行，
-- 再根据当前 active admin 数量决定是否放行。这里只做普通更新。
UPDATE users
SET role = $2,
    updated_at = now()
WHERE id = $1
RETURNING *;

-- name: UpdateUserStatus :one
-- 守卫同样在 repo 层完成，见 UpdateUserRole 的说明。
UPDATE users
SET status = $2,
    updated_at = now()
WHERE id = $1
RETURNING *;

-- name: ListUsers :many
SELECT *
FROM users
WHERE (@keyword::text = ''
       OR phone ILIKE '%' || @keyword || '%'
       OR email ILIKE '%' || @keyword || '%'
       OR nickname ILIKE '%' || @keyword || '%')
  AND (@status::text = '' OR status = @status::text)
ORDER BY created_at DESC
LIMIT @limit_count OFFSET @offset_count;

-- name: CountUsers :one
SELECT COUNT(*)::bigint
FROM users
WHERE (@keyword::text = ''
       OR phone ILIKE '%' || @keyword || '%'
       OR email ILIKE '%' || @keyword || '%'
       OR nickname ILIKE '%' || @keyword || '%')
  AND (@status::text = '' OR status = @status::text);

