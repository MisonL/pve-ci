# PR #10 机器评审行内意见留痕（Sourcery，13 条）

抓取时间 2027-01-01，来源 `gh api repos/MisonL/pve-ci/pulls/10/comments`
（过滤 `user.login == "sourcery-ai[bot]"`，共 13 条，同批时间戳 `2027-01-01T00:13:16Z`，
覆盖 head `27f48b4` 及之前）。

**为什么把机器评审原文放进仓库**：两路人工评审者都没有这份原始输入（它们只能读我自己的处置
文本），所以「处置是否忠实于原意见」这件事此前无人可复核。第 7 轮评审明确把这条记为
「不可复核，除非作者导出」，本文件就是那次导出。

**规范化说明（别把这份当逐字节原件）**：去掉了 bot 的严重度图标（本仓库约定文档不用 emoji），
严重度文字（高/中/低）与意见正文保留。逐字节原文以 PR 线程为准：
<https://github.com/MisonL/pve-ci/pull/10>。

后续 head（`c5a55c1`/`18cef61`/`1670167`/`949e199`/`905316c`/`b3f99cd`）**Sourcery 未再评审**：
它的 check summary 是「your pull request changes 2,628 lines, which is over the Open Source
limit of 2,500 lines」——即本 PR diff 超过其开源行数上限后就不再运行。那几批改动由两路独立
人工评审 + 作者故障注入承担。`CodeRabbit` 则是「reviews are disabled for this base branch」。

## 处置索引（与正文同批，逐条对应下方原文）

- `internal/credential/credential.go:50` —— 已修：新增 `prefixShaped`（已知前缀 + 高熵体一律算凭据，不看占位符词）。口径**必须按前缀分开**，而按前缀的体部字符类对照表只有一份，在 `internal/source/secret_prefix_e2e_test.go` 文件头（本条不重抄——上一版我在这里重抄过一次，同一行里把 `sk_live_` 写成 `{16,}` 又写成 `{20,}`，自相矛盾）：直规则体部**允许**下划线的前缀，收紧前后都能拦，本次收口对它们属纵深防御；体部**不允许**下划线的前缀，一个下划线就把连续段截断、直规则不命中，端到端只剩本函数这一层，对它们属真正的端到端修复。另注：**大小写不是缺口**（直规则匹配的是 ASCII 小写 + Unicode 折叠后的视图）。两层现都有测试钉住：摘掉 `prefixShaped` 后 credential 与 source 两条用例同时变红；反向（过判一切）也已验证会红。
- `internal/server/handlers_runs.go:281（跨项目泄露）` —— 已收紧：depth/headQueuedForSeconds 统一为集群口径并带 scope，标识类字段按可见项目裁剪；裁决写进 spec §12.2。
- `internal/worker/queue.go:70` —— 已修：AttachRun 增加 follower 侧 `AND state='queued'`，关掉「被领走后仍挂成 follower → 重复执行」窗口；配 TestAttachRunRefusesStartedFollower。
- `internal/server/handlers_runs.go:150` —— 不修，登记为已知边界：一期无按项目的公平份额与配额（spec 排二期），本 PR 不塞自制配额；写进 usage.md 优先级口径与 operations §6.2。
- `internal/worker/coalesce.go:30` —— 已修：抬升失败写 worker 日志不再吞；且只在 leader 仍 queued 时抬。
- `cmd/pve-ci/watch_cmd.go:396` —— 已修：capacity 响应缺 queue 段时报 queue_check_failed 且 queueChecked:false，不冒充健康；阈值边界钉成严格大于。
- `internal/server/handlers_admin.go:658` —— 已由集群口径统一关闭（同上第一条）：非管理员也能看到全队列 depth，积压不再因可见集而被隐藏。
- `internal/store/store.go:609` —— 已修：被挂靠的 follower 改为报它等的 leader 的排位与长度；TestGetRunFollowerReportsLeaderPosition。
- `internal/server/handlers_runs.go:281（查询失败看起来成功）` —— 已修：新增 queueStatus:"unavailable" 区分「合法缺席」与「读不到」；TestGetRunMarksQueueReadFailure。
- `internal/server/handlers_runs.go:282` —— 已修：QueuePosition 改为一次读同时返回排位与长度，杜绝「排第 4 / 共 2 条」；TestQueuePositionReturnsDepthFromSameRead。
- `internal/store/store.go:1391` —— 已修：ProjectImpact 的存在性检查与计数并入同一事务（本库 DSN 带 _txlock=immediate）；并注明该用例只钉住「删后不得回全零预览」，未钉事务性。
- `internal/store/store.go:1384` —— 不同意，按设计接受：预览语义是「级联清哪些子表、各多少行」，被删的项目行由 project 字段点名、不另计一个 1；计入反而诱导把各字段相加当总行数。
- `internal/worker/coalesce_priority_test.go:63` —— 已修：TestCoalesceNeverLowersPriority 补 `plain.AttachedTo == high.ID` 断言——原先合并彻底坏掉它也照样绿。注入验证：短路合并分支后它与 RaisesLeaderPriority 一起变红。

