#!/usr/bin/env bash
# v3 server 模式的定时回归驱动器（单元名叫 nightly；`OnCalendar=02:30` 按容器时区解释，生产 CT 是
# UTC 时落在北京上午，见 pve-ci-nightly.timer 头注释）。一期没有内置调度器（设计文档把调度放在二期），
# 所以这里把「外部 cron/systemd 该怎么触发一轮真机回归」写成可抄的执行件，而不是只留一句说明。
#
# 只用公开动词，不碰 SSH/qm/pvesh，也不写账本：
#   git 取当前提交 → tar 项目目录 → snapshot upload → config list 取生效 sha
#   → run submit（带幂等键）→ run wait 读 verdict
#
# 两个刻意的设计，改之前先读：
# 1) 幂等键取 `nightly-<git sha>`。同一晚重复触发（手动补跑、timer 抖动、机器休眠后 Persistent=true
#    补投）会命中服务端的重放，不会再排一轮构建；换提交才产生新执行。
# 2) 结果缓存按 tar+config 的内容判定，**同一个提交跑第二次会直接拿到 cached verdict、不建 VM**。
#    这是特性不是故障；要看真实执行就换提交，别在这里加 --force 绕缓存。
set -euo pipefail

usage() {
	cat >&2 <<'USAGE'
usage: nightly.sh --project <id> --src <项目目录> [选项]

  --project <id>   服务端项目 id（用 `pve-ci project list` 查，别猜）
  --src <dir>      被测项目目录；tar 的根目录就是它（v3 语义，指到仓库根会得到 config_invalid）
  --bin <path>     pve-ci 可执行文件（默认 PATH 里的 pve-ci）
  --timeout <dur>  run wait 总超时（默认 45m）
  --keep-tar       保留临时 tar（排障用；默认退出即删）

需要环境变量 PVE_CI_SERVER / PVE_CI_TOKEN（runner PAT）与 PVE_CI_CACERT（自签证书时）。
凭据一律走环境文件或 EnvironmentFile，不写进命令行——ps 能看到 argv。
USAGE
	exit 1
}

project="" src="" bin="" timeout="" keep_tar=0
while [ $# -gt 0 ]; do
	case "$1" in
		--project) [ $# -ge 2 ] || usage; project="$2"; shift 2 ;;
		--src)     [ $# -ge 2 ] || usage; src="$2"; shift 2 ;;
		--bin)     [ $# -ge 2 ] || usage; bin="$2"; shift 2 ;;
		--timeout) [ $# -ge 2 ] || usage; timeout="$2"; shift 2 ;;
		--keep-tar) keep_tar=1; shift ;;
		-h|--help) usage ;;
		*) usage ;;
	esac
done

# 旗标优先，其次环境变量：systemd 单元里写 `ExecStart=.../nightly.sh` 就够了，
# 项目 id 与目录这些部署事实全部放 /etc/pve-ci/nightly.env——与 watch 单元同一个口径，
# 单元本身不含任何部署相关字面量（改项目不用改单元，也不用 systemctl daemon-reload 之外的动作）。
project="${project:-${PVE_CI_NIGHTLY_PROJECT:-}}"
src="${src:-${PVE_CI_NIGHTLY_SRC:-}}"
bin="${bin:-${PVE_CI_NIGHTLY_BIN:-pve-ci}}"
timeout="${timeout:-${PVE_CI_NIGHTLY_TIMEOUT:-45m}}"
[ -n "$project" ] || { echo "nightly: --project 或 PVE_CI_NIGHTLY_PROJECT 必须给一个" >&2; exit 1; }
[ -n "$src" ] || { echo "nightly: --src 或 PVE_CI_NIGHTLY_SRC 必须给一个" >&2; exit 1; }
[ -d "$src" ] || { echo "nightly: 项目目录不存在：$src" >&2; exit 1; }
command -v "$bin" >/dev/null 2>&1 || { echo "nightly: 找不到 $bin" >&2; exit 1; }
[ -n "${PVE_CI_SERVER:-}" ] || { echo "nightly: 需要 PVE_CI_SERVER（否则只能靠登录会话，定时任务里不该有）" >&2; exit 1; }
[ -n "${PVE_CI_TOKEN:-}" ] || { echo "nightly: 需要 PVE_CI_TOKEN（runner PAT）" >&2; exit 1; }

