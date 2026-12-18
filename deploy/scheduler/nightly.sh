#!/bin/sh
# 夜间回归触发链（调度器中立）：precheck-wrapper 通过才 run；失败由 wrapper 落 alert 文件。
set -eu
PVE_CI_BIN="${PVE_CI_BIN:-pve-ci}"
CI_FILE="${CI_FILE:-ci.json}"
HERE=$(dirname "$0")
cd "${PROJECT_DIR:-$HOME}"

# shellcheck source=ssh-agent.sh
. "$HERE/ssh-agent.sh"
trap pve_ci_agent_stop EXIT INT TERM
pve_ci_agent_start

if ! "$PVE_CI_BIN" precheck-wrapper --json --ci-file "$CI_FILE" >/dev/null; then
  echo "precheck failed; alert file written; skipping run" >&2
  exit 0
fi
if command -v caffeinate >/dev/null 2>&1; then
  caffeinate -dimsu "$PVE_CI_BIN" run --json --ci-file "$CI_FILE"
else
  "$PVE_CI_BIN" run --json --ci-file "$CI_FILE"
fi