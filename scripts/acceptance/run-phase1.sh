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

say() { printf '\n== %s\n' "$1"; }
fail() { echo "FAIL: $1" >&2; exit 1; }

say "正向：force 提交并等待"
OUT=$($CLI run submit $COMMON --project hello-win --tar-sha "$TAR_SHA" \
  --config-sha "$CONFIG_SHA" --force --idempotency-key "accept-$CONFIG_SHA")
echo "$OUT"
RUN_ID=$(printf '%s' "$OUT" | sed -n 's/.*"runId": *"\([^"]*\)".*/\1/p')
[ -n "$RUN_ID" ] || fail "no runId"
$CLI run wait $COMMON --run-id "$RUN_ID" --timeout 30m > /tmp/accept-verdict.json || fail "wait"
grep -q '"status": *"passed"' /tmp/accept-verdict.json || fail "verdict not passed"
grep -q '"destroyed": *true' /tmp/accept-verdict.json || fail "destroy not proven"
grep -q '"isoDeleted": *true' /tmp/accept-verdict.json || fail "iso delete not proven"

say "事件含 clone_started"
$CLI run logs $COMMON --run-id "$RUN_ID" --step prechecks >/dev/null 2>&1 || true
curl -fsS $CURL_OPTS "$SERVER/v1/runs/$RUN_ID/events" ${BEARER:+-H "Authorization: Bearer $BEARER"} \
  | grep -q 'clone_started' || fail "events missing clone_started"

say "归档摘要与脱敏"
$CLI run artifacts $COMMON --run-id "$RUN_ID" --out /tmp/accept-artifact.tar >/tmp/accept-artifact.sha 2>&1 || true
[ -s /tmp/accept-artifact.tar ] || fail "artifact empty"
if grep -aqE 'PVEAPIToken=[^[]' /tmp/accept-artifact.tar; then fail "artifact leaked token"; fi

say "负向变体（需按 acceptance-phase1.md 注入后逐项重跑）"
echo "已覆盖：正向、事件、归档摘要与脱敏。"
echo "接着按 deploy/lxc/acceptance-phase1.md 的变体表，逐项用 PVE_CI_FAULT 触发并核对 failureClass/退出码。"
