#!/usr/bin/env bash
# 在一次性项目里走 README 的本地开发路径，不使用开发机 .env、数据库或监听端口。
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
for tool in git tar make go python3 initdb pg_ctl migrate redis-server curl jq; do
  command -v "$tool" >/dev/null || { echo "缺少 $tool，请查阅 README 的新项目验收说明" >&2; exit 2; }
done
umask 077
work=$(mktemp -d /tmp/scaffold.XXXXXXXX)
api_pid='' redis_pid=''
stop_api() {
  if [[ -n $api_pid ]]; then
    kill "$api_pid" 2>/dev/null || :
    wait "$api_pid" || :
    api_pid=''
  fi
}
cleanup() {
  local status=$?
  trap - EXIT
  stop_api
  if [[ -n $redis_pid ]]; then kill "$redis_pid" 2>/dev/null || :; wait "$redis_pid" || :; fi
  if [[ -f $work/pg/postmaster.pid ]]; then pg_ctl -D "$work/pg" -m fast -w stop >/dev/null || return 1; fi
  rm -rf "$work"
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

# 只复制版本控制中的源码和模板，取工作区内容以便在提交前复测。
mkdir "$work/project"
git ls-files -z -- Makefile backend docs scripts ':!backend/.env' ':!backend/config/local.yaml' |
  tar -cf - --null -T - | tar -xf - -C "$work/project"
cd "$work/project"
unset MAKEFLAGS MFLAGS MAKEOVERRIDES GOWORK MIGRATIONS_DIR
module=$(awk '/^module / {print $2}' backend/go.mod)
if [[ $module == backend ]]; then
  module=github.com/acme/myapp
  # 普通路径与 import 即使字面值相同，也只有 import 应被改名。
  cat > backend/rename_probe_test.go <<'GO'
//go:build integration

package main

import _ "backend/migrations"

const migrationDir = "backend/migrations"
GO
  make rename MODULE="$module"
  grep -Fxq "import _ \"$module/migrations\"" backend/rename_probe_test.go
  grep -Fxq 'const migrationDir = "backend/migrations"' backend/rename_probe_test.go
  make rename MODULE="$module" # 重跑相同命令不应再次改写路径
  if make rename MODULE=example.com/unexpected > "$work/rename.log" 2>&1; then
    echo '意外允许重复改名' >&2; exit 1
  fi
  grep -Fxq "module $module" backend/go.mod
  grep -Fq "$module/pkg/errcode" backend/.golangci.yml
  grep -Fq "$module/internal/buildinfo.Version" backend/Dockerfile
fi
make init-env
cmp backend/.env.example backend/.env
initdb -D "$work/pg" -U demo -A trust --no-locale -E UTF8 > "$work/init.log"
pg_ctl -D "$work/pg" -l "$work/pg.log" -o "-c listen_addresses='' -k $work" -w start
redis-server --port 0 --unixsocket "$work/redis.sock" --unixsocketperm 700 --save '' --dir "$work" --logfile "$work/redis.log" &
redis_pid=$!
pg_url="postgres://demo@/postgres?host=$work&sslmode=disable"
port=$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])')
base="http://127.0.0.1:$port"
# 保留模板其余默认值，实际验证应用从 backend/.env 读取连接配置。
awk -v port="$port" -v pg="$pg_url" -v socket="$work/redis.sock" '
  /^SERVER_ADDR=/  { print "SERVER_ADDR=127.0.0.1:" port; next }
  /^DATABASE_URL=/ { print "DATABASE_URL=" pg; next }
  /^REDIS_URL=/    { print "REDIS_URL=unix://" socket; next }
  { print }
' backend/.env.example > backend/.env
cp backend/.env "$work/expected.env"
make init-env
cmp backend/.env "$work/expected.env"

