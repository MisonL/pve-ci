#!/bin/sh
# 夜间回归触发链（调度器中立）：precheck-wrapper 通过才 run；失败由 wrapper 落 alert 文件。
set -eu
PVE_CI_BIN="${PVE_CI_BIN:-pve-ci}"
CI_FILE="${CI_FILE:-ci.json}"
# 脚本目录按调用时的绝对路径算：cron/launchd 从任意 cwd 调用，相对 "$0" 在 cd 之后就失效。
HERE=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
# CI_FILE 的相对路径按调用者当前目录解析：先绝对化，避免下一步切目录后被解析到 $HOME。
case "$CI_FILE" in
  /*) ;;
  *) CI_FILE=$(CDPATH='' cd -- "$(dirname -- "$CI_FILE")" && pwd)/$(basename -- "$CI_FILE") ;;
esac
# PROJECT_DIR 显式给出才切目录；未给出时保持调用者 cwd（cron 行里的 cd 才是权威）。
if [ -n "${PROJECT_DIR:-}" ]; then
  cd "$PROJECT_DIR"
fi

# shellcheck source=ssh-agent.sh
. "$HERE/ssh-agent.sh"
trap pve_ci_agent_stop EXIT
trap 'pve_ci_agent_stop; exit 130' INT
trap 'pve_ci_agent_stop; exit 143' TERM
pve_ci_agent_start || exit 1

if ! "$PVE_CI_BIN" precheck-wrapper --json --ci-file "$CI_FILE" >/dev/null; then
  echo "precheck failed; alert file written; skipping run" >&2
  exit 0
fi
if command -v caffeinate >/dev/null 2>&1; then
  caffeinate -dimsu "$PVE_CI_BIN" run --json --ci-file "$CI_FILE"
else
  "$PVE_CI_BIN" run --json --ci-file "$CI_FILE"
fi