#!/usr/bin/env bash
# 只操作临时 Git 仓库，不创建当前项目的标签或提交。
set -euo pipefail
checker=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/check_migrations_immutable.sh
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_COMMON_DIR MIGRATIONS_BASE_SHA MIGRATIONS_BASELINE_BOOTSTRAP
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
cd "$work"
git init -q
git config user.name 'Migration fixture'
git config user.email 'fixture@example.invalid'

commit() {
  git add -A
  git commit -qm "$1"
}
reject() {
  local expected=$1 output
  if output=$(bash "$checker" 2>&1); then
    echo "应拒绝 $expected，但检查通过" >&2
    exit 1
  fi
  if [[ $output != *"$expected"* ]]; then
    printf '未按预期拒绝 %s：\n%s\n' "$expected" "$output" >&2
    exit 1
  fi
}

root=backend/migrations
mkdir -p "$root/mysql"
for version in 000001 000002 000003; do
  for dir in "$root" "$root/mysql"; do
    for direction in up down; do
      echo 'SELECT 1;' > "$dir/${version}_example.$direction.sql"
    done
  done
  commit "add $version"
  case $version in
    000001)
      reject '缺少 migrations-baseline-'
      MIGRATIONS_BASELINE_BOOTSTRAP=1 bash "$checker" >/dev/null
      git tag -a migrations-baseline-01 -m first
      ;;
    000002)
      bash "$checker"
      git tag migrations-baseline-02
      ;;
  esac
done
base=$(git rev-parse HEAD)
# 允许新版本和同目录非 SQL 工具演进。
echo 'package migrations' > "$root/embed.go"
commit 'add helper'
echo '// helper' >> "$root/embed.go"
commit 'update helper'
MIGRATIONS_BASE_SHA=$base bash "$checker"
MIGRATIONS_BASE_SHA=invalid reject '完整提交 ID'
MIGRATIONS_BASE_SHA=0000000000000000000000000000000000000000 reject '事件基准不可达'

# 每个变体都从同一干净提交出发，避免第一处差异掩盖之后的断言。
clean=$(git rev-parse HEAD)
for version in 000001 000002 000003; do
  for dir in "$root" "$root/mysql"; do
    for direction in up down; do
      file="$dir/${version}_example.$direction.sql"
      for change in edit delete rename; do
        git checkout -q --detach "$clean"
        case $change in
          edit) echo '-- changed' >> "$file" ;;
          delete) git rm -q -- "$file" ;;
          rename) git mv "$file" "$file.renamed.sql" ;;
        esac
        commit "$change $file"
        if [[ $version == 000003 ]]; then
          # 尚未打发布标签，事件基准也必须跨过中间提交保护已合入的 SQL。
          MIGRATIONS_BASE_SHA=$base reject "$file"
        else
          reject "$file"
        fi
      done
    done
  done
done

git checkout -q --detach "$clean"
echo '-- changed' >> "$root/000002_example.up.sql"
commit 'new tag cannot hide changes to older snapshots'
git tag migrations-baseline-03
reject 'migrations-baseline-02'
# 不可达的快照不能污染别的分支；但全部不可达时禁止使用首次接入开关。
git checkout -q --detach "$clean"
bash "$checker"
git checkout -q --orphan independent
git commit -qm 'independent root'
MIGRATIONS_BASELINE_BOOTSTRAP=1 reject '没有可达'
echo '迁移保护回归通过：双引擎、双向 SQL、多版本标签、事件基准及异常分支。'
