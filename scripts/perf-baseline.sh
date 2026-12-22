#!/usr/bin/env bash
# 仅在隔离的临时 PostgreSQL/Redis 上运行。不接受外部 DSN、管理员或目标 URL。
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
for tool in git go initdb pg_ctl psql migrate redis-server k6 curl jq openssl python3 ps; do
  command -v "$tool" >/dev/null || { echo "缺少 ${tool}，请查阅 docs/performance.md" >&2; exit 2; }
done
vus=${PERF_VUS:-4}
seconds=${PERF_SECONDS:-15}
rows=${PERF_ROWS:-10000}
for n in "$vus" "$seconds" "$rows"; do
  [[ $n =~ ^[1-9][0-9]{0,5}$ ]] || { echo '压测参数必须为正整数' >&2; exit 2; }
done
if (( vus > 32 || seconds > 300 || rows < 20 || rows > 100000 )); then
  echo '参数范围：PERF_VUS 1–32，PERF_SECONDS 1–300，PERF_ROWS 20–100000' >&2
  exit 2
fi
umask 077
root=$PWD
work=$(mktemp -d /tmp/studiory-perf.XXXXXXXX)
mkdir -p tmp/perf
report=$(mktemp -d "$root/tmp/perf/run.XXXXXXXX")
api_pid='' redis_pid=''
cleanup() {
  local status=$?
  trap - EXIT
  if [[ -n $api_pid ]]; then kill "$api_pid" 2>/dev/null || :; wait "$api_pid" || :; fi
  if [[ -n $redis_pid ]]; then kill "$redis_pid" 2>/dev/null || :; wait "$redis_pid" || :; fi
  if [[ -f $work/pg/postmaster.pid ]]; then pg_ctl -D "$work/pg" -m fast -w stop >/dev/null || return 1; fi
  rm -rf "$work"
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT TERM
printf '报告目录：%s\n' "$report"
# 独立套接字目录，不继承开发机上的 .env / local.yaml 或数据库连接配置。
mkdir "$work/run"
cp backend/config/base.yaml "$work/run/"
(cd backend && go build -o "$work/api" . && go build -o "$work/seed" ./cmd/seed)
initdb -D "$work/pg" -U perf -A trust --no-locale -E UTF8 > "$work/init.log"
pg_ctl -D "$work/pg" -l "$work/pg.log" -o "-c listen_addresses='' -k $work" -w start
pg_url="postgres://perf@/postgres?host=$work&sslmode=disable"
migrate -path backend/migrations -database "$pg_url" up
password="P9$(openssl rand -hex 20)"
metrics_token=$(openssl rand -hex 24)
port=$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])')
base="http://127.0.0.1:$port"
common=(env -i "PATH=$PATH" "CONFIG_PATH=$work/run" APP_ENV=test GIN_MODE=release DB_DRIVER=postgres
  "DATABASE_URL=$pg_url" "REDIS_URL=unix://$work/redis.sock" "JWT_SECRET=$(openssl rand -hex 32)"
  AUTH_REDIS_FAIL_OPEN=false RATE_LIMIT_REDIS_STRICT=true LOG_LEVEL=error METRICS_ENABLED=true "METRICS_TOKEN=$metrics_token"
  RATE_LIMIT_AUTH_PER_MINUTE=1000000 RATE_LIMIT_PER_MINUTE=1000000 RATE_LIMIT_USER_PER_MINUTE=1000000)
