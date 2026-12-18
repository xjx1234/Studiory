#!/usr/bin/env bash
# 每次创建独立 Job；只有本次 Job 成功完成，发布流水线才能继续部署 API。
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
if [[ $# != 1 || -z ${1:-} ]]; then
  echo "用法：$0 <本次发布的迁移镜像:版本>" >&2
  exit 2
fi
timeout=${MIGRATION_TIMEOUT_SECONDS:-120}
if [[ ! $timeout =~ ^[1-9][0-9]*$ ]]; then
  echo 'MIGRATION_TIMEOUT_SECONDS 必须为正整数' >&2
  exit 2
fi

# set image --local 在传入镜像与模板相同时可能不输出任何内容；patch 同版本重发也能生成完整清单。
patch=$(jq -nc --arg image "$1" '{spec:{template:{spec:{containers:[{name:"migrate",image:$image}]}}}}')
manifest=$(kubectl patch --local -f "$root/deploy/k8s/migrate-job.yaml" --type=strategic -p "$patch" -o json)
job=$(kubectl create -f - -o name <<<"$manifest")
if [[ -z $job ]]; then
  echo '未获得本次迁移 Job 名称，停止发布' >&2
  exit 1
fi
echo "等待迁移：$job"

# 不能只看 failed Pod 数：Job 可能还在重试。只认控制器给出的终态。
deadline=$((SECONDS + timeout))
while (( SECONDS < deadline )); do
  conditions=$(kubectl get "$job" --request-timeout=10s \
    -o 'jsonpath={range .status.conditions[?(@.status=="True")]}{.type}{" "}{end}')
  case " $conditions " in
    *' Failed '*) echo "迁移失败：${job}；请检查 kubectl logs $job" >&2; exit 1 ;;
    *' Complete '*) echo "迁移完成：$job"; exit 0 ;;
  esac
  sleep 2
done

echo "等待 $job 超时，Job 可能仍在运行；请先检查 kubectl describe ${job}，勿直接重试" >&2
exit 1
