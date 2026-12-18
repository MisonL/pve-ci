#!/bin/sh
# 一期验收：正向链路 + 负向变体（经真实 server 的 HTTP API）。
# 前置：
#   - server 已启动（内网 + TLS），管理员已完成 login（或设置 PVE_CI_TOKEN）
#   - 项目 hello-win、集群、ci.json 已发布；源码 tar 已上传
#   - 负向变体靠 PVE_CI_FAULT_ALLOW=1 + PVE_CI_FAULT=<name> 注入（需重启 server）
# 用法：SERVER=https://... CACERT=... CONFIG_SHA=... TAR_SHA=... ./run-phase1.sh
set -eu
SERVER=${SERVER:?server base URL required}
CACERT=${CACERT:-}
CLI=${CLI:-pve-ci}
COMMON="--server $SERVER"
[ -n "$CACERT" ] && COMMON="$COMMON --cacert $CACERT"
CURL_OPTS=""
[ -n "$CACERT" ] && CURL_OPTS="--cacert $CACERT"
TMPDIR_ACCEPT=$(mktemp -d)
trap 'rm -rf -- "$TMPDIR_ACCEPT"' EXIT INT TERM

say() { printf '\n== %s\n' "$1"; }
fail() { echo "FAIL: $1" >&2; exit 1; }

say "正向：force 提交并等待"
OUT=$($CLI run submit $COMMON --project hello-win --tar-sha "$TAR_SHA" \
  --config-sha "$CONFIG_SHA" --force --idempotency-key "accept-$CONFIG_SHA")
echo "$OUT"
RUN_ID=$(printf '%s' "$OUT" | sed -n 's/.*"runId": *"\([^"]*\)".*/\1/p')
[ -n "$RUN_ID" ] || fail "no runId"
VERDICT="$TMPDIR_ACCEPT/verdict.json"
$CLI run wait $COMMON --run-id "$RUN_ID" --timeout 30m > "$VERDICT" || fail "wait"
grep -q '"status": *"passed"' "$VERDICT" || fail "verdict not passed"
grep -q '"destroyed": *true' "$VERDICT" || fail "destroy not proven"
grep -q '"isoDeleted": *true' "$VERDICT" || fail "iso delete not proven"

say "事件含 clone_started"
$CLI run logs $COMMON --run-id "$RUN_ID" --step prechecks > "$TMPDIR_ACCEPT/prechecks.log" || fail "logs"
curl -fsS $CURL_OPTS "$SERVER/v1/runs/$RUN_ID/events" ${BEARER:+-H "Authorization: Bearer $BEARER"} \
  | grep -q 'clone_started' || fail "events missing clone_started"

say "归档摘要与脱敏"
ART="$TMPDIR_ACCEPT/artifact.tar"
rm -f -- "$ART"
$CLI run artifacts $COMMON --run-id "$RUN_ID" --out "$ART" 2> "$TMPDIR_ACCEPT/artifact.err" || fail "artifacts download"
[ -s "$ART" ] || fail "artifact empty"
# 服务端 X-Archive-SHA256 同时打印在 stderr；逐字核对下载字节，截断即失败。
server_sha=$(sed -n 's/.*sha \([0-9a-f]\{64\}\).*/\1/p' "$TMPDIR_ACCEPT/artifact.err" | head -1)
[ ${#server_sha} -eq 64 ] || fail "server archive sha missing from artifact output"
actual_sha=$(shasum -a 256 "$ART" 2>/dev/null | awk '{print $1}' || sha256sum "$ART" | awk '{print $1}')
[ "$actual_sha" = "$server_sha" ] || fail "artifact sha mismatch: $actual_sha != $server_sha"
if grep -aqE 'PVEAPIToken=[^[]' "$ART"; then fail "artifact leaked token"; fi

say "负向变体（需按 acceptance-phase1.md 注入后逐项重跑）"
echo "已覆盖：正向、事件、归档摘要与脱敏。"
echo "接着按 deploy/lxc/acceptance-phase1.md 的变体表，逐项用 PVE_CI_FAULT 触发并核对 failureClass/退出码。"
