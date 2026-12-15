#!/bin/sh
# 调度任务没有 tty，也未必继承登录会话里的 ssh-agent 身份：
# 这里按需起一个临时 agent，并用口令文件载入 PVE_CI_SSH_KEY。
# 由 nightly.sh / reap.sh source，脚本结束时调用 pve_ci_agent_stop。

PVE_CI_AGENT_PID=""

pve_ci_agent_start() {
  [ -n "${PVE_CI_SSH_KEY:-}" ] || return 0
  eval "$(ssh-agent -s)" >/dev/null 2>&1 || return 0
  PVE_CI_AGENT_PID="${SSH_AGENT_PID:-}"
  if [ -n "${PVE_CI_SSH_PASSPHRASE_FILE:-}" ] && [ -r "$PVE_CI_SSH_PASSPHRASE_FILE" ]; then
    ssh-add "$PVE_CI_SSH_KEY" <"$PVE_CI_SSH_PASSPHRASE_FILE" >/dev/null 2>&1 || true
  else
    ssh-add "$PVE_CI_SSH_KEY" </dev/null >/dev/null 2>&1 || true
  fi
}

pve_ci_agent_stop() {
  if [ -n "${PVE_CI_AGENT_PID:-}" ]; then
    ssh-agent -k >/dev/null 2>&1 || true
  fi
  PVE_CI_AGENT_PID=""
}