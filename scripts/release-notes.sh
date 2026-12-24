#!/usr/bin/env bash
# 从 CHANGELOG.md 取出本版本的段落，作为 GitHub Release 的正文。
# 段落缺失就退出 1 并说明去哪儿补：宁可发布失败，也不要发出一个没有变更说明的 Release。
set -euo pipefail
cd "$(dirname "$0")/.."

tag="${1:-}"
if [ -z "$tag" ]; then
	echo 'usage: scripts/release-notes.sh <git-tag>' >&2
	exit 1
fi
version="${tag#v}"
if ! printf '%s' "$version" | grep -qE '^[0-9A-Za-z.+-]+$'; then
	echo "release-notes: 版本号不合法（从 tag ${tag} 得到 ${version}）" >&2
	exit 1
fi

body=$(awk -v ver="$version" '
	/^## \[/ {
		if (started) exit
		if (index($0, "## [" ver "]") == 1) { started = 1; next }
	}
	started { print }
' CHANGELOG.md)

if [ -z "$(printf '%s' "$body" | tr -d '[:space:]')" ]; then
	echo "release-notes: CHANGELOG.md 里没有 ## [$version] 段落" >&2
	echo '  发布前把 [Unreleased] 改写成 "## [<version>] - YYYY-MM-DD"（Keep a Changelog 口径）。' >&2
	exit 1
fi

{
	echo "pve-ci ${version}"
	echo
	echo "附件是各平台的自包含二进制（\`CGO_ENABLED=0\` 静态构建，无运行时依赖）与 \`SHA256SUMS\`。"
	echo "下载后先校验，再放到 PATH 上："
	echo
	echo '```sh'
	echo 'sha256sum -c SHA256SUMS   # macOS 没有 sha256sum 时：shasum -a 256 -c SHA256SUMS'
	echo "chmod +x pve-ci-${version}-<os>-<arch> && install -m 0755 pve-ci-${version}-<os>-<arch> /usr/local/bin/pve-ci"
	echo '```'
	echo
	echo "一期不提供 Windows 二进制：状态锁用 POSIX \`flock\`（\`internal/lock\`、\`internal/source\`、"
	echo "\`internal/pipeline\`），Windows 上没有该符号；控制机按 README 前置是 macOS/Linux。"
	echo "服务端跑在 LXC（Linux）里，guest 侧的 Windows 步骤由构建机与模板执行，不需要这里的 CLI。"
	echo "服务端升级、备份恢复与回滚见 \`docs/operations.md\`；agent 接入见 \`docs/usage.md\`。"
	echo
	echo '## 变更'
	echo
	echo "${body}"
}
