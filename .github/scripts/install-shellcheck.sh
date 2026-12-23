#!/usr/bin/env bash
# 两个轻量检查共用同一版本，避免工作流内联脚本依赖 runner 预装版本。
set -euo pipefail
: "${RUNNER_TEMP:?missing RUNNER_TEMP}"
curl -fsSL --retry 3 -o "$RUNNER_TEMP/shellcheck.tar.xz" https://github.com/koalaman/shellcheck/releases/download/v0.12.0/shellcheck-v0.12.0.linux.x86_64.tar.xz
echo "28827970d4166f58329182a0593f506ea54b40e34f18414ff43392baff9dc754  $RUNNER_TEMP/shellcheck.tar.xz" | sha256sum -c -
tar -xJf "$RUNNER_TEMP/shellcheck.tar.xz" -C "$RUNNER_TEMP" shellcheck-v0.12.0/shellcheck