(cd "$work/run" && "${common[@]}" SEED_ADMIN_EMAIL=admin@baseline.test "SEED_ADMIN_PASSWORD=$password" "$work/seed" > "$work/seed.log")
# 每个 VU 独立用户，用 Seed 已生成的哈希，避免数据准备阶段重复执行 bcrypt。
psql -X -v ON_ERROR_STOP=1 "$pg_url" -v vus="$vus" -v rows="$rows" <<'SQL'
INSERT INTO users (email, nickname, password_hash)
SELECT 'vu'||i||'@baseline.test', 'load-user-'||i, password_hash
FROM users CROSS JOIN generate_series(1, :vus) AS i WHERE email='admin@baseline.test';
INSERT INTO users (nickname) SELECT 'fixture-'||i FROM generate_series(1, :rows) AS i;
ANALYZE users;
SQL
start_redis() {
  redis-server --port 0 --unixsocket "$work/redis.sock" --unixsocketperm 700 --save '' --dir "$work" --logfile "$work/redis.log" &
  redis_pid=$!
  for _ in {1..100}; do
    kill -0 "$redis_pid" || return 1
    [[ -S $work/redis.sock ]] && return 0
    sleep 0.05
  done
  echo 'Redis 启动超时' >&2; return 1
}
wait_ready() {
  for _ in {1..100}; do
    kill -0 "$api_pid" || { tail -10 "$work/api.log" >&2; return 1; }
    if curl -fs --noproxy '*' --max-time 3 "$base/ready" | jq -e '.code == 0 and .data.status == "ready"' >/dev/null; then return 0; fi
    sleep 0.05
  done
  echo 'API 未就绪' >&2; return 1
}
start_redis
(cd "$work/run" && exec "${common[@]}" "SERVER_ADDR=127.0.0.1:$port" "$work/api") >"$work/api.log" 2>&1 &
api_pid=$!
wait_ready
# 只采集本次 API 的 CPU 时间和连接池计数器；报告不保留完整 /metrics 内容。
snapshot() {
  local cpu
  cpu=$(LC_ALL=C ps -p "$api_pid" -o time= | awk -F: '{print $NF + 60*$(NF-1) + (NF>2 ? 3600*$(NF-2) : 0)}')
  curl -fsS --noproxy '*' --max-time 5 -H "Authorization: Bearer $metrics_token" "$base/metrics" |
    awk '/^(database_sql_wait_count_total|redis_pool_(hits|misses|timeouts)_total)[{ ]/ {sub(/\{.*/, "", $1);print $1, $2}' |
    jq -Rn --argjson cpu "$cpu" 'reduce inputs as $s ({cpu_seconds:$cpu}; ($s|split(" ")) as $kv | .[$kv[0]]=($kv[1]|tonumber))'
}
run_case() {
  local name=$1 duration=${2:-$seconds}
  printf 'k6: %s (%s VU × %ss)\n' "$name" "$vus" "$duration"
  snapshot > "$work/before.json"
  env -i "PATH=$PATH" "HOME=$work" "PERF_BASE=$base" "PERF_CASE=$name" "PERF_VUS=$vus" \
    "PERF_SECONDS=$duration" "PERF_ROWS=$rows" "PERF_PASSWORD=$password" "PERF_REPORT=$report/$name.json" \
    k6 run -q --no-usage-report --address '' tests/performance/baseline.js
  snapshot > "$work/after.json"
  jq --slurpfile a "$work/before.json" --slurpfile b "$work/after.json" '
    .api_delta = ($b[0] | with_entries(.value -= $a[0][.key]))' "$report/$name.json" > "$work/result.json"
  mv "$work/result.json" "$report/$name.json"
  jq -e '.errors == 0 and .checks.fails == 0 and (.endpoints | length > 0) and
    all(.endpoints[]; .samples > 0) and (.api_delta | length == 5)' "$report/$name.json" >/dev/null
  jq -r '.endpoints[] | "  \(.name): n=\(.samples) rps=\(.rps|floor) P95=\(.p95_ms)ms P99=\(.p99_ms)ms"' "$report/$name.json"
}
for name in login refresh profile todo admin; do run_case "$name"; done
# 故障只作用于脚本自己创建的 Redis。应保持存活但退出就绪，恢复后再次验证登录和鉴权。
kill "$redis_pid"
wait "$redis_pid"
redis_pid=
run_case outage
start_ms=$(python3 -c 'import time; print(time.time_ns()//1000000)')
start_redis
wait_ready
end_ms=$(python3 -c 'import time; print(time.time_ns()//1000000)')
recovery_ms=$((end_ms-start_ms))
run_case recovered 2
jq -n --arg commit "$(git rev-parse HEAD)" --arg k6 "$(k6 version)" --arg go "$(cd backend && go version)" \
  --arg pg "$(pg_ctl --version)" --arg redis "$(redis-server --version)" --arg platform "$(uname -sm)" \
  --argjson vus "$vus" --argjson seconds "$seconds" --argjson rows "$rows" --argjson recovery_ms "$recovery_ms" \
  '{commit:$commit,platform:$platform,go:$go,k6:$k6,postgres:$pg,redis:$redis,vus:$vus,seconds:$seconds,fixture_rows:$rows,redis_ready_ms:$recovery_ms}' > "$report/environment.json"
echo "Redis 重启到 /ready 恢复：${recovery_ms}ms；结果：$report"
