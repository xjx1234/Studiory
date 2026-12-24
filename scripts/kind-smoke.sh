#!/usr/bin/env bash
# 整个过程仅使用本次创建的 kind 集群和临时 kubeconfig；不使用开发机的当前上下文。
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
for tool in docker kind kubectl jq openssl; do
  command -v "$tool" >/dev/null || { echo "缺少 ${tool}，请查阅 docs/deploy.md" >&2; exit 2; }
done
docker info >/dev/null
umask 077
work=$(mktemp -d)
cluster="studiory-$(openssl rand -hex 6)"
export KUBECONFIG="$work/kubeconfig" KIND_EXPERIMENTAL_PROVIDER=docker
node=kindest/node:v1.35.8@sha256:07b2536e30b803ed61d1677a79df6115f798ce64c80f9e22f6ed45afd09323c0
api="studiory-api:$cluster"
migration="studiory-migrate:$cluster"
created=false
cleanup() {
  local status=$?
  trap - EXIT
  set +e
  if [[ $created == true ]]; then
    if (( status != 0 )); then
      kubectl get pods,jobs,deployments -A
      kubectl get events --sort-by=.lastTimestamp | tail -30
      kubectl logs -l app=studiory-api --tail=20
    fi
    kind delete cluster --name "$cluster" || status=1
  fi
  docker image rm "$api-a" "$api-b" "$migration" >/dev/null 2>&1
  rm -rf "$work"
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

# 同一个提交构建两版，版本号进入 /health，避免只测到旧 ReplicaSet。
commit=$(git rev-parse HEAD)
check_image() {
  local image=$1 version=$2
  docker image inspect "$image" | jq -e --arg ver "$version" --arg sha "$commit" '
    .[0].Config.Labels |
    .["org.opencontainers.image.version"] == $ver and
    .["org.opencontainers.image.revision"] == $sha' >/dev/null || {
      echo "镜像 $image 的 OCI 版本或提交号不匹配：预期 $version / $commit" >&2
      return 1
    }
}
for version in a b; do
  docker build --build-arg VERSION="smoke-$version" --build-arg COMMIT="$commit" -t "$api-$version" -f backend/Dockerfile backend
  check_image "$api-$version" "smoke-$version"
done
docker build --build-arg VERSION=smoke-migrate --build-arg COMMIT="$commit" -t "$migration" -f backend/Dockerfile.migrate backend
check_image "$migration" smoke-migrate
kind create cluster --name "$cluster" --image "$node" --kubeconfig "$KUBECONFIG" --wait 150s
created=true
[[ $(kubectl config current-context) == "kind-$cluster" ]] || exit 1
kind load docker-image --name "$cluster" "$api-a" "$api-b" "$migration"
kubectl create namespace smoke
kubectl label namespace smoke pod-security.kubernetes.io/enforce=restricted
kubectl config set-context --current --namespace=smoke

# 为生产模式使用真正的 TLS 数据库。只用临时生成的凭据，不加载本机 .env / secret.yaml。
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj '/CN=postgres.default.svc' \
  -keyout "$work/tls.key" -out "$work/tls.crt" 2>/dev/null
kubectl -n default create secret tls smoke-tls --cert="$work/tls.crt" --key="$work/tls.key"
password=$(openssl rand -hex 24)
printf '%s' "$password" > "$work/password"
kubectl -n default create secret generic smoke-db --from-file="$work/password"
kubectl -n default apply -f tests/k8s/dependencies.yaml
kubectl -n default wait --for=condition=Ready pod/postgres pod/redis --timeout=180s
kubectl apply -f deploy/k8s/configmap.yaml -f deploy/k8s/network-policy.yaml
# 只验 API 启动和探针，本测试不调用邮件和 OAuth 外部服务。
kubectl patch configmap studiory-api-config --type=merge -p '{"data":{"SMTP_HOST":"smtp.invalid"}}'
cat > "$work/api.env" <<ENV
DATABASE_URL=postgres://postgres:$password@postgres.default.svc:5432/postgres?sslmode=require
REDIS_URL=redis://redis.default.svc:6379/0
JWT_SECRET=$(openssl rand -hex 32)
METRICS_TOKEN=$(openssl rand -hex 32)
OAUTH_WECHAT_APP_ID=smoke
OAUTH_GOOGLE_CLIENT_ID=smoke
OAUTH_APPLE_CLIENT_ID=smoke
ENV
apply_credentials() {
  kubectl create secret generic studiory-api-secret --from-env-file="$1" --dry-run=client -o json | kubectl apply -f -
}
apply_credentials "$work/api.env"
kubectl apply -f tests/k8s/probe.yaml
kubectl wait --for=condition=Ready pod/smoke-probe --timeout=120s