## 原文（13 条，按文件与行号）

### internal/credential/credential.go:50

提交上下文：27f48b4（`html_url` 见 PR 线程）

** 高 · 凭据扫描会漏掉真实令牌**

如果上传的令牌使用了未列出的前缀，或以允许的下划线结尾，并且还包含占位符标记，`TokenPrefixRe.MatchString` 就会继续执行占位符检查，因此 `LooksLikeCredential` 会将该令牌视为占位符，上传扫描器也就会放行它。

扩展 `TokenPrefixRe`，使其能够识别所述令牌格式及其末尾的下划线。

<details>
<summary>Original comment in English</summary>

** High · Credential scan misses real tokens**

When an uploaded token uses an omitted prefix or ends in an allowed underscore, and also contains a placeholder marker, `TokenPrefixRe.MatchString` falls through to the placeholder check, so `LooksLikeCredential` treats the token as a placeholder and the upload scanner allows it through.

Extend `TokenPrefixRe` to recognize the cited token formats and their trailing underscores.

</details>

 Addressed in c5a55c152bac70fc4e14d2ef6032890a79a4dd43: The new `prefixShaped` check recognizes the known token prefixes without requiring a trailing boundary, so suffixed forms and trailing underscores are caught before placeholder filtering.
### internal/server/handlers_runs.go:281

提交上下文：27f48b4（`html_url` 见 PR 线程）

** 中 · 跨项目队列活动泄露**

当非组织管理员读取其有权访问的项目中的排队 run 时，`getRun` 调用 `QueuePosition` 和 `QueueStats` 时未指定项目筛选条件，随后便向仅获准读取自己项目 run 的调用者返回全局位置和队列深度。由于 `queuedCandidates` 会将 nil 项目列表视为不受限制，该调用者可以获知整个集群的排队 run 数量，以及自己相对于其他项目的排位。

将返回的位置和深度限制为调用者可读取的项目，或者明确授权将全局队列汇总信息作为跨项目元数据返回。

`internal/server/handlers_runs.go:282` 处也有此问题。

<details>
<summary>Original comment in English</summary>

** Medium · Cross-project queue activity leaks**

When a non-org-admin reads a queued run in a project they can access, `getRun` calls `QueuePosition` and `QueueStats` without a project filter, then returns the global position and depth to a caller authorized to read only their own project’s run. Since `queuedCandidates` treats a nil project list as unrestricted, that caller learns the cluster-wide queued-run count and their rank relative to other projects.

Restrict the returned position and depth to projects the caller can read, or explicitly authorize global queue aggregates as cross-project metadata.

Also at `internal/server/handlers_runs.go:282`.

</details>

 Addressed in 18cef61a219cc23907199666c7747a0e251824d4: The endpoint explicitly defines queue position and depth as cluster-wide, and the documentation identifies those aggregates as cluster-scoped metadata; it withholds other runs’ identifiers and project names unless authorized.
### internal/worker/queue.go:70

提交上下文：27f48b4（`html_url` 见 PR 线程）

** 中 · 合并的 run 可能执行两次**

如果 worker 在新 run 创建后、合并关联完成前领取了该 run，它就可能在 `attachToLeader` 将其关联之前先行领取新建的 run；随后 `AttachRun` 仍允许这个已经开始运行的 run 成为 follower，而其执行过程会独立于 leader 继续进行。两个 run 会执行相同的合并输入。

