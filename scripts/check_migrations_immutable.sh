#!/usr/bin/env bash
# 校验 HEAD 中的历史 SQL，不读取工作区。每个可达发布快照独立生效；
# PR / 默认分支推送还要对比事件基准，覆盖上次发布后已合入但未打标签的迁移。
# 历史升级回放的起点由 migration_upgrade_test.sh 独立选择。
set -euo pipefail

cd "$(git rev-parse --show-toplevel)"

fail() {
  echo "ERROR: $*" >&2
  exit 1
}

check_snapshot() {
  local ref=$1 changes
  # --no-renames 把移动拆成删除 + 新增；小写 a 仅排除新增。Git 错误不能当作空 diff。
  changes=$(git diff --no-renames --name-status --diff-filter=a "$ref" HEAD -- \
    ':(glob)backend/migrations/**/*.sql') || fail "无法比对迁移快照 $ref"
  if [[ -n $changes ]]; then
    printf 'ERROR: 相对于 %s，以下历史迁移被修改、删除或重命名：\n%s\n' "$ref" "$changes" >&2
    fail '请恢复原 SQL，用新版本迁移修正；dirty 状态先按 docs/deploy.md 处置。'
  fi
  echo "OK: $ref 中已有的迁移 SQL 均未改变。"
}

shallow=$(git rev-parse --is-shallow-repository)
[[ $shallow == false ]] || fail '需要完整历史与标签，请使用 fetch-depth: 0 或 git fetch --unshallow --tags。'

# 用事件提供的完整提交 ID，不用检出后可能已指向 HEAD 的 origin/main。
if [[ -n ${MIGRATIONS_BASE_SHA:-} ]]; then
  [[ $MIGRATIONS_BASE_SHA =~ ^([0-9a-f]{40}|[0-9a-f]{64})$ ]] || fail 'MIGRATIONS_BASE_SHA 必须是完整提交 ID。'
  git merge-base --is-ancestor "$MIGRATIONS_BASE_SHA" HEAD || fail '事件基准不可达，请检查历史或变基后重试。'
  check_snapshot "$MIGRATIONS_BASE_SHA"
fi

# 只选 HEAD 的祖先，不把其他发布分支的独有迁移误判为删除。
pattern='refs/tags/migrations-baseline-*'
refs=$(git for-each-ref --merged=HEAD --format='%(refname)' "$pattern")
if [[ -z $refs ]]; then
  any=$(git for-each-ref --count=1 --format='%(refname)' "$pattern")
  [[ -z $any ]] || fail '没有可达的 migrations-baseline-* 标签，请合并对应发布历史。'
  if [[ ${MIGRATIONS_BASELINE_BOOTSTRAP:-0} == 1 ]]; then
    echo '::warning::首次接入暂时跳过标签检查；请立即创建并推送 migrations-baseline-* 标签，然后移除此开关。'
    exit 0
  fi
  fail '缺少 migrations-baseline-* 标签，请获取完整标签或按 docs/deploy.md 首次接入。'
fi
while IFS= read -r ref; do
  check_snapshot "$ref"
done <<< "$refs"
