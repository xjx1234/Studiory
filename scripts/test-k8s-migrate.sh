#!/usr/bin/env bash
# 离线回归：真实 kubectl 渲染模板，只模拟 API Server 的 create/get，不访问当前集群。
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
export KUBECONFIG=/dev/null
export REAL_KUBECTL
REAL_KUBECTL=$(command -v kubectl)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

for component in api migrate; do
  file=deploy/k8s/api-deployment.yaml
  if [[ $component == migrate ]]; then file=deploy/k8s/migrate-job.yaml; fi
  kubectl patch --local -f "$file" --type=merge -p '{}' -o json |
    jq -e '.spec.template.spec |
      .automountServiceAccountToken == false and
      .securityContext.runAsNonRoot == true and .securityContext.runAsUser > 0 and
      .securityContext.seccompProfile.type == "RuntimeDefault" and
      all(.containers[].securityContext;
        .allowPrivilegeEscalation == false and .readOnlyRootFilesystem == true and
        .capabilities.drop == ["ALL"])' >/dev/null
done

cat > "$work/kubectl" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
case "$1" in
  patch)
    [[ $2 == --local ]]
    exec "$REAL_KUBECTL" "$@" ;;
  create)
    [[ $* == 'create -f - -o name' ]]
    jq -e --arg image "studiory-migrate:$RELEASE" '
      .kind == "Job" and .metadata.name == null and .metadata.generateName == "studiory-migrate-" and
      (.spec.template.spec | .volumes == null and
        (.containers[0] | .image == $image and .envFrom == null and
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
for release in v1.0.0 second; do
  RELEASE=$release CONDITION=Complete bash scripts/k8s-migrate.sh "studiory-migrate:$release"
done
for condition in Failed Pending; do
  if RELEASE=third CONDITION=$condition MIGRATION_TIMEOUT_SECONDS=1 \
     bash scripts/k8s-migrate.sh studiory-migrate:third >"$work/result" 2>&1; then
    echo "错误：$condition 放行了发布" >&2
    exit 1
  fi
  if [[ $condition == Failed ]]; then
    grep -q '迁移失败：job.batch/studiory-migrate-third' "$work/result"
  else
    grep -q '等待 job.batch/studiory-migrate-third 超时' "$work/result"
  fi
done
echo 'Kubernetes 安全配置、连续发布、失败和超时检查通过'
