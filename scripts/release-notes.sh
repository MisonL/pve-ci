#!/usr/bin/env bash
# 生成 GitHub Release 的正文：取 CHANGELOG.md 里本版本的段落，输出「摘要 + 每条变更的首行」，
# 完整说明留在仓库里的 CHANGELOG.md（Release 页面贴全量段落会把读者淹在评审记录里）。
# 段落缺失就退出 1 并说明去哪儿补：宁可发布失败，也不要发一个没有变更说明的 Release。
set -euo pipefail
cd "$(dirname "$0")/.."

# 单条摘要的字节预算（约 80 个汉字）。写成常量而不是环境变量：Release 正文要能从一个
# tag 复现，不该取决于发布那台机器上碰巧设了什么。
NOTES_LIMIT=240

usage() {
	echo 'usage: scripts/release-notes.sh [--full] <git-tag>' >&2
	exit 1
}

full=0
tag="${1:-}"
if [ "$tag" = "--full" ]; then
	full=1
	shift
	tag="${1:-}"
fi
[ -n "$tag" ] || usage

version="${tag#v}"
if ! printf '%s' "$version" | grep -qE '^[0-9A-Za-z.+-]+$'; then
	echo "release-notes: 版本号不合法（从 tag ${tag} 得到 ${version}）" >&2
	exit 1
fi

section=$(awk -v ver="$version" '
	/^## \[/ {
		if (started) exit
		if (index($0, "## [" ver "]") == 1) { started = 1; next }
	}
	started { print }
' CHANGELOG.md)

if [ -z "$(printf '%s' "$section" | tr -d '[:space:]')" ]; then
	echo "release-notes: CHANGELOG.md 里没有 ## [$version] 段落" >&2
	echo '  发布前把 [Unreleased] 改写成 "## [<version>] - YYYY-MM-DD"（Keep a Changelog 口径）。' >&2
	exit 1
fi

# 段落里第一个 `###` 之前是给读者的导语，原样保留。
# 注意别在 pipefail 下让 awk 提前 exit：它会关掉管道、把 SIGPIPE 变成整段脚本的失败（141）。
lead=$(printf '%s\n' "$section" | LC_ALL=C awk '/^### /{stop=1} !stop {print}' | sed -e '/./,$!d')
if [ -z "$(printf '%s' "$lead" | tr -d '[:space:]')" ]; then
	echo "release-notes: ## [$version] 段落没有导语（版本标题后的第一段文字）" >&2
	exit 1
fi

summary() {
	# 每条变更只留「一句能读懂的话」，完整说明留在 CHANGELOG.md。
	# 断点取括号外最早出现的 。；：（CHANGELOG 常写成「标题：详述……」，标题才是给读者看的那句），
	# 取到 。；： 中的 。 时保留句号，取到 ；： 时丢掉分隔符（结尾孤零零一个冒号不像话）。
	# 预算 LIMIT 字节内找不到停顿就整条保留：**不按字节硬切**——中文是三字节的 UTF-8，
	# 切一半在 Release 页面上就是乱码，多印几行比出乱码好。
	# LC_ALL=C 让 index/substr 一律按字节走：中文句号是 3 字节，gawk 在 UTF-8 locale 下按字符数
	# 计位会把句子切一半，Linux runner 上多半是 mawk（字节）——两边都要同一个结果。
	printf '%s\n' "$section" | LC_ALL=C awk -v LIMIT="$NOTES_LIMIT" '
		function clip(b,   i, seg, tail, depth, n) {
			n = length(b); depth = 0
			for (i = 1; i <= n; i++) {
				seg = substr(b, i, 3)
				if (seg == "（") { depth++; continue }
				if (seg == "）") { if (depth > 0) depth--; continue }
				seg = substr(b, i, 1)
				if (seg == "(") { depth++; continue }
				if (seg == ")") { if (depth > 0) depth--; continue }
				if (depth != 0) continue
				seg = substr(b, i, 3)
				if (seg != "。" && seg != "；" && seg != "：") continue
				if (i + 2 > LIMIT) return b
				if (seg == "。") return substr(b, 1, i + 2)
				tail = substr(b, 1, i - 1)
				return tail == "" ? b : tail
			}
			return b
		}
		function emit(b) { print "- " clip(b) }
		/^### / {
			if (collecting) { emit(buf); collecting = 0 }
			print; next
		}
		/^- / {
			if (collecting) { emit(buf); collecting = 0 }
			buf = substr($0, 3); collecting = 1; next
		}
		/^  [^ ]*/ {
			if (collecting) { t = $0; sub(/^[ \t]+/, "", t); buf = buf " " t; next }
		}
		{
			if (collecting) { emit(buf); collecting = 0 }
		}
		END { if (collecting) emit(buf) }
	'
}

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
	echo '## 导语'
	echo
	printf '%s\n' "$lead"
	echo
	echo '## 本版本包含（每条只留一句，完整说明见 CHANGELOG.md）'
	echo
	if [ "$full" = "1" ]; then
		printf '%s\n' "$section"
	else
		summary
		echo
		echo "完整记录：<https://github.com/MisonL/pve-ci/blob/v${version}/CHANGELOG.md>"
	fi
}