确保创建和关联操作相对于领取操作是原子的；或者，仅当 follower 仍处于排队状态时才允许关联，并确保关联失败不会导致其仍可独立运行。

<details>
<summary>Original comment in English</summary>

** Medium · Coalesced run can execute twice**

When a worker claims the new run between its creation and the coalescing attachment, the worker can claim the newly created run before `attachToLeader` attaches it; `AttachRun` then allows the already-running run to become a follower, while its execution continues independently of the leader. Both runs execute the same coalesced input.

Make creation/attachment atomic with respect to claiming, or make attachment conditional on the follower still being queued and ensure a failed attachment cannot leave it independently runnable.

</details>

 Addressed in 18cef61a219cc23907199666c7747a0e251824d4: `AttachRun` now updates only followers still in `queued` state, so a run already claimed by a worker cannot become a follower while continuing to execute independently.
### internal/server/handlers_runs.go:150

提交上下文：27f48b4（`html_url` 见 PR 线程）

** 中 · 提交者可能饿死其他项目**

当项目范围内的提交者反复以优先级 10 提交 run 时，`submitRun` 只检查 `ActionSubmitRun` 权限和 0–10 的取值范围，就将调用者指定的优先级传给集群范围的调度器。项目提交者可以反复提交优先级为 10 的 run，使其插队到其他项目优先级较低的任务之前，导致其他项目的队列任务一直得不到处理。

仅允许获授权的角色设置较高优先级，或者实施项目级限制和公平共享调度。

<details>
<summary>Original comment in English</summary>

** Medium · Submitters can starve other projects**

When a project-scoped submitter repeatedly submits runs with priority 10, `submitRun` checks only `ActionSubmitRun` and the 0–10 range before passing the caller’s priority to the cluster-wide scheduler. A project submitter can repeatedly submit priority-10 runs that jump ahead of other projects’ lower-priority work, starving their queue.

Restrict elevated priorities to an authorized role or apply per-project limits and fair-share scheduling.

</details>
### internal/worker/coalesce.go:30

提交上下文：27f48b4（`html_url` 见 PR 线程）

** 中 · 优先级更新失败却未报告**

如果 `AttachRun` 成功，但 `RaisePriority` 失败，而 follower 查询成功，`attachToLeader` 会返回 `GetRun` 查到的 follower，而不是 `RaisePriority` 的错误。因此 `Submit` 会报告成功，但 leader 仍保持原有优先级，请求的优先级也不会生效。

`attachToLeader` 应返回 `RaisePriority` 的错误，而不是返回 follower。

`internal/worker/coalesce.go:29` 处也有此问题。

<details>
<summary>Original comment in English</summary>

** Medium · Priority updates fail silently**

When `AttachRun` succeeds but `RaisePriority` fails and the follower lookup succeeds, `attachToLeader` returns the follower from `GetRun` instead of the `RaisePriority` error, so `Submit` reports success while the leader keeps its old priority and the requested priority has no effect.

Return the `RaisePriority` error from `attachToLeader` instead of returning the follower.

Also at `internal/worker/coalesce.go:29`.

</details>

 Addressed in 167016787d77861734b1c5e7779743f6534ac328: The current code logs a `RaisePriority` failure instead of silently returning success without notice; it intentionally preserves the successful coalesced submission rather than returning that error.
### cmd/pve-ci/watch_cmd.go:396

提交上下文：27f48b4（`html_url` 见 PR 线程）

** 中 · 缺少队列数据却显示正常**

当 watch 收到成功的容量响应，但响应中没有 `queue` 字段时，如果 `doc.Queue` 为 nil，`queueBacklogFinding` 会让 `worstWait` 保持为负数，因此不会生成任何发现；与此同时，`runWatch` 报告 `queueChecked:true`，队列看起来也一切正常。

应将缺少 `queue` 字段视为队列检查失败，而不是空队列。 

`cmd/pve-ci/watch_cmd.go:396-403` 和 `internal/server/handlers_admin.go:687` 处也有此问题。

<details>
<summary>Original comment in English</summary>

** Medium · Missing queue data appears healthy**

