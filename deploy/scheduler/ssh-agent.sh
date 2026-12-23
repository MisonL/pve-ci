#!/bin/sh
# 调度任务没有 tty，也未必继承登录会话里的 ssh-agent 身份：
# 这里按需起一个临时 agent，并用口令文件载入 PVE_CI_SSH_KEY。
# 由 nightly.sh / reap.sh source，脚本结束时调用 pve_ci_agent_stop。

PVE_CI_AGENT_PID=""

pve_ci_agent_start() {
  [ -n "${PVE_CI_SSH_KEY:-}" ] || return 0
  # 启动失败不能当成功：后面 ssh-add 会因为"没有 agent"报成口令/tty 问题，误导排查。
  if ! eval "$(ssh-agent -s)" >/dev/null 2>&1; then
    echo "ssh-agent.sh: could not start ssh-agent; cannot load $PVE_CI_SSH_KEY" >&2
    return 1
  fi
  PVE_CI_AGENT_PID="${SSH_AGENT_PID:-}"
  # 载入失败不能吞掉：吞了之后调度任务要到 ssh 阶段才炸，报的是
  # "Permission denied (publickey)"，看不出真正的原因是没有口令/没有 agent 身份。
  if [ -n "${PVE_CI_SSH_PASSPHRASE_FILE:-}" ]; then
    if [ ! -r "$PVE_CI_SSH_PASSPHRASE_FILE" ]; then
      echo "ssh-agent.sh: PVE_CI_SSH_PASSPHRASE_FILE is set but not readable: $PVE_CI_SSH_PASSPHRASE_FILE" >&2
      pve_ci_agent_stop
      return 1
    fi
    if ! ssh-add "$PVE_CI_SSH_KEY" <"$PVE_CI_SSH_PASSPHRASE_FILE" >/dev/null 2>&1; then
      echo "ssh-agent.sh: ssh-add rejected the passphrase from $PVE_CI_SSH_PASSPHRASE_FILE for $PVE_CI_SSH_KEY" >&2
      pve_ci_agent_stop
      return 1
    fi
  elif ! ssh-add "$PVE_CI_SSH_KEY" </dev/null >/dev/null 2>&1; then
    echo "ssh-agent.sh: ssh-add needs a tty for the passphrase; set PVE_CI_SSH_PASSPHRASE_FILE (mode 0600) for $PVE_CI_SSH_KEY" >&2
    pve_ci_agent_stop
    return 1
  fi
  return 0
}

pve_ci_agent_stop() {
  if [ -n "${PVE_CI_AGENT_PID:-}" ]; then
    ssh-agent -k >/dev/null 2>&1 || true
  fi
  PVE_CI_AGENT_PID=""
}