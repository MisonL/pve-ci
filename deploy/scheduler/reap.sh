#!/bin/sh
# 周期 reap（调度器中立）：只收自己签名的遗留 VM/ISO。
set -eu
PVE_CI_BIN="${PVE_CI_BIN:-pve-ci}"
HERE=$(dirname "$0")

# shellcheck source=ssh-agent.sh
. "$HERE/ssh-agent.sh"
trap pve_ci_agent_stop EXIT INT TERM
pve_ci_agent_start

"$PVE_CI_BIN" reap --execute --yes --json