#!/usr/bin/env bash
# 离线回归：真实 kubectl 渲染模板，模拟 API Server，不访问当前集群。
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
export KUBECONFIG=/dev/null
export REAL_KUBECTL
REAL_KUBECTL=$(command -v kubectl)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

render() {
  kubectl patch --local -f "$1" --type=merge -p '{}' -o json
}

render deploy/k8s/network-policy.yaml > "$work/policies.json"
render tests/k8s/dependencies.yaml | jq -se 'length == 4 and all(.[]; .metadata.namespace == "default")' >/dev/null
render tests/k8s/probe.yaml | jq -e '.spec.securityContext.runAsNonRoot == true' >/dev/null
for component in api migrate; do
  file=deploy/k8s/api-deployment.yaml
  if [[ $component == migrate ]]; then file=deploy/k8s/migrate-job.yaml; fi
  render "$file" > "$work/$component.json"
  # 策略匹配 Pod 模板，而不是 Deployment / Job 自身的 metadata.labels。
  jq -e --slurpfile policies "$work/policies.json" --arg name "studiory-$component-netpol" '
    .spec.template.metadata.labels as $labels |
    [$policies[] | select(.metadata.name == $name) | .spec.podSelector.matchLabels] as $selectors |
    ($selectors | length) == 1 and ($selectors[0] | length) > 0 and
    all($selectors[0] | to_entries[]; $labels[.key] == .value)' "$work/$component.json" >/dev/null || {
      echo "$component NetworkPolicy 与 Pod 标签不匹配" >&2
      exit 1
    }
  jq -e '.spec.template.spec |
      .automountServiceAccountToken == false and
      .securityContext.runAsNonRoot == true and .securityContext.runAsUser > 0 and
      .securityContext.seccompProfile.type == "RuntimeDefault" and
      all(.containers[].securityContext;
        .allowPrivilegeEscalation == false and .readOnlyRootFilesystem == true and
        .capabilities.drop == ["ALL"])' "$work/$component.json" >/dev/null
done

# 默认排空窗口需要覆盖 5s preStop、30s HTTP、补偿器及追踪各 5s，再留 5s 余量。
jq -e '.spec.template.spec | .terminationGracePeriodSeconds >= 50 and
  (.containers[] | select(.name == "api") | .readinessProbe.timeoutSeconds > 2)' "$work/api.json" >/dev/null || {
  echo 'API 的停机宽限期或就绪探针超时未覆盖应用默认预算' >&2
  exit 1
}

# 用测试值演练首次轮换，避免示例误删 default 或提前改用新密钥签发。
sed -E 's/^  # (JWT_(ACTIVE_KID|KEYS):)/  \1/; s/<原密钥>/old-test-key-material-for-ci-only/g; s/<新密钥>/new-test-key-material-for-ci-only/g' deploy/k8s/secret.example.yaml |
  render - > "$work/secret.json"
render deploy/k8s/configmap.yaml | jq -e --slurpfile api "$work/api.json" --slurpfile secret "$work/secret.json" '
  $secret[0].stringData as $s |
  ((.data | keys) + ($s | keys) + [$api[0].spec.template.spec.containers[].env[].name]) as $names |
  ($names | length) == ($names | unique | length) and
  $s.JWT_ACTIVE_KID == "default" and
  ($s.JWT_KEYS | split(",") | sort) == ["default=" + $s.JWT_SECRET, "k2=new-test-key-material-for-ci-only"]' >/dev/null || {
    echo 'K8s 环境变量重复或 JWT 首次轮换模板与单密钥不兼容' >&2
    exit 1
  }

cat > "$work/kubectl" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
case "$1" in
  apply)
    echo "$*" >> "$RELEASE_LOG"
    if [[ $3 == - ]]; then
      "$REAL_KUBECTL" patch --local -f - --type=merge -p '{}' -o json |
        jq -e --arg image "studiory-api:$RELEASE" '.spec.template.spec.containers[0].image == $image' >/dev/null
    fi ;;
  rollout)
    [[ $2 == status && $3 == deployment/studiory-api ]]
    echo "$*" >> "$RELEASE_LOG" ;;
  patch)
    [[ $2 == --local ]]
    exec "$REAL_KUBECTL" "$@" ;;
  create)
    [[ $* == 'create -f - -o name' ]]
    jq -e --arg image "studiory-migrate:$RELEASE" '
      .kind == "Job" and .metadata.name == null and .metadata.generateName == "studiory-migrate-" and
      (.spec.template.spec | .volumes == null and
        (.containers[0] | .image == $image and .envFrom == null and
          all(.resources.requests, .resources.limits; .cpu != null and .memory != null) and
          [.env[].name] == ["DATABASE_URL"] and .env[0].valueFrom.secretKeyRef.key == "DATABASE_URL"))' >/dev/null
    echo "job.batch/studiory-migrate-$RELEASE" ;;
  get)
    [[ $2 == "job.batch/studiory-migrate-$RELEASE" ]]
    # 仍由 kubectl 执行脚本给出的 JSONPath，确保非 True 的条件不会误放行。
    jq -nc --arg type "$CONDITION" '{apiVersion:"batch/v1", kind:"Job", status:{conditions:[
      {type:"Complete",status:"False"}, {type:$type,status:"True"}]}}' |
      "$REAL_KUBECTL" patch --local -f - --type=merge -p '{}' -o "$5" ;;
  *) exit 2 ;;
esac
MOCK
chmod +x "$work/kubectl"
export PATH="$work:$PATH"
export RELEASE_LOG="$work/release.log"
for release in v1.0.0 second; do
  : > "$RELEASE_LOG"
  RELEASE=$release CONDITION=Complete bash scripts/k8s-release.sh "studiory-api:$release" "studiory-migrate:$release"
  grep -qx 'apply -f -' "$RELEASE_LOG"
  grep -q '^rollout status deployment/studiory-api' "$RELEASE_LOG"
done
for condition in Failed Pending; do
  : > "$RELEASE_LOG"
  if RELEASE=third CONDITION=$condition MIGRATION_TIMEOUT_SECONDS=1 \
     bash scripts/k8s-release.sh studiory-api:third studiory-migrate:third >"$work/result" 2>&1; then
    echo "错误：$condition 放行了发布" >&2
    exit 1
  fi
  [[ ! -s $RELEASE_LOG ]] || { echo '迁移未完成却修改了 API 资源' >&2; exit 1; }
  if [[ $condition == Failed ]]; then
    grep -q '迁移失败：job.batch/studiory-migrate-third' "$work/result"
  else
    grep -q '等待 job.batch/studiory-migrate-third 超时' "$work/result"
  fi
done
echo 'Kubernetes 网络策略、配置分离、JWT 轮换、安全配置、连续发布、失败和超时检查通过'