When watch receives a successful capacity response without the `queue` field, `queueBacklogFinding` leaves `worstWait` negative when `doc.Queue` is nil, so it returns no finding while `runWatch` reports `queueChecked:true` and the queue appears healthy.

Treat a missing `queue` field as a failed queue check rather than as an empty queue.

Also at `cmd/pve-ci/watch_cmd.go:396-403`, `internal/server/handlers_admin.go:687`.

</details>

 Addressed in c5a55c152bac70fc4e14d2ef6032890a79a4dd43: `queueBacklogFinding` now treats a missing or null `queue` field as `queue_check_failed`, so watch no longer reports that response as a healthy empty queue.
### internal/server/handlers_admin.go:658

提交上下文：27f48b4（`html_url` 见 PR 线程）

** 中 · 隐藏的积压看起来正常**

当 watch 使用项目范围的令牌，且某个无权读取的项目中的排队 run 成为集群瓶颈时，`capacity` 会将队列统计信息限制在令牌可读取的项目范围内，因此 watch 无法获得该不可访问积压的信息，并会报告队列正常。

应让 watch 检测项目范围的队列统计信息是否不足以判断整个集群的队列健康状况，并将该检查报告为未完成。

`cmd/pve-ci/watch_cmd.go:380` 和 `internal/server/handlers_admin.go:687` 处也有此问题。

<details>
<summary>Original comment in English</summary>

** Medium · Hidden backlog appears healthy**

When watch uses a project-scoped token and an unreadable project's queued run is the cluster bottleneck, `capacity` filters queue statistics to projects the token can read, so watch receives no data for the inaccessible backlog and reports the queue healthy.

Make watch detect when project-scoped queue statistics cannot establish cluster-wide queue health and report the check as incomplete.

Also at `cmd/pve-ci/watch_cmd.go:380`, `internal/server/handlers_admin.go:687`.

</details>

 Addressed in c5a55c152bac70fc4e14d2ef6032890a79a4dd43: Capacity now includes the cluster-wide queue head's wait duration for all readers, and watch uses that value to detect a hidden backlog rather than relying only on project-filtered counts.
### internal/store/store.go:609

提交上下文：27f48b4（`html_url` 见 PR 线程）

** 中 · 排队的 follower 没有队列位置**

当一个 run 作为 follower 被合并时，`queuedCandidates` 会排除 `attached_to` 非空的 run，因此 `QueuePosition` 无法找到该 follower；即使它的 leader 正在队列中等待，`getRun` 也不会包含任何队列字段。

让 `QueuePosition` 返回排队中 follower 的 leader 位置，而不是排除该 follower。

`internal/server/handlers_runs.go:281` 和 `internal/store/store.go:685` 处也有此问题。

<details>
<summary>Original comment in English</summary>

** Medium · Queued followers lack queue position**

When a run is coalesced as a follower, `queuedCandidates` excludes runs with a nonempty `attached_to`, so `QueuePosition` cannot find the follower and `getRun` omits both queue fields even though its leader is waiting in the queue.

Have `QueuePosition` report a queued follower's leader position instead of excluding the follower.

Also at `internal/server/handlers_runs.go:281`, `internal/store/store.go:685`.

</details>
### internal/server/handlers_runs.go:281

提交上下文：27f48b4（`html_url` 见 PR 线程）

** 中 · 队列查询失败却看起来成功**

如果队列位置或队列统计查询失败，而 run 摘要查询成功，`getRun` 就会跳过队列字段，或以 HTTP 200 返回摘要。因此，调用者无法区分队列查询失败与响应中没有队列位置这两种情况。

应将队列查询错误显式返回，而不是返回缺少队列字段的成功摘要。

`internal/server/handlers_runs.go:282` 处也有此问题。

<details>
<summary>Original comment in English</summary>

** Medium · Queue lookup failures look successful**

When a queue-position or queue-stats query fails while the run summary lookup succeeds, `getRun` skips queue fields or returns the summary with HTTP 200, so callers cannot distinguish a queue lookup failure from a response with no queue position.

Surface queue lookup errors instead of returning a successful summary that omits the queue fields.

Also at `internal/server/handlers_runs.go:282`.

</details>
### internal/server/handlers_runs.go:282

提交上下文：27f48b4（`html_url` 见 PR 线程）