# 对照实验：只有套用迁移策略时 6379 应不可达。不能把命令执行失败当成网络隔离。
redis_ip=$(kubectl -n default get pod redis -o jsonpath='{.status.podIP}')
probe_redis() {
  kubectl exec smoke-probe -- sh -ec '
    command -v timeout >/dev/null; command -v redis-cli >/dev/null
    if timeout 3 redis-cli -h "$1" ping 2>/dev/null | grep -q PONG; then echo open; else echo blocked; fi
  ' sh "$redis_ip"
}
wait_redis_policy() {
  local state
  for _ in {1..15}; do
    state=$(probe_redis)
    [[ $state == "$1" ]] && return 0
    sleep 1
  done
  echo "NetworkPolicy 预期 ${1}，实际 $state" >&2
  return 1
}
wait_redis_policy open
kubectl label pod smoke-probe app=studiory-migrate
wait_redis_policy blocked
kubectl label pod smoke-probe app-
wait_redis_policy open

check_api() {
  local version=$1
  kubectl get deployment studiory-api -o json | jq -e '.status.readyReplicas == 2 and .status.updatedReplicas == 2' >/dev/null
  # 使用集群内 Service，并等待旧端点从 kube-proxy 摘除。
  for _ in {1..20}; do
    if kubectl exec smoke-probe -- wget -q -T 3 -O- http://studiory-api/health | \
      jq -e --arg ver "smoke-$version" --arg sha "$commit" '.code == 0 and .data.version == $ver and .data.commit == $sha' >/dev/null &&
      kubectl exec smoke-probe -- wget -q -T 3 -O- http://studiory-api/ready | \
      jq -e '.code == 0 and .data.status == "ready" and (.data.checks | length == 2 and all(.[]; .ok))' >/dev/null; then
      return 0
    fi
    sleep 1
  done
  echo "API $version 未通过探针" >&2; return 1
}

bash scripts/k8s-release.sh "$api-a" "$migration"
check_api a
before=$(kubectl get deployment studiory-api -o jsonpath='{.metadata.generation}')
# 故意指定不存在的测试数据库。A 的环境变量已由 Pod 加载，失败的 Job 不得触发新部署。
sed 's@/postgres?sslmode=@/missing_smoke_db?sslmode=@' "$work/api.env" > "$work/bad.env"
apply_credentials "$work/bad.env"
if MIGRATION_TIMEOUT_SECONDS=240 bash scripts/k8s-release.sh "$api-b" "$migration"; then
  echo '迁移失败未能阻止发布' >&2; exit 1
fi
kubectl get jobs -l app=studiory-migrate -o json | jq -e '
  [.items[] | select(any(.status.conditions[]?; .type=="Failed" and .status=="True"))] | length == 1' >/dev/null
[[ $(kubectl get deployment studiory-api -o jsonpath='{.metadata.generation}') == "$before" ]]
check_api a
apply_credentials "$work/api.env"
bash scripts/k8s-release.sh "$api-b" "$migration"
check_api b
kubectl get jobs -l app=studiory-migrate -o json | jq -e '
  (.items | length) == 3 and ([.items[] | select(.status.succeeded == 1) | .metadata.uid] | unique | length) == 2' >/dev/null
schema_ok=$(kubectl -n default exec postgres -- psql -U postgres -Atc \
  "SELECT NOT dirty AND to_regclass('public.pending_session_revocations') IS NOT NULL FROM schema_migrations")
[[ $schema_ok == t ]] || { echo '迁移版本为 dirty 或缺少吊销补偿表' >&2; exit 1; }
echo 'kind 验收通过：Restricted、网络策略、独立迁移、失败阻断、滚动更新和双探针'
