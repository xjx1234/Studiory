#!/usr/bin/env bash
# 生成一个新业务模块的完整竖切片：migration → 声明式 schema → repo/bunstore →
# service → http → OpenAPI 契约 → 单元/集成/E2E 测试，并把模块接线到 app 与测试路由。
#
# 用法：make new-module NAME=order  或  bash scripts/new-module.sh order
# 约定：NAME 是单个小写字母开头的单数词 [a-z][a-z0-9]*；auth/user/todo/admin 等
# 已有模块名会被拒绝；表名、路由、类型名按简单英语复数规则推导（见脚本实现与
# docs/architecture.md「新增业务模块」）。
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

if [ "$#" -ne 1 ] || [ -z "${1:-}" ]; then
  echo "用法: make new-module NAME=order（或 bash scripts/new-module.sh <name>）" >&2
  exit 1
fi

if ! command -v python3 >/dev/null 2>&1; then
  echo "ERROR: 需要 python3 才能执行模板生成（scripts/new_module.py）" >&2
  exit 1
fi

exec python3 "$ROOT_DIR/scripts/new_module.py" "$ROOT_DIR" "$1"