request() {
  curl -fsS --noproxy '*' --max-time 10 -H 'Content-Type: application/json' "$base$1" "${@:2}" || {
    echo "请求失败：$1" >&2; return 1;
  }
}
start_api() {
  make migrate-up DB_DRIVER=postgres MIGRATE_DATABASE_URL="$pg_url"
  make build API_OUT="$work/api" VERSION="$1" COMMIT=onboarding
  (cd backend && exec env -i "PATH=$PATH" "$work/api") > "$work/api.log" 2>&1 &
  api_pid=$!
  for _ in {1..100}; do
    kill -0 "$api_pid" || { tail -10 "$work/api.log" >&2; return 1; }
    if request /ready 2>/dev/null | jq -e '.code==0 and .data.status=="ready" and (.data.checks | length==2 and all(.[]; .ok))' >/dev/null; then
      request /health | jq -e --arg ver "$1" '
        .code==0 and .data.version==$ver and .data.commit=="onboarding" and
        (.data.build_time | fromdateiso8601 > 0)' >/dev/null
      return 0
    fi
    sleep 0.1
  done
  echo 'API 未能就绪' >&2; return 1
}
start_api initial
request /api/v1/auth/send-code -d '{"type":"sms","target":"13800138000"}' | jq -e '.code==0' >/dev/null
request /api/v1/auth/register -d '{"grant_type":"password","phone":"13800138000","code":"123456","password":"DemoPass123"}' |
  jq -e '.code==0 and .data.user.id!=null' >/dev/null
token=$(request /api/v1/auth/login -d '{"grant_type":"password","phone":"13800138000","password":"DemoPass123"}' |
  jq -er 'select(.code==0) | .data.tokens.access_token | select(length>0)')
auth=(-H "Authorization: Bearer $token")
request /api/v1/user/profile "${auth[@]}" | jq -e '.code==0 and .data.id!=null' >/dev/null
stop_api

# 下游项目可能已经采用 README 的 order 示例。
name=order
if [[ -d backend/internal/service/order ]]; then name=samplepurchase; fi
make new-module NAME="$name"
# 包括 OpenAPI 契约和脚手架自测：不能让下游项目生成 order 后再也跑不通 make test。
make test
start_api extended
path="/api/v1/user/${name}s"
id=$(request "$path" "${auth[@]}" -d '{"title":"first"}' | jq -er 'select(.code==0 and .data.title=="first") | .data.id | select(length>0)')
request "$path" "${auth[@]}" | jq -e --arg id "$id" '.code==0 and .data.total==1 and .data.items[0].id==$id' >/dev/null
# 在真实生成的模块上续读，游标应来自最后一条返回的记录，不是多取的探测行。
second=$(request "$path" "${auth[@]}" -d '{"title":"second"}' | jq -er 'select(.code==0) | .data.id | select(length>0)')
first_page=$(request "$path/cursor?limit=1" "${auth[@]}")
cursor=$(jq -er 'select(.code==0 and (.data.items | length)==1 and (.data | has("total") | not)) | .data.next_cursor | select(length>0)' <<<"$first_page")
request "$path/cursor?limit=1&cursor=$cursor" "${auth[@]}" |
  jq -e --argjson first "$first_page" --arg a "$id" --arg b "$second" '
    .code==0 and .data.next_cursor=="" and (.data.items | length)==1 and
    ([$first.data.items[0].id, .data.items[0].id] | sort) == ([$a, $b] | sort)' >/dev/null
request "$path/$second" "${auth[@]}" -X DELETE | jq -e '.code==0' >/dev/null
request "$path/$id" "${auth[@]}" -X PATCH -d '{"done":true}' | jq -e '.code==0 and .data.done' >/dev/null
request "$path/$id" "${auth[@]}" | jq -e '.code==0 and .data.done and .data.title=="first"' >/dev/null
request "$path/$id" "${auth[@]}" -X DELETE | jq -e '.code==0' >/dev/null
request "$path" "${auth[@]}" | jq -e '.code==0 and .data.total==0' >/dev/null
echo "新项目验收通过：${module}、初始化、两轮迁移与启动、注册登录、构建元数据、跨重启鉴权、$name CRUD 与双分页"
