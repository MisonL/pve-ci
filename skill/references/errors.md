# failureClass → 动作

| exit | failureClass | retryable | 动作 |
|---|---|---|---|
| 0 | (passed) | false | 无需动作 |
| 5 | no_change | false | 身份未变，产物未重建；可直接引用缓存 verdict |
| 10 | test_failed | false | 读 logs 定位失败断言；修代码/修断言，严禁重跑同一身份 |
| 10 | test_timeout | false | 读 logs 与步骤超时点；测试逻辑卡死按失败处理 |
| 20 | infra_failed | true | 看 errorKind：capacity/build/reconcile/cleanup；预算内 CLI 自动重试一轮 |
| 20 | infra_timeout | true | 同上；若带 poisoned 标记则 VM 已不可信，等自动销毁 |
| 20 | cancelled | false | 人工中断；确认 teardown 完成（status --json） |
| 20 | aborted | false | 终态不明（unknown_op）；先 status --reconcile 再定 |
| 22 | (queue/lock) | false | 已有 leader；mode=attach 等结果或排队 |
| 30 | (schema) | false | ci.json/参数校验失败；按 stderr 修配置，不应重试 |
| 40 | (preflight) | false | 按 references/preflight.md 逐项处置 |
| 130 | cancelled | false | 收到 SIGINT；确认 teardown 完成后重跑 |
| 4 | (escape) | false | 逃生舱预览；需 --execute --yes 才执行 |
