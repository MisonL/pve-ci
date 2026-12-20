#!/bin/sh
# 周期 reap（调度器中立）：只收自己签名的遗留 VM/ISO。
set -eu
PVE_CI_BIN="${PVE_CI_BIN:-pve-ci}"
# 调度器角色标记：reap --execute 有代码级门禁（非交互 + 本变量），
# 漏声明会被 CLI 直接拒绝（exit 20），遗留 VM 就再也没人回收。
PVE_CI_SCHEDULER_ROLE="${PVE_CI_SCHEDULER_ROLE:-scheduler}"
export PVE_CI_SCHEDULER_ROLE
HERE=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
# cron 示例把输出重定向到 $HOME/.local/state/pve-ci/reap.log：目录不存在时重定向本身
# 会让整条 cron 命令失败。这里先确保日志目录存在（state 目录的默认位置）。
mkdir -p "${PVE_CI_STATE_DIR:-$HOME/.local/state/pve-ci}" 2>/dev/null || true

# shellcheck source=ssh-agent.sh
. "$HERE/ssh-agent.sh"
trap pve_ci_agent_stop EXIT INT TERM
pve_ci_agent_start

"$PVE_CI_BIN" reap --execute --yes --json