** 中 · 队列位置大于队列深度**

如果 worker 在位置查询和深度查询之间领取或以其他方式移除了队列项，`getRun` 会通过两个独立查询获取位置和深度。因此，响应可能混合不同队列状态的值，显示位置大于队列深度。

应从同一个一致的队列快照中读取队列位置和深度。

<details>
<summary>Original comment in English</summary>

** Medium · Queue position exceeds depth**

When a worker claims or otherwise removes a queue entry between the position and depth queries, `getRun` obtains the position and depth in separate queries, so the response can combine values from different queue states and show a position greater than the depth.

Read the queue position and depth from one consistent queue snapshot.

</details>
### internal/store/store.go:1387

提交上下文：27f48b4（`html_url` 见 PR 线程）

** 中 · 删除后预览可能显示为零**

如果项目删除在 `GetProject` 成功之后、影响计数查询之前提交，`ProjectImpact` 会在不同的数据库操作中检查项目是否存在并统计记录；并发删除可能在两者之间提交，导致计数查询查不到任何记录，接口却对一个已不存在的项目返回成功且所有计数均为零的预览。

应在同一个数据库事务和快照中读取项目是否存在以及所有影响计数。

<details>
<summary>Original comment in English</summary>

** Medium · Preview can report zero after deletion**

When a project deletion commits after `GetProject` succeeds but before the impact counts run, `ProjectImpact` checks project existence and counts rows in separate database operations; a concurrent delete can commit between them, so the count query sees no rows and the endpoint returns a successful all-zero preview for a project that no longer exists.

Read project existence and all impact counts from the same database transaction and snapshot.

</details>
### internal/store/store.go:1425

提交上下文：27f48b4（`html_url` 见 PR 线程）

** 低 · 预览未计入项目记录**

当管理员预览删除一个现有项目时，`ProjectImpact` 从未统计项目记录本身，尽管 `DeleteProject` 会将其删除。因此，对每个项目，预览显示的删除记录数都会少 1。

在 `ProjectImpact` 及其 SQL 中加入项目记录计数，使预览涵盖 `DeleteProject` 删除的所有表。

<details>
<summary>Original comment in English</summary>

** Low · Preview omits project row**

When an administrator previews deletion of an existing project, `ProjectImpact` never counts the project row, although `DeleteProject` deletes it, so the preview underreports the rows deleted by one for every project.

Add a project-row count to `ProjectImpact` and its SQL so the preview covers every table deleted by `DeleteProject`.

</details>

 Addressed in 167016787d77861734b1c5e7779743f6534ac328: The preview SQL includes the project row as `SELECT 'project', 1`, and the project identifier is represented in the response's `project` field.
### internal/worker/coalesce_priority_test.go:63

提交上下文：27f48b4（`html_url` 见 PR 线程）

** 中 · 合并回归未被发现**

如果第二次提交不再关联到现有 leader，`TestCoalesceNeverLowersPriority` 会忽略第二次提交的结果，随后只检查原来的 leader。如果合并不再将该次提交关联到 leader，leader 仍会保持优先级 8，测试依然会通过。

在检查 leader 的优先级之前，断言第二次提交已关联到 `high.ID`。

<details>
<summary>Original comment in English</summary>

** Medium · Coalescing regression passes unnoticed**

When the second submit stops attaching to the existing leader, `TestCoalesceNeverLowersPriority` ignores the result of the second submit, then checks only the original leader. If coalescing stops attaching that submit to the leader, the leader remains at priority 8 and the test still passes.

Assert that the second submit is attached to `high.ID` before checking the leader's priority.

</details>
hint: if you need to wait for this pull request to be reviewed, merged, or closed before continuing, use this instead of polling:
    gh event listen --resource https://github.com/MisonL/pve-ci/pull/10 --event com.github.pull_request.review.submitted.v1,com.github.pull_request.state.changed.v1
  - It prints the first event as a JSON line on stdout and exits; run it again to wait for the next one.
  - Add `--timeout` to stop waiting after a while, for example `--timeout 30m`; it then exits with status 8.
  - Events carry no details; read the pull request to see what changed.
  - It misses changes made before it starts, so read the pull request once it is running.
  - See `gh event listen --help` for other event types.
