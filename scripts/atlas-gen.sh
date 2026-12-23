#!/usr/bin/env bash
# 按声明式 schema 生成下一个 golang-migrate 版本迁移（up/down 双向由 atlas schema diff 得出）。
#
# 用法：NAME=<slug> DB_DRIVER=<postgres|mysql> bash scripts/atlas-gen.sh
# 前置：目标库已用 golang-migrate 迁到 HEAD（先 make migrate-up [DB_DRIVER=mysql]），
#       并已编辑 backend/schema/ 中的声明。
#
# 依赖：atlas（版本以 .github/workflows/migrations.yml 的 ATLAS_VERSION 为准）；
# 连接串可用 PG_URL / PG_DEV_URL / MYSQL_URL / MYSQL_DEV_URL 覆盖。
# 注意：MYSQL_URL 是 Atlas 的 host:port 形式（mysql://user:pass@host:port/db），不是 Go driver
# 的 DATABASE_URL 形式；tcp(host:port) 会让 Atlas 的 url 解析报 invalid port（v1.4.0 实测）。
#
# 生成的文件按仓库顺序编号约定命名（下一六位序号），提交前请人工评审内容。
set -euo pipefail

cd "$(git rev-parse --show-toplevel)"

DB_DRIVER=${DB_DRIVER:-postgres}
NAME=${NAME:?用法: NAME=<slug> DB_DRIVER=<postgres|mysql> bash scripts/atlas-gen.sh}
case "$NAME" in
  *[!a-z0-9_]*) echo "ERROR: NAME 只允许小写字母、数字与下划线" >&2; exit 1 ;;
esac

case "$DB_DRIVER" in
  postgres)
    DIR=backend/migrations
    SCHEMA=backend/schema/postgres.sql
    EXCLUDE='public.schema_migrations'
    URL=${PG_URL:-postgres://postgres:password@localhost:5432/app?sslmode=disable}
    DEV_URL=${PG_DEV_URL:-postgres://postgres:password@localhost:5432/dev?sslmode=disable}
    ;;
  mysql)
    DIR=backend/migrations/mysql
    SCHEMA=backend/schema/mysql.sql
    EXCLUDE='schema_migrations'
    URL=${MYSQL_URL:-mysql://root:password@localhost:3306/app}
    DEV_URL=${MYSQL_DEV_URL:-mysql://root:password@localhost:3306/dev}
    ;;
  *) echo "ERROR: 未知 DB_DRIVER=$DB_DRIVER（支持 postgres / mysql）" >&2; exit 1 ;;
esac

command -v atlas >/dev/null 2>&1 || {
  echo "ERROR: atlas 不在 PATH；版本以 .github/workflows/migrations.yml 的 ATLAS_VERSION 为准。" >&2
  exit 1
}

ci_atlas_version=$(sed -n 's/^[[:space:]]*ATLAS_VERSION:[[:space:]]*//p' .github/workflows/migrations.yml 2>/dev/null | head -1)
local_atlas_version=$(atlas version 2>/dev/null | grep -oE 'v[0-9]+\.[0-9]+\.[0-9]+' | head -1 || true)
if [ -n "$ci_atlas_version" ] && [ -n "$local_atlas_version" ] && [ "$local_atlas_version" != "$ci_atlas_version" ]; then
  echo "WARN: 本地 atlas ${local_atlas_version} 与 CI ATLAS_VERSION ${ci_atlas_version} 不一致，生成结果请在评审时留意。" >&2
fi

# 分方言只扫描本层迁移，按十进制比较序号（含前导零），不解析 ls 输出。
latest=0
for file in "$DIR"/*.sql; do
  [[ -f $file && ${file##*/} =~ ^([0-9]+)_ ]] || continue
  version=$((10#${BASH_REMATCH[1]}))
  if (( version > latest )); then latest=$version; fi
done
next=$(printf '%06d' "$((latest + 1))")

up=$(atlas schema diff --from "$URL" --to "file://$PWD/$SCHEMA" --dev-url "$DEV_URL" --exclude "$EXCLUDE")
down=$(atlas schema diff --from "file://$PWD/$SCHEMA" --to "$URL" --dev-url "$DEV_URL" --exclude "$EXCLUDE")

if grep -Fq 'no changes to be made' <<< "$up"; then
  echo "无结构变化：声明式 schema 与迁移链已同步，未生成文件。" >&2
  exit 1
fi
if grep -Fq 'no changes to be made' <<< "$down"; then
  echo "ERROR: up 有变化但 down 为空，无法自动生成可回滚迁移；请检查声明差异后手写 down。" >&2
  exit 1
fi

upfile="$DIR/${next}_${NAME}.up.sql"
downfile="$DIR/${next}_${NAME}.down.sql"
# 本脚本是唯一可能改写历史迁移的入口：目标已存在即拒绝。检查贴近写入，
# 写入本身再用 noclobber（O_EXCL）兜住检查与写入之间的并发窗口。
for f in "$upfile" "$downfile"; do
  if [ -e "$f" ]; then
    echo "ERROR: $f 已存在，拒绝覆盖（已发布的迁移不可修改）；请检查序号计算或更换 NAME。" >&2
    exit 1
  fi
done
set -o noclobber
printf '%s\n' "$up" > "$upfile" || { echo "ERROR: 写入 $upfile 失败（文件可能被并发进程创建）" >&2; exit 1; }
printf '%s\n' "$down" > "$downfile" || { echo "ERROR: 写入 $downfile 失败（文件可能被并发进程创建）" >&2; exit 1; }
set +o noclobber
echo "已生成: $upfile"
echo "已生成: $downfile"
echo "下一步：人工评审内容 → 提交 → CI 的 drift job 会校验声明与迁移链一致。"
