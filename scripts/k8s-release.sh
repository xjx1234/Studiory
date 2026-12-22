#!/usr/bin/env bash
# 面向当前 kubectl 上下文和命名空间。仅在本轮迁移成功后才触碰 API 资源。
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
if [[ $# != 2 || -z ${1:-} || -z ${2:-} ]]; then
  echo "用法：$0 <API 镜像:版本> <迁移镜像:版本>" >&2
  exit 2
fi
bash scripts/k8s-migrate.sh "$2"
kubectl apply -f deploy/k8s/api-service.yaml
patch=$(jq -nc --arg image "$1" '{spec:{template:{spec:{containers:[{name:"api",image:$image}]}}}}')
kubectl patch --local -f deploy/k8s/api-deployment.yaml --type=strategic -p "$patch" -o yaml | kubectl apply -f -
kubectl apply -f deploy/k8s/pdb.yaml
kubectl rollout status deployment/studiory-api --timeout=180s
