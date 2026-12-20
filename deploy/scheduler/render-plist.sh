#!/bin/sh
# 渲染 deploy/scheduler/*.plist.tmpl 到 launchd 用的 plist：占位符 __NAME__ 从同名
# 环境变量取（导出后给本脚本），缺任何一个都直接失败（不要留 __占位符__ 给 launchd）。
#   __NIGHTLY_SH__=/path/to/pve-ci/deploy/scheduler/nightly.sh \
#   __PVE_CI_BIN__=/path/to/pve-ci __CI_FILE__=/path/to/project/ci.json \
#   __PROJECT_DIR__=/path/to/project __PATH__="$PATH" __HOME__="$HOME" \
#   __SSH_KEY__=/path/to/key __PVE_CI_SSH_PASSPHRASE_FILE__=/path/to/pass \
#     ./render-plist.sh dev.pve-ci-nightly.plist.tmpl > ~/Library/LaunchAgents/dev.pve-ci.nightly.plist
# 装好日志父目录（launchd 不会替 StandardOutPath 建目录）：
#   mkdir -p "$HOME/.local/state/pve-ci"
set -eu
src=${1:?usage: render-plist.sh <template>}
[ -r "$src" ] || { echo "render-plist: cannot read $src" >&2; exit 1; }
body=$(cat "$src")
for name in $(grep -o '__[A-Z][A-Z0-9_]*__' "$src" | sort -u); do
  # 环境变量名就是占位符原文（含双下划线）：`__CI_FILE__=/x ./render-plist.sh ...`。
  var=$name
  eval "value=\${$var:-}"
  if [ -z "$value" ]; then
    echo "render-plist: missing env $var (template needs $name)" >&2
    exit 1
  fi
  escaped=$(printf '%s' "$value" | sed -e 's/[\\&|]/\\&/g')
  body=$(printf '%s' "$body" | sed "s|$name|$escaped|g")
done
printf '%s\n' "$body"
