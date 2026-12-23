#!/bin/sh
# 渲染 deploy/scheduler/*.plist.tmpl 到 launchd 用的 plist：占位符 __NAME__ 从同名
# 环境变量取（导出后给本脚本），缺任何一个都直接失败（不要留 __占位符__ 给 launchd）。
#   __NIGHTLY_SH__=/path/to/pve-ci/deploy/scheduler/nightly.sh \
#   __PVE_CI_BIN__=/path/to/pve-ci __CI_FILE__=/path/to/project/ci.json \
#   __PROJECT_DIR__=/path/to/project __PATH__="$PATH" __HOME__="$HOME" \
#   __SSH_KEY__=/path/to/key __SSH_PASSPHRASE_FILE__=/path/to/pass \
#     ./render-plist.sh dev.pve-ci-nightly.plist.tmpl > ~/Library/LaunchAgents/dev.pve-ci.nightly.plist
# 装好日志父目录（launchd 不会替 StandardOutPath 建目录）：
#   mkdir -p "$HOME/.local/state/pve-ci"
set -eu
src=${1:?usage: render-plist.sh <template>}
[ -r "$src" ] || { echo "render-plist: cannot read $src" >&2; exit 1; }
# 单遍替换：一次扫描模板，按占位符取同名环境变量；值里即使含别的 __NAME__ 也不会被二次替换，
# 含换行/回车的值会破坏 plist，直接拒绝。缺变量（空值）或未知占位符都失败。
awk '
{
  out = ""; rest = $0
  while (match(rest, /__[A-Z][A-Z0-9_]*__/)) {
    name = substr(rest, RSTART, RLENGTH)
    val = ENVIRON[name]
    if (val == "") {
      print "render-plist: missing env " name " (template needs " name ")" > "/dev/stderr"
      exit 1
    }
    if (index(val, "\n") > 0 || index(val, "\r") > 0) {
      print "render-plist: env " name " contains a newline; plist values must be single-line" > "/dev/stderr"
      exit 1
    }
    out = out substr(rest, 1, RSTART - 1) val
    rest = substr(rest, RSTART + RLENGTH)
  }
  print out rest
}' "$src"