# 幂等键的来源。不是 git 仓库时退回按天，仍能挡住同一晚的重复触发，但会在换提交后重跑。
if git -C "$src" rev-parse HEAD >/dev/null 2>&1; then
	sha=$(git -C "$src" rev-parse HEAD)
	key="nightly-${sha}"
	source_id="$sha"
else
	key="nightly-$(date -u +%Y%m%d)"
	source_id="no-git"
fi

# mktemp 模板的 X 必须在末尾：BSD mktemp（macOS）遇到 `XXXXXX.tar` 不报错也不随机化，
# 会原样建出一个固定名字的文件——两个项目同时跑就互相覆盖。
tar_path=$(mktemp "${TMPDIR:-/tmp}/pve-ci-nightly-XXXXXX")
cleanup() {
	if [ "$keep_tar" = "1" ]; then echo "nightly: 保留临时 tar $tar_path" >&2; else rm -f -- "$tar_path"; fi
}
trap cleanup EXIT

echo "nightly: project=$project src=$src source=$source_id key=$key" >&2

# .git 与常见构建产物不进快照：快照根是被测项目目录，塞进版本库历史只会白涨上传体积。
tar -C "$src" --exclude .git --exclude node_modules --exclude dist --exclude build -cf "$tar_path" .

# 每次 CLI 调用都先收住输出与退出码再解析：`cmd 2>&1 | sed` 这种写法在 set -euo pipefail 下
# 会让失败直接被 set -e 掐掉，报错文本连同 sed 一起丢，最后只剩一个裸退出码——排障时无从下手。
upload_out=$("$bin" snapshot upload --project "$project" --file "$tar_path" 2>&1) || {
	echo "nightly: snapshot upload 失败：$upload_out" >&2; exit 1; }
tar_sha=$(printf '%s' "$upload_out" | sed -n 's/.*tarSha=\([0-9a-f]\{64\}\).*/\1/p')
[ -n "$tar_sha" ] || { echo "nightly: snapshot upload 没回 tarSha：$upload_out" >&2; exit 1; }

# 生效配置从服务端读，不自己算哈希：括号里那个是本地文件哈希，填进 submit 必然 config_invalid。
cfg_out=$("$bin" config list --project "$project" --limit 1 2>&1) || {
	echo "nightly: config list 失败：$cfg_out" >&2
	echo "         先确认项目已由人发布 ci.json；服务端若是 0.1.0（没有 config list），需升级到 v0.1.1" >&2
	exit 1; }
config_sha=$(printf '%s' "$cfg_out" | tr -d '\n ' | sed -n 's/.*"sha":"\([0-9a-f]\{64\}\)".*/\1/p')
[ -n "$config_sha" ] || { echo "nightly: 配置清单里没有 sha：$cfg_out" >&2; exit 1; }

sub_out=$("$bin" run submit --project "$project" --tar-sha "$tar_sha" --config-sha "$config_sha" \
	--idempotency-key "$key" --json 2>&1) || {
	echo "nightly: run submit 失败：$sub_out" >&2; exit 1; }
run_id=$(printf '%s' "$sub_out" | tr -d '\n ' | sed -n 's/.*"runId":"\([^"]*\)".*/\1/p')
[ -n "$run_id" ] || { echo "nightly: run submit 没回 runId：$sub_out" >&2; exit 1; }
echo "nightly: submitted run=$run_id" >&2

# verdict 从 stdout 的一帧 JSON 读；退出码按 failureClass 映射（0 才是通过）。
# 落盘用 mktemp 而不是 /tmp 下的固定名：共享 /tmp 里固定路径可被抢先创建（symlink），
# 两个项目同时跑也会互相覆盖。
verdict_path=$(mktemp "${TMPDIR:-/tmp}/pve-ci-nightly-verdict-XXXXXX")
set +e
"$bin" run wait --run-id "$run_id" --timeout "$timeout" >"$verdict_path" 2>&1
wait_rc=$?
set -e
echo "nightly: run=$run_id wait_rc=$wait_rc verdict=$(tr -d '\n ' <"$verdict_path" | cut -c1-260)" >&2
rm -f -- "$verdict_path"
exit "$wait_rc"
