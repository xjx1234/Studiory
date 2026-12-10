#!/usr/bin/env bash
# 声明式 schema 漂移检查：真实 golang-migrate 回放后的库 ↔ backend/schema/<dialect>.sql。
#
# 前置：两个目标库都已用 golang-migrate 迁到 HEAD（CI 的 drift job 会先跑 migrate up；
# 本地先 make migrate-up / make migrate-up DB_DRIVER=mysql）。
#
# 依赖：atlas（版本以 .github/workflows/migrations.yml 的 ATLAS_VERSION 为准，
# 本地版本不一致时本脚本会警告——漂移判定依赖固定输出文案）。
# 连接串可用 PG_URL / PG_DEV_URL / MYSQL_URL / MYSQL_DEV_URL 覆盖，默认取 docker-compose 的口径。
# 注意：MYSQL_URL 是 Atlas 的 host:port 形式（mysql://user:pass@host:port/db），不是 Go driver
# 的 DATABASE_URL 形式；tcp(host:port) 会让 Atlas 的 url 解析报 invalid port（v1.4.0 实测）。
#
# 为什么不是 atlas migrate diff：Atlas 对 golang-migrate 目录的回放按分号拆分语句，
# 含临时存储过程的 MySQL 迁移会被拆坏（v1.4.0 实测）；因此以真实执行引擎的回放结果为准，
# 不引入 atlas.sum——迁移不可变仍由 scripts/check_migrations_immutable.sh 的 tag 闸门保证。
set -euo pipefail

cd "$(git rev-parse --show-toplevel)"

PG_URL=${PG_URL:-postgres://postgres:password@localhost:5432/app?sslmode=disable}
PG_DEV_URL=${PG_DEV_URL:-postgres://postgres:password@localhost:5432/dev?sslmode=disable}
MYSQL_URL=${MYSQL_URL:-mysql://root:password@localhost:3306/app}
MYSQL_DEV_URL=${MYSQL_DEV_URL:-mysql://root:password@localhost:3306/dev}

command -v atlas >/dev/null 2>&1 || {
  echo "ERROR: atlas 不在 PATH；版本以 .github/workflows/migrations.yml 的 ATLAS_VERSION 为准。" >&2
  exit 1
}

# 本地 atlas 与 CI 钉扎版本不一致时警告：下面的判定依赖 "no changes to be made" 文案契约，
# 版本漂移可能导致误报/漏报，先核对版本再排查漂移。
ci_atlas_version=$(sed -n 's/^[[:space:]]*ATLAS_VERSION:[[:space:]]*//p' .github/workflows/migrations.yml 2>/dev/null | head -1)
local_atlas_version=$(atlas version 2>/dev/null | grep -oE 'v[0-9]+\.[0-9]+\.[0-9]+' | head -1 || true)
if [ -n "$ci_atlas_version" ] && [ -n "$local_atlas_version" ] && [ "$local_atlas_version" != "$ci_atlas_version" ]; then
  echo "WARN: 本地 atlas ${local_atlas_version} 与 CI ATLAS_VERSION ${ci_atlas_version} 不一致；若出现意外漂移输出，先核对版本。" >&2
fi

# atlas schema diff 的退出码恒为 0（有差异时输出变更语句），只能按输出判定。
# 同步时的文案 "no changes to be made" 属于固定版本 Atlas 的输出契约；
# 升级 ATLAS_VERSION 后若本脚本误报/漏报，先核对这一行。
check() {
  local name=$1 from=$2 to=$3 dev=$4 exclude=$5 out
  if ! out=$(atlas schema diff --from "$from" --to "$to" --dev-url "$dev" --exclude "$exclude" 2>&1); then
    echo "ERROR: [$name] atlas schema diff 执行失败：" >&2
    printf '%s\n' "$out" >&2
    exit 1
  fi
  if printf '%s' "$out" | grep -q 'no changes to be made'; then
    echo "OK: [$name] 迁移链与声明式 schema 同步"
    return 0
  fi
  echo "ERROR: [$name] 迁移链与声明式 schema 存在漂移（下列语句是把库改到声明所需的变更）：" >&2
  echo "（带 [警告] 前缀的行是 Atlas 诊断信息，不构成漂移；无 SQL 语句且仅剩警告时优先怀疑版本或连接问题）" >&2
  printf '%s\n' "$out" | sed -e 's/^Warning:/[警告] Warning:/' -e 's/^warning:/[警告] warning:/' >&2
  cat >&2 <<'EOF'
修复方式：
  - 期望结构变化：先编辑 backend/schema/ 中的声明，再运行
    make schema-gen NAME=<slug> DB_DRIVER=<postgres|mysql> 生成下一个版本迁移；
  - 手写迁移含结构变更：把同样的结构同步进 backend/schema/ 中的声明；
  - 纯数据迁移无需改动声明（回放后结构不变，本检查自然通过）。
EOF
  exit 1
}

check postgres "$PG_URL" "file://$PWD/backend/schema/postgres.sql" "$PG_DEV_URL" 'public.schema_migrations'
check mysql "$MYSQL_URL" "file://$PWD/backend/schema/mysql.sql" "$MYSQL_DEV_URL" 'schema_migrations'
