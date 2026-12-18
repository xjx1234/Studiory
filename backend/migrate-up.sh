#!/bin/sh
set -eu

# 按迁移 URL 选择方言，避免把 PostgreSQL 的版本链应用到 MySQL 或反之。
case "${DATABASE_URL:-}" in
  postgres://*|postgresql://*) driver=postgres ;;
  mysql://*) driver=mysql ;;
  *) echo 'DATABASE_URL 必须是 PostgreSQL 或 MySQL 的迁移 URL' >&2; exit 2 ;;
esac
exec migrate -path "/migrations/$driver" -database "$DATABASE_URL" up
