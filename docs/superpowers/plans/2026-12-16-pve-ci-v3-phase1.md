# pve-ci v3 一期实施计划（LXC 单机 · v3.8）

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [x]`) syntax for tracking.

**Goal:** 在 PVE 的 LXC 里跑 `pve-ci server` 单进程，用 SQLite + 本地目录提供 API/UI/内嵌 worker，只接 `examples/hello-win`，构建经 Windows CI 实例，跑通"提交 → 构建 → 克隆 VM → 测试 → verdict → 销毁 → 归档"并留下可核对证据。

**Architecture:** `server`（API/UI/本地账号）、`store`（SQLite）、`runner`（包装 v1 pipeline）、`worker`（进程内领取 run、VMID、合并、reconcile、reaper）、`buildbackend`（一期只做 `windows-ci`）、宿主访问经 root 侧白名单 `pve-ci-host`。

**Tech Stack:** Go 1.27；`net/http`；`modernc.org/sqlite`；现有 `internal/pipeline`、`internal/pvetransport`、`internal/staging`、`internal/guestassets`；SQLite WAL；systemd。

**Spec:** `docs/superpowers/specs/2026-12-15-pve-ci-v3-architecture-design.md`（§25 硬契约、§25.8 范围外、附录 A 状态/事件、附录 B 表名）。

## Global Constraints

- 模块 `github.com/MisonL/pve-ci`；Apache-2.0；无 CGO。
- 一期：一个项目（`examples/hello-win`）、一个集群、`maxParallel=1`；同 `pre_key+flags` 合并/attach，不同内容排队；不做预热 spare。
- 一期不做（spec §25.8）：调度器、`local` 后端、PVE API token/transport、池/ACL、多集群、Postgres/对象存储/远程 worker、模板自动创建。
- 部署：unprivileged LXC（`192.0.2.10`/`vmbr0`），测试 VM 走 NAT `vmbr-ci`/`198.51.100.0/24`（网关 CT `192.0.2.11`/`198.51.100.1`）；LXC/CT 的 VMID 在 900–999 之外。
- 宿主访问（spec §16.2）：客户端只发裸动词，ssh destination 之后不加 `--`；`authorized_keys` 是 `command="sudo /usr/local/sbin/pve-ci-host",restrict,from="192.0.2.10"`；sudoers drop-in 两行（`Defaults:pve-ci env_keep += "SSH_ORIGINAL_COMMAND"` + 单条规则），装为 `/etc/sudoers.d/pve-ci`；逐动词参数元组、标志由 host 常量决定、`qm-guest-exec` 用条数行元组；wrapper 是唯一宿主出口。
- 构建机：`lan`（默认）/`nat`，防火墙默认关闭（用户拍板）；专用非管理员账户，key 放 `%USERPROFILE%\.ssh\authorized_keys`；`C:\ci\runs\<runId>`、串行、20 分钟超时、无 PVE 凭据；主机/端口来自 server 配置 `Build.WindowsCI`。
- runID 的 slug 段用 project slug 去连字符（`hello-win` → `hellowin`），与 v1 正则一致。
- 状态：中间态用附录 A，终态一律 `state='done'` + verdict；无 `attached` 状态，follower 保持 `queued` + `attached_to=<根 leader>`；队列过滤 `attached_to = ''`。
- 表名：`vm_allocation`、`lease`、`event`、`idempotency_key`、`run_attempt`。
- 事件单一事实源 `journal.View`；写失败不得执行破坏性操作（clone/stop/start/destroy/ISO 删除/spare/supervisor/reconcile/reap）。
- 任何 destroy 前复核 HMAC 标记且 purpose 绑定 vmid。
- 快照：上传即校验 + 解包再校验；`tar_sha` 与 `content_sha` 分开；`(project, tar_sha)` 唯一；快照内 `ci.json` 永不执行；执行配置经 `store.GetCIConfig` 直读（不物化文件）。
- 标识符先过 `internal/schema`。
- 失败分类/退出码：10/20/22/30/50；仅 `build_infra_failed` 重试 ≤2（30s/2m）；队列截止到达判 `queue_refused`。
- 单写者：`server.cmd` 唯一持锁（复用 `lock.Acquire(dir, LeaseSpec)`）；worker 不取锁。
- 故障注入只经 `internal/faults`（env 双门控 `PVE_CI_FAULT_ALLOW=1` + `PVE_CI_FAULT=<name>`），名字闭集 `journal_fail/after_candidate/build_unreachable`；生产默认不触发。
- 核心不出现内网 IP、绝对 home、用户名、公司名、项目名；白名单：`C:\ci\`、`testdata/`、`examples/`、`docs/`、`github.com/MisonL/pve-ci`。
- 每任务先写失败测试（真实断言、`ctx := context.Background()` 写全）、看它红，再实现；`go test ./...` 全绿才完成。
- 测试夹具约定：`internal/testutil`（非 `_test` 文件）导出 `Hex64(seed) string`、`ExitErr(code) error`、`Entry{Name string; Type byte}`、`MkTar/MkTarBody/MkTarMode/MkTarWithPax/MkTarWithGnuLongName`（返回 tar 文件路径）；包内 fixture（`openTempAt`、`mkRun`、`openSource`、`newAuth`、`newRunnerFx`、`newWorkerFx`、`newServerFx`、`fakeExec`、`clock`）放各自 `*_test.go`。

## Review Focus

1. 畸形快照（两种分隔符、`..`、末尾点空格、保留名、重复路径、PAX 长名、炸弹、跨项目）→ Task 3。
2. 写不进去（SQLite/journal 失败）→ Task 1/6/7 断言不 clone/destroy/删 ISO。
3. 关键点死掉（candidate 后崩溃、kill -9、重启）→ Task 7。
4. 产物不可信（残缺/哈希不符/编译失败被当 infra）→ Task 4/6。
5. 越权（他人 run/日志/取消/成员/PAT 残留/双凭据）→ Task 2/8。

---

## Task 0: 前置（LXC / 网络 / wrapper / 构建机 / 割接）

**Files:** `deploy/pve-host/{pve-ci-host,sudoers.pve-ci,authorized_keys.example,selftest.sh}`、`deploy/lxc/README.md`

- [x] **Step 1: 盘点**：PVE 必须 `<pve-manager-version>.x`；**选定 LXC/网关 CT 的 VMID（900–999 之外）并记录**；记录 900–999 存量、模板 899 保护位、thin 水位、ISO 存储、镜像挂载点、登记模板 VMID（写 wrapper 常量）、回滚。

- [x] **Step 2: 网络**：LXC 2C/2G/30G + 路由 `198.51.100.0/24 via 192.0.2.11`；`vmbr-ci` 无上行；网关 CT 双网卡，dnsmasq 只 bind 测试口，`ip_forward` + nftables 默认拒绝。验证：DHCP 可用、网关可达、出站被拒。

- [x] **Step 3: wrapper / sudoers / authorized_keys**
  wrapper 按 spec §16.2 动词表与参数元组：裸动词精确匹配；参数按元组从 stdin 读、多余行 `exit 65`；标志 host 常量；`qm-guest-exec` 先读条数 N（≤64）再读 N 行；校验 `..`/绝对路径/VMID 段/volid 前缀/镜像根/`realpath` 前缀/`iso-put` 上限/`exposure-probe` 网段。
  sudoers 装 `/etc/sudoers.d/pve-ci`（0440 root:root），两行见 Global Constraints。
  `authorized_keys` 用 `command="sudo /usr/local/sbin/pve-ci-host",restrict,from="192.0.2.10"`；控制器专用 ed25519 key + 预置 `known_hosts`（0600）。

- [x] **Step 4: 真实往返自检**（`deploy/pve-host/selftest.sh`，裸动词 + stdin，断言退出码与 stderr 关键字；`sudo -l -U pve-ci` 只有一条规则）
  正例：`qm-list`、`qm-config`（`899`）、`qm-status`（`899`）、`qm-clone`（源 `899`→`950`）、`pvesh-get`（`/nodes/<node>/status`）、`iso-put`（小文件正确帧）、`mirror-put`（正确帧）、`qm-guest-exec`（`950` + 2 行、白名单命令）。
  负例：`qm-set-tags`/`qm-destroy`/`qm-clone` 目标 `899`、`qm-config`（`100`）、`iso-delete`（`100:iso/x`）、`sha256`（`/etc/shadow`）、`exposure-probe`（`8.8.8.8`）、多余行、`iso-put` 长度前缀不符、`mirror-put` 参数行后混裸行、`qm-guest-exec` N 超 64 或命令不在白名单、`scp`/`sftp`。
  补充只读动词正例：`pvesm-list`、`pvesm-path`、`task-status`、`ssh-audit`、`lvs`、`vgs`、`thin-water`、`mirror-get`。最后在 900–999 用一次性 VM 跑 clone/start/stop/destroy。

- [x] **Step 5: Windows CI**：`lan`（`192.0.2.19:8165`）或 `nat`；防火墙默认关闭；专用非管理员账户 + `%USERPROFILE%\.ssh\authorized_keys`；固定 host key；Go + Git Bash。验证交叉编译 hello-win → PE32+ console → 三条 `buildGuards` 全过。未就绪则 Task 12 暂缓。

- [x] **Step 6: 割接**：停 v1 launchd/cron/supervisor；v3 状态目录 `/var/lib/pve-ci`；独立 HMAC key；确认 900–999 无 v1 遗留 VM；记录 v1/v3 fingerprint 不同。

- [x] **Step 7: 提交** `git add deploy && git commit -m "feat: add pve host wrapper and prerequisites"`

---

## Task 1: SQLite 状态库

**Files:** `internal/store/{store.go,schema.sql,store_test.go,store_export_test.go}`、`internal/testutil/testutil.go`、`go.mod`

**Interfaces:**
```go
func Open(path string, opts Options) (*Store, error)
type Options struct{ Now func() time.Time }
func (s *Store) Migrate(ctx context.Context) error
type Event struct{ RunID string; Epoch int; Seq int64; Type string; At time.Time; Data []byte }
type Run struct{ ID, Project, Actor, State, Cluster, AttachedTo string
    Priority, EffectivePriority int
    PreKey, FullKey, EnvFingerprint, BuildEnv, TarSHA, ContentSHA, ConfigSHA, FlagsJSON, IdempotencyKey, RequestHash string
    CreatedAt, StartedAt, FinishedAt, Deadline time.Time; Epoch int; VerdictJSON []byte }
type CreateRunParams struct{ ID, Project, Actor, Cluster, PreKey, TarSHA, ContentSHA, ConfigSHA,
    FlagsJSON, IdempotencyKey, RequestHash string; Priority int; Deadline time.Time }
type Project struct{ ID, Name string }
type Member struct{ ProjectID, UserID, Role string }
type Cluster struct{ ID, Node string }
type AuditRow struct{ At time.Time; Actor, Action, Target, Result string }
var ErrNotFound, ErrDuplicateRun, ErrIdempotencyConflict, ErrStateConflict, ErrNoSlot, ErrLeaseBusy, ErrNoVMID, ErrNotMember error
func (s *Store) RawExecForTest(query string) error // 仅 _test 构建可见（store_export_test.go）
func (s *Store) CreateRun(ctx context.Context, p CreateRunParams) (run *Run, created bool, err error)
func (s *Store) SealRun(ctx context.Context, id, preKey, fullKey, envFingerprint, buildEnv string) error
func (s *Store) AttachRun(ctx context.Context, followerID, leaderID string) error // 挂到根 leader
func (s *Store) GetRun(ctx context.Context, id string) (*Run, error)
func (s *Store) TransitionRun(ctx context.Context, id, from, to string, epoch int) (*Run, error)
func (s *Store) SetVerdict(ctx context.Context, id string, raw []byte) error
func (s *Store) RequestCancel(ctx context.Context, id string) error
func (s *Store) CancelRequested(ctx context.Context, id string) (bool, error)
func (s *Store) AppendAudit(ctx context.Context, actor, action, target, result string, detail map[string]any) error
func (s *Store) NextQueued(ctx context.Context, cluster string, now time.Time) (*Run, error) // attached_to = ''
func (s *Store) ActiveRunByKey(ctx context.Context, project, preKey, flagsJSON string) (*Run, error) // attached_to='' 且 state='queued'（已开跑不再合并）
func (s *Store) FollowersOf(ctx context.Context, leaderID string) ([]*Run, error)
func (s *Store) RecordAttempt(ctx context.Context, runID string, outcome, errText string) (int, error)
func (s *Store) Attempts(ctx context.Context, runID string) (int, error)
func (s *Store) AppendEvent(ctx context.Context, ev Event) (int64, error)
func (s *Store) Events(ctx context.Context, runID string, afterSeq int64) ([]Event, error)
type Lease struct{ Kind, Resource, InstanceID string; Epoch int; ExpiresAt time.Time }
func (s *Store) ClaimLease(ctx context.Context, kind, resource, instanceID string, ttl time.Duration, now time.Time) (*Lease, error)
func (s *Store) RenewLease(ctx context.Context, kind, resource, instanceID string, ttl time.Duration, now time.Time) error
func (s *Store) LeaseOf(ctx context.Context, kind, resource string) (*Lease, error)
func (s *Store) ActiveLeases(ctx context.Context, kind string) ([]Lease, error)
func (s *Store) ReleaseLease(ctx context.Context, kind, resource, instanceID string) error
type Allocation struct{ Cluster string; VMID int; RunID, State string }
func (s *Store) AllocateVMID(ctx context.Context, cluster, runID string, from, to int) (int, error)
func (s *Store) ReleaseVMID(ctx context.Context, cluster string, vmid int, runID string) error
func (s *Store) Allocations(ctx context.Context, cluster string) ([]Allocation, error)
func (s *Store) AllocationOf(ctx context.Context, cluster string, vmid int) (*Allocation, error)
func (s *Store) PutSnapshot(ctx context.Context, p SnapshotRow) error
func (s *Store) GetSnapshot(ctx context.Context, project, tarSHA string) (*SnapshotRow, error)
type SnapshotRow struct{ Project, TarSHA, ContentSHA, Actor string; Size int64; CreatedAt time.Time }
func (s *Store) PutCIConfig(ctx context.Context, project, sha, schemaVersion string, raw []byte) error
func (s *Store) GetCIConfig(ctx context.Context, project, sha string) (*CIConfigRow, error)
func (s *Store) ListCIConfigs(ctx context.Context, project string) ([]CIConfigRow, error)
type CIConfigRow struct{ Project, SHA, SchemaVersion string; Raw []byte; CreatedAt time.Time }
func (s *Store) ListRuns(ctx context.Context, project string, limit int) ([]*Run, error)
func (s *Store) CreateProject(ctx context.Context, id, name string) error
func (s *Store) ListProjects(ctx context.Context) ([]Project, error)
func (s *Store) DeleteProject(ctx context.Context, id string) error
func (s *Store) AddMember(ctx context.Context, projectID, userID, role string) error
func (s *Store) ListMembers(ctx context.Context, projectID string) ([]Member, error)
func (s *Store) RemoveMember(ctx context.Context, projectID, userID string) error
func (s *Store) ProjectRole(ctx context.Context, userID, projectID string) (string, error)
func (s *Store) CreateCluster(ctx context.Context, id, node string) error
func (s *Store) ListClusters(ctx context.Context) ([]Cluster, error)
func (s *Store) ListAudit(ctx context.Context, limit int) ([]AuditRow, error)
func (s *Store) CountAudit(ctx context.Context, action string) (int, error)
func (s *Store) PruneIdempotency(ctx context.Context, before time.Time) (int, error)
```
表：`schema_version`、`runs(attached_to TEXT NOT NULL DEFAULT '')`、`run_attempt`、`event`（`UNIQUE(run_id,epoch,seq)`）、`lease`（`WHERE active=1`）、`vm_allocation`（`WHERE state<>'released'`）、`idempotency_key`（`UNIQUE(actor,project_id,key)`）、`users`、`sessions`、`tokens`、`projects`、`project_members`、`clusters`、`ci_configs`、`source_snapshots`、`audit_log` + 禁改删 trigger。不建 `schedule_fire`。

- [x] **Step 1: 失败测试**
```go
func TestCreateRunIdempotencyTTLAndVMIDReuse(t *testing.T) {
	now := time.Unix(1781000000, 0); s := openTempAt(t, now); ctx := context.Background()
	mk := func(id, rh string) CreateRunParams {
		return CreateRunParams{ID: id, Project: "demo", Actor: "a", Cluster: "c1", PreKey: "pk",
			TarSHA: testutil.Hex64("t"), ContentSHA: testutil.Hex64("c"), ConfigSHA: testutil.Hex64("g"),
			FlagsJSON: "{}", IdempotencyKey: "k1", RequestHash: rh, Priority: 1, Deadline: now.Add(time.Hour)}
	}
	r, created, err := s.CreateRun(ctx, mk("20261216T010203-demo-abcd", "rh1"))
	if err != nil || !created { t.Fatalf("%v %v", created, err) }
	again, created2, err := s.CreateRun(ctx, mk("20261216T010203-demo-abcd", "rh1"))
	if err != nil || created2 || again.ID != r.ID { t.Fatalf("replay: %v %v", created2, err) }
	if _, _, err := s.CreateRun(ctx, mk("20261216T010203-demo-abcd", "rh2")); !errors.Is(err, ErrIdempotencyConflict) { t.Fatalf("diff body: %v", err) }
	if n, err := s.PruneIdempotency(ctx, now.Add(25*time.Hour)); err != nil || n != 1 { t.Fatalf("prune: %d %v", n, err) }
	if _, created3, err := s.CreateRun(ctx, mk("20261216T010203-demo-efgh", "rh2")); err != nil || !created3 { t.Fatalf("reuse: %v %v", created3, err) }
	v, err := s.AllocateVMID(ctx, "c1", r.ID, 900, 999); if err != nil { t.Fatal(err) }
	if err := s.ReleaseVMID(ctx, "c1", v, r.ID); err != nil { t.Fatal(err) }
	if v2, err := s.AllocateVMID(ctx, "c1", r.ID, 900, 999); err != nil || v2 != v { t.Fatalf("reuse vmid: %d %v", v2, err) }
}
func TestQueueFollowerAndLeaseFence(t *testing.T) {
	now := time.Unix(1781000000, 0); s := openTempAt(t, now); ctx := context.Background()
	leader, _ := s.CreateRun(ctx, mkRun("20261216T010203-demo-abcd")); f, _ := s.CreateRun(ctx, mkRun("20261216T010203-demo-efgh"))
	if err := s.AttachRun(ctx, f.ID, leader.ID); err != nil { t.Fatal(err) }
	got, err := s.NextQueued(ctx, "c1", now)
	if err != nil || got.ID != leader.ID { t.Fatalf("leader only: %v %v", got, err) }
	_ = s.TransitionRun(ctx, leader.ID, "queued", "running", leader.Epoch)
	if _, err := s.NextQueued(ctx, "c1", now); !errors.Is(err, ErrNoSlot) { t.Fatal("follower must stay queued") }
	if _, err := s.ActiveRunByKey(ctx, "demo", "pk", "{}"); !errors.Is(err, ErrNotFound) { t.Fatal("follower must not be a merge target") }
	if _, err := s.ClaimLease(ctx, "worker", "c1", "inst1", time.Minute, now); err != nil { t.Fatal(err) }
	if _, err := s.ClaimLease(ctx, "worker", "c1", "inst2", time.Minute, now); !errors.Is(err, ErrLeaseBusy) { t.Fatal("fence") }
	l, err := s.ClaimLease(ctx, "worker", "c1", "inst2", time.Minute, now.Add(2*time.Minute))
	if err != nil || l.Epoch != 2 { t.Fatalf("takeover: %+v %v", l, err) }
	if err := s.RawExecForTest(`DELETE FROM audit_log`); err == nil { t.Fatal("audit delete must abort") }
}
```
- [x] **Step 2: 运行** → FAIL（`undefined: Open`）。
- [x] **Step 3: 实现**：DSN `_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)`；库 0600；`EffectivePriority=priority+min(wait/Hour,10)`；`TransitionRun` 用 `WHERE id=? AND state=? AND epoch=?`；`AttachRun` 若不是根 leader 则改挂根。
- [x] **Step 4: 覆盖清单**：只读目录 `CreateRun` 报错；并发 `AppendEvent` seq 不重；`GetSnapshot` 跨项目 `ErrNotFound`；`SealRun` 后可读；`RecordAttempt` 返回 1/2/3；`Allocations/AllocationOf/ActiveLeases` 命中。
- [x] **Step 5: 提交** `git add internal/store internal/testutil go.mod go.sum && git commit -m "feat: add sqlite store"`

---

## Task 2: 标识符 schema、账号、角色、会话、令牌与审计

**Files:** `internal/schema/{schema.go,schema_test.go}`、`internal/auth/{auth.go,roles.go,auth_test.go,roles_test.go}`、Modify `internal/store/store.go`

**Interfaces:**
```go
// internal/schema
func ValidHex64(s string) bool; func ValidProjectSlug(s string) bool
func ValidRunID(s string) bool;  func ValidClusterID(s string)

// internal/auth
type Subject struct{ ID, Name, OrgRole string }
type Action string // read_run/read_logs/submit_run/cancel_own/cancel_other/publish_config/manage_members/manage_tokens/manage_clusters/read_audit/reap/destroy
func Allowed(orgRole string, a Action) bool
func ProjectAllowed(projectRole string, a Action) bool
func RoleRank(role string) int
func HashPassword(pw string) (string, error); func VerifyPassword(stored, pw string) error
func NewLocal(st *store.Store, now func() time.Time) *Authenticator
func (a *Authenticator) CreateUser(ctx context.Context, name, pw, orgRole string) (id string, err error) // id = "u_<name>"
func (a *Authenticator) DisableUser(ctx context.Context, id string) error
func (a *Authenticator) ChangePassword(ctx context.Context, id, pw string) error
func (a *Authenticator) Login(ctx context.Context, name, pw, ua, ip string) (token, csrf string, err error)
func (a *Authenticator) Authenticate(ctx context.Context, token, bearer string) (*Subject, error)
func (a *Authenticator) Logout(ctx context.Context, token string) error
func (a *Authenticator) CreateToken(ctx context.Context, issuer *Subject, projectID, role string, ttl time.Duration) (id, plain string, err error)
func (a *Authenticator) RevokeToken(ctx context.Context, id string) error
func (a *Authenticator) Audit(ctx context.Context, actor, action, target, result string, detail map[string]any) error
```
- [x] **Step 1: 失败测试**（`*_test.go` 用 `package auth_test`，全部 `auth.` 限定）
```go
func TestIdentifierSchema(t *testing.T) {
	slug := map[string]bool{"demo-app": true, "Demo": false, "a..b": false, "-lead": false, strings.Repeat("a", 65): false}
	for s, ok := range slug { if schema.ValidProjectSlug(s) != ok { t.Fatalf("slug %q", s) } }
	run := map[string]bool{"20261216T010203-demo-abcd": true, "20261216T010203-demo-ABCD": false, "20261216T010203-demoapp-abcd": true, "20261216T010203-hellowin-abcd": true}
	for s, ok := range run { if schema.ValidRunID(s) != ok { t.Fatalf("run %q", s) } }
	cl := map[string]bool{"c1": true, "C1": false, strings.Repeat("a", 33): false}
	for s, ok := range cl { if schema.ValidClusterID(s) != ok { t.Fatalf("cluster %q", s) } }
	for _, bad := range []string{"abc", strings.Repeat("g", 64), strings.ToUpper(testutil.Hex64("x"))} {
		if schema.ValidHex64(bad) { t.Fatalf("%q", bad) }
	}
}
func TestSessionRevocationPaths(t *testing.T) {
	a, clk := newAuth(t); ctx := context.Background()
	adminTok, _, err := a.Login(ctx, "admin", "pw", "ua", "192.0.2.5"); if err != nil { t.Fatal(err) }
	clk.Advance(3 * time.Hour)
	if _, err := a.Authenticate(ctx, adminTok, ""); !errors.Is(err, auth.ErrUnauthenticated) { t.Fatal("idle expiry") }
	adminTok, _, _ = a.Login(ctx, "admin", "pw", "ua", "192.0.2.5"); clk.Advance(13 * time.Hour)
	if _, err := a.Authenticate(ctx, adminTok, ""); !errors.Is(err, auth.ErrUnauthenticated) { t.Fatal("absolute expiry") }
	adminTok, _, _ = a.Login(ctx, "admin", "pw", "ua", "192.0.2.5")
	bobID, _ := a.CreateUser(ctx, "bob", "pw2", "runner")
	bobTok, _, err := a.Login(ctx, "bob", "pw2", "ua", "192.0.2.6"); if err != nil { t.Fatal(err) }
	if err := a.DisableUser(ctx, bobID); err != nil { t.Fatal(err) }
	if _, err := a.Authenticate(ctx, bobTok, ""); !errors.Is(err, auth.ErrUnauthenticated) { t.Fatal("disabled user's session") }
	if _, err := a.Authenticate(ctx, adminTok, ""); err != nil { t.Fatal("admin must stay logged in") }
	if err := a.ChangePassword(ctx, bobID, "pw3"); err == nil { t.Fatal("disabled user cannot change password") }
	_ = a.Logout(ctx, adminTok)
	if _, err := a.Authenticate(ctx, adminTok, ""); !errors.Is(err, auth.ErrUnauthenticated) { t.Fatal("logout") }
}
func TestPATCeilingDisableAndDualCreds(t *testing.T) {
	a, _ := newAuth(t); ctx := context.Background()
	runner := &auth.Subject{ID: "u_r", Name: "r", OrgRole: "runner"}
	if _, _, err := a.CreateToken(ctx, runner, "p1", "admin", time.Hour); !errors.Is(err, auth.ErrForbidden) { t.Fatal("ceiling") }
	admin := &auth.Subject{ID: "u_admin", Name: "admin", OrgRole: "admin"}
	_, plain, err := a.CreateToken(ctx, admin, "p1", "runner", 90*24*time.Hour); if err != nil { t.Fatal(err) }
	if _, err := a.Authenticate(ctx, "", plain); err != nil { t.Fatal(err) }
	if _, _, err := a.CreateToken(ctx, &auth.Subject{ID: "u_x", Name: "x", OrgRole: "runner"}, "p2", "admin", time.Hour); !errors.Is(err, auth.ErrForbidden) { t.Fatal("ceiling 2") }
	if _, err := a.Authenticate(ctx, "sess", plain); !errors.Is(err, auth.ErrAmbiguousCredentials) { t.Fatal("dual creds") }
	uid, _ := a.CreateUser(ctx, "carol", "pw", "runner")
	ctok, _, _ := a.Login(ctx, "carol", "pw", "ua", "192.0.2.7")
	if err := a.ChangePassword(ctx, uid, "pw2"); err != nil { t.Fatal(err) }
	if _, err := a.Authenticate(ctx, ctok, ""); !errors.Is(err, auth.ErrUnauthenticated) { t.Fatal("password change must revoke session") }
	cpat, _, _ := a.CreateToken(ctx, &auth.Subject{ID: uid, Name: "carol", OrgRole: "runner"}, "p1", "runner", time.Hour)
	_ = cpat
	_, cplain, _ := a.CreateToken(ctx, admin, "p1", "viewer", time.Hour)
	_ = a.DisableUser(ctx, "u_admin")
	if _, err := a.Authenticate(ctx, "", cplain); !errors.Is(err, auth.ErrUnauthenticated) { t.Fatal("disabled PAT must 401") }
}
```
- [x] **Step 2: 运行** → FAIL（`undefined: ValidProjectSlug`、`undefined: NewLocal`）。
- [x] **Step 3: 实现**：store 增补 users/sessions/tokens 的读写（CreateUser/GetUserByName/SetStatus/UpdatePasswordDigest、InsertSession/SessionByHash/TouchSession/DeleteUserSessions、InsertToken/TokenByHash/RevokeToken/ListTokens）；PBKDF2-SHA256 ≥600k；session 存 `sha256(token)`+`csrf_hash`，12h 绝对 + 2h 空闲；禁用/改密删会话并吊销 token；移除成员只重算角色（403），不吊销 token；PAT 32B、90 天、签发角色 ≤ 签发者（org 角色仅 org admin；项目角色仅 project admin 且 ≤ 自身）；登录限流 10/min、5 次锁 5 分钟；`Authenticate` 每请求查 `users.status` 与成员关系；禁用用户不允许改密（返回 `ErrForbidden`）。
- [x] **Step 4: 覆盖清单**：改密后旧会话 401；项目 admin 经 `CreateToken` 签 ≤ 自身成功、更高 403；非成员签项目 token 403；成员移除后 PAT 403；`Audit` 写失败返回错误。
- [x] **Step 5: 提交** `git add internal/schema internal/auth internal/store && git commit -m "feat: add identifier schema and local auth"`

---

## Task 3: 源码快照（上传即校验 + 安全解包）

**Files:** `internal/source/{source.go,unpack.go,rules.go,source_test.go,unpack_test.go}`

**Interfaces:**
```go
func NewStore(root string, st *store.Store) *Store
func (s *Store) Save(ctx context.Context, project, actor string, r io.Reader, maxBytes int64) (*store.SnapshotRow, error) // ErrArchiveTooLarge/ErrSecretDetected
func (s *Store) Open(ctx context.Context, tarSHA string) (*os.File, error)
func (s *Store) Path(tarSHA string) (string, error)
type Limits struct{ MaxEntryBytes, MaxTotalBytes int64; MaxEntries int }
func DefaultLimits() Limits
type Manifest struct{ Files map[string]string; TotalBytes int64 }
func Validate(archivePath string, lim Limits) (*Manifest, error)
func Unpack(archivePath, dst, wantTarSHA string, lim Limits) (*Manifest, error)
func ContentSHA(m *Manifest) (string, error)
var ErrPathEscape, ErrUnsupportedEntry, ErrArchiveTooLarge, ErrTarSHAMismatch, ErrSecretDetected error
// 测试夹具来自 internal/testutil：Entry{Name string; Type byte}、MkTar/MkTarBody/MkTarMode/MkTarWithPax/MkTarWithGnuLongName（均返回 tar 路径）；openSource(t) 在本包。
```
校验顺序：归一化分隔符（`/` 与 `\`）→ 路径逃逸（绝对、`..`、修剪末尾点空格后变成 `..`）→ 名称规则（保留名按基名、非法字符、空分量、>255、大小写碰撞）→ 重复/前缀冲突 → 体积/条目数。
- [x] **Step 1: 失败测试**
```go
func TestValidateMatrix(t *testing.T) {
	cases := []struct{ name string; typ byte; want error }{
		{"../evil", tar.TypeReg, ErrPathEscape}, {"/abs", tar.TypeReg, ErrPathEscape},
		{"a\\..\\..\\x", tar.TypeReg, ErrPathEscape}, {"a/../../x", tar.TypeReg, ErrPathEscape},
		{".. ", tar.TypeReg, ErrPathEscape}, {"dir/x. ", tar.TypeReg, ErrUnsupportedEntry},
		{"CON", tar.TypeReg, ErrUnsupportedEntry}, {"CON.txt", tar.TypeReg, ErrUnsupportedEntry},
		{"dir/NUL/x", tar.TypeReg, ErrUnsupportedEntry}, {"a\u0001b", tar.TypeReg, ErrUnsupportedEntry},
		{"C:x", tar.TypeReg, ErrUnsupportedEntry}, {"a<b", tar.TypeReg, ErrUnsupportedEntry},
		{"a//b", tar.TypeReg, ErrUnsupportedEntry}, {strings.Repeat("a", 256), tar.TypeReg, ErrUnsupportedEntry},
		{"link", tar.TypeSymlink, ErrUnsupportedEntry}, {"hard", tar.TypeLink, ErrUnsupportedEntry},
		{"dev", tar.TypeChar, ErrUnsupportedEntry}, {"fifo", tar.TypeFifo, ErrUnsupportedEntry},
	}
	for _, c := range cases {
		if _, err := Validate(testutil.MkTar(t, []testutil.Entry{{c.name, c.typ}}), DefaultLimits()); !errors.Is(err, c.want) {
			t.Fatalf("%q: %v", c.name, err)
		}
	}
	setuid := testutil.MkTarMode(t, "bin/x", 0o4755)
	if _, err := Validate(setuid, DefaultLimits()); !errors.Is(err, ErrUnsupportedEntry) { t.Fatal("setuid") }
}
func TestValidateDuplicatesPrefixLimitsAndPax(t *testing.T) {
	lim := Limits{MaxEntryBytes: 1 << 20, MaxTotalBytes: 1 << 20, MaxEntries: 2}
	if _, err := Validate(testutil.MkTar(t, []testutil.Entry{{"a.txt", tar.TypeReg}, {"a.txt", tar.TypeReg}}), lim); !errors.Is(err, ErrUnsupportedEntry) { t.Fatal("dup") }
	if _, err := Validate(testutil.MkTar(t, []testutil.Entry{{"a", tar.TypeReg}, {"a/b", tar.TypeReg}}), lim); !errors.Is(err, ErrUnsupportedEntry) { t.Fatal("prefix") }
	if _, err := Validate(testutil.MkTar(t, []testutil.Entry{{"a", tar.TypeReg}, {"b", tar.TypeReg}, {"c", tar.TypeReg}}), lim); !errors.Is(err, ErrArchiveTooLarge) { t.Fatal("count") }
	if _, err := Validate(testutil.MkTarWithPax(t, "../../evil"), lim); !errors.Is(err, ErrPathEscape) { t.Fatal("pax") }
	if _, err := Validate(testutil.MkTarWithGnuLongName(t, "../../evil"), lim); !errors.Is(err, ErrPathEscape) { t.Fatal("gnu longname") }
}
func TestUnpackRevalidatesAndCleans(t *testing.T) {
	ctx := context.Background(); _ = ctx
	bad := testutil.MkTar(t, []testutil.Entry{{"../x", tar.TypeReg}}); dst := t.TempDir()
	if _, err := Unpack(bad, dst, "", DefaultLimits()); !errors.Is(err, ErrPathEscape) { t.Fatal(err) }
	if ents, _ := os.ReadDir(dst); len(ents) != 0 { t.Fatal("dst must stay empty") }
	good := testutil.MkTar(t, []testutil.Entry{{"a.txt", tar.TypeReg}})
	if _, err := Unpack(good, dst, testutil.Hex64("wrong"), DefaultLimits()); !errors.Is(err, ErrTarSHAMismatch) { t.Fatal("sha gate") }
	if _, err := Unpack(good, dst, "", DefaultLimits()); err != nil { t.Fatal(err) }
}
func TestSaveScansSecretsAndAudits(t *testing.T) {
	ctx := context.Background(); s := openSource(t)
	cases := map[string]string{
		"pem":    "-----BEGIN OPENSSH PRIVATE KEY-----\nAAA\n-----END OPENSSH PRIVATE KEY-----\n",
		"pve":    "PVEAPIToken=root@pam!ci=secret\n",
		"bearer": "Authorization: Bearer abc\n",
		"akia":   "AKIAABCDEFGHIJKLMNOP\n",
	}
	for name, body := range cases {
		f, err := os.Open(testutil.MkTarBody(t, "s", body))
		if err != nil { t.Fatal(err) }
		if _, err := s.Save(ctx, "demo", "actor", f, 1<<20); !errors.Is(err, ErrSecretDetected) {
			t.Fatalf("%s: %v", name, err)
		}
		f.Close()
	}
	if n, _ := s.st.CountAudit(context.Background(), "secret_detected"); n != len(cases) { t.Fatalf("audit rows: %d", n) }
	if _, statErr := os.Stat(filepath.Join(s.root, "sources")); !os.IsNotExist(statErr) { t.Fatal("sources dir must not exist") }
}
func TestContentSHAIsDeterministic(t *testing.T) {
	m1 := &Manifest{Files: map[string]string{"b": testutil.Hex64("b"), "a": testutil.Hex64("a")}}
	m2 := &Manifest{Files: map[string]string{"a": testutil.Hex64("a"), "b": testutil.Hex64("b")}}
	s1, _ := ContentSHA(m1); s2, _ := ContentSHA(m2)
	if s1 != s2 || len(s1) != 64 { t.Fatalf("%q %q", s1, s2) }
}
```
- [x] **Step 2: 运行** → FAIL（`undefined: Validate`）。
- [x] **Step 3: 实现**：`rules.go` 单一校验器；`Save` 流式 `tar_sha` → 密钥四模式 → `Validate` → 临时文件 `rename`；命中写审计 `secret_detected`；`Unpack` 重跑校验 + `wantTarSHA`，失败清空目标。
- [x] **Step 4: 覆盖清单**：`Save` 超 256MiB → `ErrArchiveTooLarge`；单条目 65MiB/总量 >512MiB → `ErrArchiveTooLarge`；`A.txt`/`a.txt` 大小写碰撞 → `ErrUnsupportedEntry`。
- [x] **Step 5: 提交** `git add internal/source && git commit -m "feat: add validated source snapshots"`

---

## Task 4: 构建后端（一期只做 windows-ci）

**Files:** `internal/buildbackend/{backend.go,windows.go,windows_test.go}`、`internal/config/config.go`（`Build` 块）

**Interfaces:**
```go
type Request struct{ RunID, Project, SourceTar string; CIJSON []byte; Timeout time.Duration }
type Result struct{ ProductsDir, ManifestPath, LogPath, EnvFingerprint string }
type Backend interface{ Name() string; Build(ctx context.Context, Request) (Result, error); EnvFingerprint(ctx context.Context) (string, error) }
var ErrBuildFailed, ErrBuildInfra error
type ExecFn func(ctx context.Context, argv []string, stdin io.Reader) (stdout, stderr []byte, err error)
type WindowsCIConfig struct{ Host string; Port int; User, RemoteRoot, IdentityFile, KnownHosts string
    NetworkMode, FirewallMode string; BuildTimeout time.Duration }
func NewWindowsCI(cfg WindowsCIConfig) Backend
func newWindowsCI(cfg WindowsCIConfig, exec ExecFn) Backend
// config: Build.WindowsCI WindowsCIConfig（server 模式必填；默认 host/port 无内置值）
```
- [x] **Step 1: 失败测试**（tar 夹具统一用 `source`/`testutil` 里的 `mkTar*`，不再另建 `writeTar`；`fakeExec` 定义在本包 `*_test.go`）
```go
func TestWindowsBuildSuccessAndCleanup(t *testing.T) {
	ctx := context.Background()
	ex := &fakeExec{steps: []fakeStep{{stdout: "go1.27.5 windows/amd64"}, {stdout: "built"}, {stdout: testutil.Hex64("p") + "  hello-win.exe\n"}}}
	b := newWindowsCI(WindowsCIConfig{Host: "h", Port: 22, User: "ci", RemoteRoot: `C:\ci\runs`,
		IdentityFile: "/k", KnownHosts: "/kh", BuildTimeout: time.Minute}, ex.fn)
	res, err := b.Build(ctx, Request{RunID: "20261216T010203-demo-abcd", Project: "demo", SourceTar: testutil.MkTarBody(t, "main.go", "package main\n"), CIJSON: []byte(`{"build":[]}`)})
	if err != nil || res.EnvFingerprint == "" { t.Fatalf("%v %+v", err, res) }
	if !ex.cleanedRunDir("20261216T010203-demo-abcd") { t.Fatal("cleanup") }
	for _, argv := range ex.sshArgvs {
		for _, want := range []string{"-i", "IdentitiesOnly=yes", "StrictHostKeyChecking=yes", "BatchMode=yes", "UserKnownHostsFile=/kh"} {
			if !slices.Contains(argv, want) { t.Fatalf("argv %v missing %s", argv, want) }
		}
	}
}
func TestWindowsBuildClassification(t *testing.T) {
	ctx := context.Background()
	exit1 := newWindowsCI(WindowsCIConfig{Host: "h", BuildTimeout: time.Minute}, (&fakeExec{err: testutil.ExitErr(1)}).fn)
	if _, err := exit1.Build(ctx, req()); !errors.Is(err, ErrBuildFailed) || errors.Is(err, ErrBuildInfra) { t.Fatalf("exit1: %v", err) }
	to := newWindowsCI(WindowsCIConfig{Host: "h", BuildTimeout: time.Minute}, (&fakeExec{err: context.DeadlineExceeded}).fn)
	if _, err := to.Build(ctx, req()); !errors.Is(err, ErrBuildInfra) || errors.Is(err, ErrBuildFailed) { t.Fatalf("timeout: %v", err) }
}
func TestWindowsBuildRejectsInjectionAndUnsafeTar(t *testing.T) {
	ctx := context.Background()
	for _, rid := range []string{"a;b", "a&&b", "a`b", "../a"} {
		ex := &fakeExec{}
		if _, err := newWindowsCI(WindowsCIConfig{Host: "h"}, ex.fn).Build(ctx, Request{RunID: rid, SourceTar: testutil.MkTarBody(t, "x", "y")}); err == nil || ex.calls != 0 { t.Fatalf("%q", rid) }
	}
	ex := &fakeExec{}
	if _, err := newWindowsCI(WindowsCIConfig{Host: "h"}, ex.fn).Build(ctx, Request{RunID: "20261216T010203-demo-abcd", SourceTar: testutil.MkTar(t, []testutil.Entry{{"../evil", tar.TypeReg}})}); err == nil || ex.calls != 0 { t.Fatal("unsafe tar") }
	if max := runTwoConcurrentBuilds(t); max > 1 { t.Fatalf("serial: %d", max) }
}
```
- [x] **Step 2: 运行** → FAIL（`undefined: newWindowsCI`、config 无 Build 块）。
- [x] **Step 3: 实现**：`source.Validate` 先行；tar 流 stdin；远端算 sha 比对后 `tar -xf`；目录名只允许 runID 正则；超时 `taskkill /T` 并清目录；`EnvFingerprint` = go + Git Bash；`ProductsDir` 按 manifest 还原；`faults.Enabled("build_unreachable")` 时直接返回 `ErrBuildInfra`。
- [x] **Step 4: 覆盖清单**：产物缺失/sha 不符 → `ErrBuildFailed`；清理在两条路径都执行。
- [x] **Step 5: 提交** `git add internal/buildbackend internal/config && git commit -m "feat: add windows ci build backend"`

---

## Task 5: 宿主 wrapper 接入、平台化 ISO、preflight 与配置字段

**Files:** `internal/pvetransport/{ssh.go,transport.go,fake.go,wrapper.go,wrapper_test.go,transport_test.go,scripts_contract_test.go}`、`internal/staging/{iso.go,linux.go,builder_test.go,iso_test.go}`、`internal/preflight/{preflight.go,preflight_test.go}`、`internal/config/{config.go,config_test.go}`、`internal/pipeline/{run.go,water.go,reconcile.go,reap.go}`、`cmd/pve-ci/supervisor_cmd.go`

**Interfaces:**
```go
func (t *SSHTransport) HostVerb(ctx context.Context, verb string, stdin io.Reader) ([]byte, error)
func LinuxBuilder() ISOBuilder
func DefaultBuilder() ISOBuilder // 返回指针实现，可用反射比较
func CheckBuildChain(lookup func(string)(string,error), goos string) Item
func CheckLogMirror(cfg *config.Config) Item
func CheckBackupWindow(cfg *config.Config, now time.Time) Item
type transportCall struct{ name, verb string; args []string; stdin string }
func transportCases() map[string]transportCall // *_test.go，覆盖 Transport 全部方法
var wrapperVerbs map[string]bool              // 与 deploy/pve-host 动词表同源（封闭集）
// config 新增（可选字段，v1 default.json 仍可 Load）：IdentityFile, KnownHosts, MirrorRoot, MinPVEVersion, BackupWindow, Addr, TLSCert, TLSKey
```
**transport → wrapper 动词（行 = 现有 Transport 方法）**
| 方法 | 动词 | 校验 |
|---|---|---|
| QmClone/QmStart/QmStop/QmShutdown/QmDestroy/QmUnlock | `qm-*` | vmid 900–999；clone 源=模板 |
| QmConfig/QmStatus/QmList/QmPending/QmListSnapshot | `qm-*` | 只读；vmid 900–999 ∪ 模板 |
| QmSet*（tags/digest/scsi-iso/protection/delete） | `qm-set-*` | 键集合固定 |
| GuestExecSync/GuestExecAsync | `qm-guest-exec` | vmid；条数行 ≤64；命令白名单 |
| ExecStatus | `qm-guest-exec-status` | vmid + pid 数字 |
| GuestCmd | `qm-guest-cmd` | vmid + 子命令白名单 |
| FileRead/FileReadAll | `pvesh-get`（`.../agent/file-read`） | vmid；count/offset 上限 |
| PveshGet（node/storage/task/qemu/pending/status/current） | `pvesh-get` | path 模板 + vmid 段 |
| PvesmPath | `pvesm-path` | 存储名常量 |
| StorageStatus/PStorageContent | `storage-status`/`pvesh-get` | 存储名常量 |
| scriptDefs（lvs/vgs/thin-water/task/ssh-audit/exposure-probe/mirror/iso/sha256） | 各自动词 | 常量/前缀/网段 |
| LogMirrorPut/Get/ProbeDelete（原 `sh -c`） | `mirror-put/get/probe-delete` | 根为 host 常量 |
| IsoAlloc/IsoPut/IsoPath/IsoDelete | `iso-*` | volid 前缀；realpath；上限 |
| HostSh 调用点（run/water/reconcile/reap/supervisor_cmd） | 对应 HostVerb | 不允许 `exec sh -c` |

- [x] **Step 1: 失败测试**
```go
func TestHostVerbProtocol(t *testing.T) {
	var got [][]string
	tp := newSSHWithExec(t, func(c context.Context, name string, argv []string, stdin io.Reader) ([]byte, []byte, error) {
		got = append(got, append([]string{name}, argv...)); return []byte("ok"), nil, nil
	})
	bctx := context.Background()
	if _, err := tp.HostVerb(bctx, "qm;rm", nil); !errors.Is(err, ErrTokenInvalid) { t.Fatal("bare verb") }
	if _, err := tp.HostVerb(bctx, "qm-clone", strings.NewReader("../x\n")); !errors.Is(err, ErrTokenInvalid) { t.Fatal("arg escape") }
	if _, err := tp.HostVerb(bctx, "qm-clone", strings.NewReader("899\n")); !errors.Is(err, ErrTokenInvalid) { t.Fatal("target 899") }
	if _, err := tp.HostVerb(bctx, "qm-clone", strings.NewReader("950\n")); err != nil { t.Fatal(err) }
	argv := got[len(got)-1]
	if argv[len(argv)-1] != "qm-clone" || argv[len(argv)-2] == "--" { t.Fatalf("argv=%v", argv) }
	for _, want := range []string{"-i", "IdentitiesOnly=yes", "StrictHostKeyChecking=yes", "BatchMode=yes", "ConnectTimeout=10", "ServerAliveInterval=30"} {
		if !slices.Contains(argv, want) { t.Fatalf("argv %v missing %s", argv, want) }
	}
}
func TestEveryTransportMethodIsWhitelisted(t *testing.T) {
	for name, c := range transportCases() {
		if !wrapperVerbs[c.verb] || strings.ContainsAny(c.verb, " ;&|") { t.Fatalf("%s -> %q", name, c.verb) }
	}
}
func TestDefaultBuilderSelectionOnly(t *testing.T) {
	if DefaultBuilder() == nil || LinuxBuilder() == nil { t.Fatal("builders") }
	if runtime.GOOS == "linux" && reflect.ValueOf(DefaultBuilder()).Pointer() != reflect.ValueOf(LinuxBuilder()).Pointer() { t.Fatal("linux default") }
}
```
- [x] **Step 2: 运行** → FAIL（`undefined: HostVerb`）。
- [x] **Step 3: 实现**：私有 `hostVerb(verb, stdin io.Reader, validate func() error)` 唯一出口，**HostVerb 自己做通用兜底（裸动词、`..`/绝对路径、vmid 段、多余行）**，typed 方法再加类型专属校验；删 `ScpUpload` 与内联 `sh -c`；`staging.Build` 的 nil builder 默认 `DefaultBuilder()`；runner 注入 `DefaultBuilder()`；`CheckBuildChain(lookup, goos)` 按平台；`CheckLogMirror`/`CheckBackupWindow` 读配置；`<pve-data-mount>`/`<pve-manager-version>` 从核心移到配置。
- [x] **Step 4: 覆盖清单**：`transportCases()` 枚举全部方法（接口断言 + AST 漏项检查）；`wrapperVerbs` 与 `deploy/pve-host/pve-ci-host` 的动词表逐项比对（脚本解析动词表并断言两集合相等）；`execFn` 的 stdin 由 `string` 改为 `io.Reader` 并同步现有测试；config 新字段进夹具且 `default.json` 仍 Load。
- [x] **Step 5: 提交** `git add internal/pvetransport internal/staging internal/preflight internal/config internal/pipeline cmd/pve-ci && git commit -m "feat: route host ops through pve-ci-host"`

---

## Task 6: Journal、verdict/cliexit、脱敏、runner 抽取与破坏性闸门

**Files:** `internal/journal/{journal.go,journal_test.go}`、`internal/faults/{faults.go,faults_test.go}`、`internal/verdict/verdict.go`、`internal/cliexit/{cliexit.go,cliexit_test.go}`、`internal/archive/{redact.go,redact_test.go,archive.go}`、`internal/runner/{runner.go,runner_test.go}`、`internal/pipeline/{run.go,run_test.go,build_test.go,products_store.go,products_test.go,spare_wiring_test.go,spare.go,reap.go,reconcile.go}`、`internal/supervisor/{supervisor.go,supervisor_test.go}`、`internal/secrets/secrets.go`、`internal/pvetransport/{ssh.go,transport.go}`、`cmd/pve-ci/{run_cmd.go,supervisor_cmd.go,products.go,products_test.go}`、`skill/references/errors.md`

**Interfaces:**
```go
// internal/journal
// 适配：store.Event{At time.Time, Epoch int, Data []byte} ↔ ledger.Event{TS time.Time, MonoNS int64, OwnerEpoch uint64, Data map[string]any}；
// epoch 统一 int，转换时校验范围。
type View interface {
	Append(ctx context.Context, typ string, data any) error
	Events() ([]ledger.Event, error)
	CurrentEpoch() int
	RetainUntil() time.Time
}
func NewLedger(l *ledger.Ledger) View
func NewStore(st *store.Store, runID string, epoch int, now func() time.Time) View

// internal/faults
func Enabled(name string) bool // 需 PVE_CI_FAULT_ALLOW=1 且 PVE_CI_FAULT==name

// internal/runner
type Request struct{ RunID, Project, SourceDir, SourceTar string; CIConfig []byte; VMID, Epoch int; Flags pipeline.RunOptions }
type Result struct{ RunID string; Verdict *verdict.Verdict; ArchivePath string }
type Deps struct{ T pvetransport.Transport; J journal.View; Cache *pipeline.Cache; StateDir string
	Cfg *config.Config; Backend buildbackend.Backend; ISOBuild func(staging.BuildRequest) (staging.ISOInfo, error)
	HMACKey *secrets.Key; AllocVM func(ctx context.Context) (int, error); ProductsExist func(sha string) bool
	Now func() time.Time; Loc *time.Location; Emit io.Writer }
func New(d Deps) *Runner
func (r *Runner) Run(ctx context.Context, req Request) (Result, error)
func (k *secrets.Key) MarkRun(runID string, vmid int, now time.Time) string
// internal/supervisor
func (s *Supervisor) SuperviseOnce(ctx context.Context) (int, error)
// internal/pipeline
func (s *Spare) Discard(ctx context.Context) error

// internal/pipeline
type Deps struct{ ...; L journal.View; ISOBuild func(staging.BuildRequest) (staging.ISOInfo, error); Backend buildbackend.Backend; AllocVM func(ctx context.Context) (int, error) }
func StoreProducts(root string, p *ciproj.Project, srcDir string) (string, error)
func ProductsExist(root, sha string) bool

// verdict 新增：FCBuildFailed/FCBuildInfraFailed/FCQueueRefused/FCConfigInvalid/FCInternal，并加入 AllFailureClasses
// cliexit
func CodeForClass(class string) int // 10/20/22/30/50
```
- [x] **Step 1: 失败测试**（代码按包分组：cliexit/archive/runner/supervisor+reap+spare，各自落在对应 `*_test.go`）
```go
func TestFailureClassExitCodes(t *testing.T) {
	for _, c := range []struct{ c string; code int }{{verdict.FCBuildFailed, 10}, {verdict.FCBuildInfraFailed, 20},
		{verdict.FCQueueRefused, 22}, {verdict.FCConfigInvalid, 30}, {verdict.FCInternal, 50}, {verdict.FCTestFailed, 10}} {
		if CodeForClass(c.c) != c.code { t.Fatalf("%s", c.c) }
	}
}
func TestRedactTokensNotEvidence(t *testing.T) {
	in := "PVEAPIToken=root@pam!ci=secret\nAuthorization: bearer abc\n" +
		"-----BEGIN OPENSSH PRIVATE KEY-----\nAAAAB3NzaC1yc2E\n-----END OPENSSH PRIVATE KEY-----\n" +
		"preChecksSha=" + testutil.Hex64("d") + "\nsha256:" + testutil.Hex64("e")
	out := string(archive.Redact([]byte(in)))
	for _, leak := range []string{"secret", "abc", "AAAAB3NzaC1yc2E"} { if strings.Contains(out, leak) { t.Fatalf("leak %q", leak) } }
	if !strings.Contains(out, testutil.Hex64("d")) || !strings.Contains(out, testutil.Hex64("e")) { t.Fatal("digests") }
}
func TestIntentFailureStopsEachDestructiveVerb(t *testing.T) {
	ctx := context.Background()
	cases := []struct{ name, typ, call string }{
		{"clone", "clone_started", "QmClone"}, {"stop", "stop_issued", "QmStop"}, // 用强制停止路径构造，确保正常 pass 不走该分支
		{"start", "start_issued", "QmStart"}, {"destroy", "destroy_issued", "QmDestroy"},
		{"iso", "iso_delete_issued", "IsoDelete"},
	}
	for _, c := range cases {
		fx := newRunnerFx(t, failingAtJournal{typ: c.typ})
		_, err := fx.r.Run(ctx, fx.request())
		if err == nil || fx.calls.count(c.call) != 0 { t.Fatalf("%s: err=%v calls=%d", c.name, err, fx.calls.count(c.call)) }
	}
}
func TestSupervisorReapGates(t *testing.T) {
	ctx := context.Background()
	sfx := newSupervisorFx(t, failingAtJournal{typ: "destroy_issued"})
	if _, err := sfx.s.SuperviseOnce(ctx); err == nil || sfx.T.DestroyCalls != 0 { t.Fatalf("supervisor: %v", err) }
	rfx := newReapFx(t, failingAtJournal{typ: "destroy_issued"})
	if _, err := rfx.R.ReapExecute(ctx, false); err == nil || rfx.T.DestroyCalls != 0 { t.Fatalf("reap: %v", err) }
	sfx2 := newSpareFx(t, failingAtJournal{typ: "spare_discard_issued"})
	_, _ = sfx2.S.Discard(ctx)
	if sfx2.T.DestroyCalls != 0 { t.Fatal("spare discard") }
	sfx3 := newSpareFx(t, failingAtJournal{typ: "spare_provision_issued"})
	if _, err := sfx3.S.Provision(ctx); err == nil || sfx3.T.CloneCalls != 0 { t.Fatal("spare provision") }
	sfx4 := newSpareFx(t, failingAtJournal{typ: "spare_consume_issued"})
	if _, err := sfx4.S.Consume(ctx); err == nil || sfx4.T.CloneCalls != 0 { t.Fatal("spare consume") }
	cfx := newReconcileFx(t, failingAtJournal{typ: "adopt"})
	if _, err := cfx.R.ReconcileOnce(ctx); err == nil || cfx.T.DestroyCalls != 0 { t.Fatal("reconcile adopt") }
}
func TestTeardownOrderAndNoSkip(t *testing.T) {
	ctx := context.Background()
	fx := newRunnerFx(t, okJournal{})
	_, _ = fx.r.Run(ctx, fx.request())
	seq := fx.calls.sequence()
	if pos(seq, "QmDestroy") > pos(seq, "IsoDelete") { t.Fatalf("seq %v", seq) }
	fx2 := newRunnerFx(t, okJournal{}); fx2.T.DestroyErr = errors.New("busy")
	_, _ = fx2.r.Run(ctx, fx2.request())
	if fx2.calls.count("IsoDelete") != 1 { t.Fatal("ISO delete must still run") }
}
func TestBuildErrorMappingAndNoSpare(t *testing.T) {
	ctx := context.Background()
	fx := newRunnerFx(t, okJournal{}); fx.BuildErr = buildbackend.ErrBuildFailed
	res, _ := fx.r.Run(ctx, fx.request())
	if res.Verdict.FailureClass == nil || *res.Verdict.FailureClass != verdict.FCBuildFailed || res.Verdict.Retryable { t.Fatal("build_failed") }
	fx.BuildErr = nil; _, _ = fx.r.Run(ctx, fx.request())
	if fx.calls.count("QmClone") != 1 { t.Fatal("no spare clone allowed") }
}
```
（`TestSupervisorReapGates` 写成真实断言：supervisor/reap/spare discard/spare provision/spare consume/reconcile adopt 各自 `newFx`，注入 journal 失败，断言对应 `QmDestroy`/`QmClone` 计数为 0；`newRunnerFx`/`failingAtJournal`/`okJournal`/`fx.calls` 定义在 `runner_test.go`；`pos(seq, name)` 找不到即 `t.Fatalf`。）
- [x] **Step 2: 运行** → FAIL（`undefined: verdict.FCBuildFailed`、`undefined: NewStore`）。
- [x] **Step 3: 实现**：verdict 补 5 类；`Code(v)` 走 `CodeForClass`；`isInfraClass` 加 `build_infra_failed`；redact 先具体后宽泛、保留 64-hex，在归档写入、store journal 写入、`/events`/`/logs` 出口、mirror 出口统一调用；`ev()` 返回错误；**意图事件先写后执行**（clone/stop/start/destroy/iso_delete/spare/supervisor/reconcile/reap）；`doTeardown` 顺序 shutdown→destroy→证明→ISO、互不跳过；`runMarker` purpose 含 vmid，所有验证点传 vmid；v3 强制 `WarmSpare=0`；`FileReadAll` 文件 64MiB/run 512MiB；`products.go` 拆成 `pipeline.StoreProducts(root, p, srcDir)`；`faults.Enabled("journal_fail")` 时 journal 写固定失败（生产二进制同样受双门控，默认关闭）。
- [x] **Step 4: 覆盖清单**：`TestArchiveWrittenRedacted`；store journal 写库前 redact；`/events`、`/logs`、mirror 各一条含 `PVEAPIToken=` 的出口测试；无 `.git` 时 `source_digest` 稳定。
- [x] **Step 5: 提交** `git add internal cmd skill && git commit -m "feat: journal, faults, redact at write, runner extraction and destructive gates"`

---

## Task 7: 队列、worker、VMID、合并、reconcile、reaper、重试预算

**Files:** `internal/worker/{worker.go,queue.go,vmid.go,coalesce.go,reconcile.go,reap.go,worker_test.go}`

**Interfaces:**
```go
type Config struct{ Cluster, InstanceID string; Interval, ReconcileInterval, RunDeadline, QueueDeadline, StopGrace time.Duration }
type Deps struct{ Store *store.Store; Source *source.Store; Runner *runner.Runner; Transport pvetransport.Transport
	Key *secrets.Key; Cfg *config.Config; Now func() time.Time; Sleep func(ctx context.Context, d time.Duration) error
	Hooks Hooks }
type Hooks struct{ AfterCandidate func(runID string) }
type Outcome struct{ RunID, State string; Verdict []byte }
type Report struct{ Aborted, Reaped, Lost, OrphanISOs []string }
type Action struct{ VMID int; Kind, Reason string }
type SubmitParams struct{ Project, Actor, TarSHA, ConfigSHA, FlagsJSON, IdempotencyKey, RequestHash string; Priority int }
func New(d Deps, cfg Config) *Worker
func (w *Worker) Submit(ctx context.Context, p SubmitParams) (*store.Run, bool, error)
func (w *Worker) Run(ctx context.Context) error
func (w *Worker) RunOnce(ctx context.Context) (Outcome, error)
func (w *Worker) Reconcile(ctx context.Context) (Report, error)
func (w *Worker) Reap(ctx context.Context, dryRun bool) ([]Action, error)
```
- [x] **Step 1: 失败测试**（`fx.Store` 是包内测试包装，提供 `VerdictOf/AttemptsOf/StateOf/seedRun/seedLease`；`fx.*` fixture 定义在 `worker_test.go`）
```go
func TestVMIDReleaseOnCloneFailure(t *testing.T) {
	ctx := context.Background(); fx := newWorkerFx(t); fx.Transport.CloneErr = errors.New("boom")
	out, err := fx.w.RunOnce(ctx)
	if err != nil || out.State != "done" || !strings.Contains(string(out.Verdict), "infra_failed") { t.Fatalf("%v %s", err, out.State) }
	v1 := fx.lastVMID()
	fx.Transport.CloneErr = nil; fx.enqueuePassingRun()
	if _, err := fx.w.RunOnce(ctx); err != nil { t.Fatal(err) }
	if v2 := fx.lastVMID(); v2 != v1 { t.Fatalf("vmid: %d vs %d", v2, v1) }
}
func TestRestartAbortsWithoutDuplicateVM(t *testing.T) {
	ctx := context.Background(); fx := newWorkerFx(t); fx.seedRun("r1", "running")
	fx.seedLease("dead-instance", 1)
	if _, err := fx.w.RunOnce(ctx); err != nil { t.Fatal(err) }
	if fx.Transport.CloneCalls != 0 || fx.Store.VerdictOf("r1") != "aborted" { t.Fatal("stale run") }
}
func TestCoalesceUsesServerComputedPreKey(t *testing.T) {
	ctx := context.Background(); fx := newWorkerFx(t)
	a, _, _ := fx.submitSameSource("k1"); b, _, _ := fx.submitSameSource("k2")
	if b.AttachedTo != a.ID { t.Fatalf("attach: %q", b.AttachedTo) }
	c, _, _ := fx.submitOtherSource("k3")
	if c.AttachedTo != "" { t.Fatal("different source must split") }
	f, _, _ := fx.submitSameSourceForce("k4")
	if f.AttachedTo != "" { t.Fatal("flags must split") }
}
func TestRetryBudgetOnlyForBuildInfra(t *testing.T) {
	ctx := context.Background(); fx := newWorkerFx(t); fx.BuildErr = buildbackend.ErrBuildInfra
	fx.runToTerminal(); if fx.Store.AttemptsOf(fx.runID()) != 3 { t.Fatalf("infra attempts: %d", fx.Store.AttemptsOf(fx.runID())) }
	fx2 := newWorkerFx(t); fx2.BuildErr = buildbackend.ErrBuildFailed
	fx2.runToTerminal(); if fx2.Store.AttemptsOf(fx2.runID()) != 1 { t.Fatal("build_failed must not retry") }
}
func TestQueueDeadlineRefuses(t *testing.T) {
	ctx := context.Background(); fx := newWorkerFx(t)
	fx.cfg.QueueDeadline = time.Minute; fx.enqueueRun(); fx.advance(time.Hour)
	out, err := fx.w.RunOnce(ctx)
	if err != nil || !strings.Contains(string(out.Verdict), "queue_refused") { t.Fatalf("%v", err) }
	if fx.Transport.CloneCalls != 0 { t.Fatal("must not clone") }
}
func TestReapOnlyHmacMarked(t *testing.T) {
	ctx := context.Background(); fx := newWorkerFx(t)
	fx.addVM(950, fx.key.MarkRun("r1", 950, time.Now()))
	fx.addVM(951, "run=r1:951:1 tok=deadbeef ts=1")
	acts, err := fx.w.Reap(ctx, true)
	if err != nil || len(acts) != 1 || acts[0].VMID != 950 { t.Fatalf("%+v %v", acts, err) }
	if fx.Transport.DestroyCalls != 0 { t.Fatal("dry-run") }
}
```
- [x] **Step 2: 运行** → FAIL（`undefined: New`）。
- [x] **Step 3: 实现**：`Submit` 服务端算 `pre_key`（快照 Manifest + `config_sha` + guest 资产摘要 + 模板/契约版本；一期单构建环境，**buildEnv 不进 preKey**（常量），构建后 `SealRun` 写入 `BuildEnv` 与模板/PVE 的 `EnvFingerprint`；`fullKey = preKey + products_sha + EnvFingerprint + BuildEnv`），校验快照归属，幂等，`ActiveRunByKey` 仅在 leader `queued` 时合并；`NextQueued`→`ClaimLease`→`RecordAttempt`；worker 是唯一分配层：`AllocateVMID` 后把号注入 `runner.Request.VMID`，`pipeline.Deps.AllocVM` 只透传该号；失败必 `ReleaseVMID`；`runner.Request` 同带 `SourceDir`（`source.Path`+`Unpack` 到 `<stateDir>/work/<runID>`）与 `SourceTar = source.Path(tarSHA)`（构建后端用），配置用 `store.GetCIConfig` 字节；领取前检查 `QueueDeadline`（`runs.deadline`）→ `queue_refused`；运行预算用 `RunDeadline`（worker.Config）另行计时；每个安全点（构建前、clone 前、步骤之间、teardown 前）查 `CancelRequested`，为真则走 teardown 并置 `done`+`cancelled`；leader 终态复制 verdict 给 followers（`state='done'`）；`faults.Enabled("after_candidate")` 在写完 `verdict_candidate` 后 `os.Exit(137)`（模拟 owner 崩溃），重启后由 Reconcile 收敛；server 模式不再另设默认 Hook；`build_infra_failed` 重试 ≤2（`Sleep` 注入，复用 VMID）；`Reconcile` 四类（lease 过期 + VM 存在 → 先置 `unreachable`，证明 owner 死后 adopt teardown 并置 `done`+`lost`，否则保留现场）；`Reap` 三级证据 + HMAC/vmid。
- [x] **Step 4: 覆盖清单**：aging；candidate 后崩溃 → VM 不存在则 `aborted`、存在则 `unreachable`→`lost`，均不 clone；Reconcile 四类；不同 content 串行；运行中 `RequestCancel` → 终态 `cancelled` 且 teardown 完成。
- [x] **Step 5: 提交** `git add internal/worker && git commit -m "feat: add worker, coalescing, reconcile and reaper"`

---

## Task 8: HTTP API、客户端 CLI 与 worker 接线

**Files:** `internal/server/{server.go,handlers_runs.go,handlers_source.go,handlers_admin.go,handlers_users.go,middleware.go,server_test.go}`、`internal/client/{client.go,client_test.go}`、`cmd/pve-ci/{client_cmd.go,main.go,server_cmd.go}`

**路由与状态码**
| 方法/路径 | 成功 | 错误 |
|---|---|---|
| GET `/healthz` `/readyz` | 200 | 503（依赖未就绪） |
| POST `/v1/login` `/v1/logout` | 200/204 | 401/423/429 |
| POST `/v1/source-snapshots` | 201 | 400/401/413 |
| POST `/v1/runs` | 202（首次）/200（幂等重放） | 400/401/403/409/422/429/503 |
| GET `/v1/runs`、`/v1/runs/{id}`、`/v1/runs/{id}/events`、`/v1/runs/{id}/logs/{step}`、`/v1/runs/{id}/artifacts/{n}`、`/v1/clusters` | 200 | 401/403/404/410 |

错误体统一 `{"code":"<snake_case>","message":"…"}`；retry 用重新提交表达，一期不设 `/retry` 路由。
| POST `/v1/runs/{id}/cancel` | 200 | 401/403/404/409 |
| GET `/v1/runs/{id}/wait` | 200 | 401/403/404/408 |
| POST/GET `/v1/projects`、`/members`、`/ci-configs`、`/tokens`、`DELETE /v1/projects/{id}` | 200/201 | 400/401/403/404/422 |
| `/v1/admin/clusters`、`/v1/admin/users`、`/v1/admin/tokens`、`/v1/admin/reap`、`/v1/capacity`、`/v1/audit` | 200 | 401/403/404/422 |

**Interfaces:**
```go
type Config struct{ Addr, TLSCert, TLSKey, StateDir string; Store *store.Store; Auth *auth.Authenticator; Worker *worker.Worker }
func New(cfg Config) (*Server, error)
func (s *Server) Handler() http.Handler
```
**客户端：** `login`、`user add --org <role>`（无 admin 时离线直写 stateDir DB，server 须停止；有 admin 时走 `/v1/admin/users`）、`project create|delete`、`cluster add`、`config publish`、`snapshot upload`、`run submit|wait|logs|artifacts|cancel`、`token create|revoke|list`；旗标 `--server`、`--cacert`、`--force`、`--config-sha`、`--offline`、`--state-dir`；`/events` 返回 JSON 数组（一期不做 SSE）；口令从 stdin/终端读。
- [x] **Step 1: 失败测试**
```go
func TestSubmitContract(t *testing.T) {
	s := newServerFx(t); tok, csrf := s.login()
	if s.doWithCSRF("POST", "/v1/runs", tok, csrf, "", `{}`).Code != 422 { t.Fatal("idempotency key required") }
	body := s.submitBody(false)
	r1 := s.doWithCSRF("POST", "/v1/runs", tok, csrf, "idem-1", body)
	r2 := s.doWithCSRF("POST", "/v1/runs", tok, csrf, "idem-1", body)
	if r1.Code != 202 || r2.Code != 200 || r1.RunID() != r2.RunID() { t.Fatal("202 first, 200 replay") }
	if s.doWithCSRF("POST", "/v1/runs", tok, csrf, "idem-1", s.submitBody(true)).Code != 409 { t.Fatal("body change") }
	if s.uploadOversize(tok).Code != 413 { t.Fatal("413") }
}
func TestCSRFCookieOnlyDualCredAndHealth(t *testing.T) {
	s := newServerFx(t); tok, csrf := s.login()
	if s.do("POST", "/v1/runs", tok, "", "k", s.submitBody(false)).Code != 403 { t.Fatal("csrf") }
	if s.do("GET", "/healthz", "", "", "", "").Code != 200 || s.do("GET", "/readyz", "", "", "", "").Code != 200 { t.Fatal("health") }
	pat := s.patFor("p1", "runner")
	if s.do("POST", "/v1/runs", pat, "", "k2", s.submitBody(false)).Code != 200 { t.Fatal("pat exempt") }
	if s.doWithBoth("POST", "/v1/runs", tok, pat, "k3", s.submitBody(false)).Code != 400 { t.Fatal("dual 400") }
	_ = csrf
}
func TestProjectScopedReadsAuditTokensAndSecondInstance(t *testing.T) {
	s := newServerFx(t); a := s.project("a"); b := s.project("b"); runnerB := s.patFor(b, "runner")
	if s.do("GET", "/v1/runs/"+s.runOf(a), runnerB, "", "", "").Code != 403 { t.Fatal("cross project") }
	if s.do("GET", "/v1/audit", runnerB, "", "", "").Code != 403 { t.Fatal("audit gate") }
	if s.do("GET", "/v1/audit", s.adminPAT(), "", "", "").Code != 200 { t.Fatal("admin") }
	if s.do("POST", "/v1/projects/"+b+"/tokens", s.projectAdminPAT(b), "", "", `{"role":"viewer"}`).Code != 200 { t.Fatal("project token") }
	var held *lock.ErrHeld
	if err := s.startSecondInstance(); !errors.As(err, &held) { t.Fatalf("single writer: %v", err) }
}
func TestArtifactsHeaderAndRedaction(t *testing.T) {
	s := newServerFx(t); r := s.completedRunWithArchive("PVEAPIToken=root@pam!t=s3cr3t")
	resp := s.do("GET", "/v1/runs/"+r+"/artifacts/1", s.adminPAT(), "", "", "")
	if resp.Header.Get("X-Archive-SHA256") != s.archiveSHA() { t.Fatal("raw sha") }
	if strings.Contains(resp.Body, "s3cr3t") { t.Fatal("leak") }
	if strings.Contains(s.eventsBody(r), "s3cr3t") || strings.Contains(s.logsBody(r), "s3cr3t") { t.Fatal("egress leak") }
}
func TestTLSPolicy(t *testing.T) {
	if _, err := New(Config{Addr: "0.0.0.0:8080"}); err == nil { t.Fatal("non-loopback plaintext must fail") }
	if _, err := New(Config{Addr: "127.0.0.1:8080"}); err != nil { t.Fatal(err) }
}
```
- [x] **Step 2: 运行** → FAIL（`undefined: New`）。
- [x] **Step 3: 实现**：中间件 限流→认证（双凭据 400）→项目角色→CSRF（仅 cookie 写）→handler；401/403 与写操作写审计；`/events`/`/logs`/归档统一 redact；会话 cookie 显式 `HttpOnly; Secure; SameSite=Strict; Path=/`；`server_cmd` 用 `lock.Acquire` 唯一持锁；`backend := buildbackend.NewWindowsCI(cfg.Build.WindowsCI)`；`runner.New` 注入 Backend/ISOBuild/StateDir/HMACKey；`worker.New` 注入 Store/Source/Runner/Transport/Key；再启 `worker.Run`，SIGTERM 先 cancel 再等 `StopGrace`；`user add --offline` 在无 admin 时直连 DB（持锁）。
- [x] **Step 4: 覆盖清单**：`--force`/`--config-sha`；`/wait` 408；logout 后 401；`DELETE /v1/projects/{id}` 仅 org admin。
- [x] **Step 5: 提交** `git add internal/server internal/client cmd && git commit -m "feat: add http api, client cli, bootstrap and worker wiring"`

---

## Task 9: 日志轮转与归档 GC

**Files:** `internal/logging/{rotate.go,rotate_test.go}`、`internal/archive/{gc.go,gc_test.go}`、`cmd/pve-ci/server_cmd.go`（接线）

**Interfaces:** `func Open(path string, maxBytes int64, maxFiles, maxAgeDays int, now func() time.Time) (*Writer, error)`；`func Collect(dir string, retain time.Duration, now time.Time, referenced map[string]bool, diskFree func() (int64, error), minFree int64) ([]string, error)`（`referenced` 键为归档目录名）。
- [x] **Step 1: 失败测试**
```go
func TestRotateCompressAndAge(t *testing.T) {
	dir := t.TempDir(); clk := &clock{t: time.Unix(1781000000, 0)}
	w, err := Open(filepath.Join(dir, "server.log"), 1024, 3, 2, clk.now)
	if err != nil { t.Fatal(err) }
	for i := 0; i < 100; i++ { w.Write([]byte(strings.Repeat("x", 64) + "\n")) }
	clk.Advance(72 * time.Hour); w.Write([]byte("next\n")); w.Close()
	ents, _ := os.ReadDir(dir)
	if len(ents) > 3 || !hasGz(ents) { t.Fatalf("ents=%d", len(ents)) }
}
func TestGCKeepsFailureAndReclaimsByWatermark(t *testing.T) {
	dir := t.TempDir(); old := time.Now().Add(-40 * 24 * time.Hour)
	mkArchive(t, dir, "ok-1", old, false); mkArchive(t, dir, "failed-1", old, true)
	gone, err := Collect(dir, 30*24*time.Hour, time.Now(), map[string]bool{}, func() (int64, error) { return 1 << 30, nil }, 0)
	if err != nil || !slices.Contains(gone, "ok-1") || slices.Contains(gone, "failed-1") { t.Fatalf("%v %v", gone, err) }
	gone2, _ := Collect(dir, 30*24*time.Hour, time.Now(), map[string]bool{}, func() (int64, error) { return 0, nil }, 1<<28)
	if len(gone2) == 0 { t.Fatal("watermark must reclaim") }
}
```
- [x] **Step 2: 运行** → FAIL（`undefined: Open`）。
- [x] **Step 3: 实现**：按天压缩、`maxFiles`/`maxAgeDays` 删除；默认 50MiB/5 份/14 天（spec §17.2），在 `server_cmd` 用 `<stateDir>/logs/server.log` 接线；GC 保留期 + 水位：**失败归档按天保留不删，水位压力下可回收其非 `steps/*.log` 文件**；被引用产物不删。
- [x] **Step 4: 提交** `git add internal/logging internal/archive && git commit -m "feat: add rotation and archive gc"`

---

## Task 10: 内嵌只读 UI

**Files:** `web/{index.html,static/app.css,embed.go}`、`internal/server/{ui.go,ui_test.go}`

- [x] **Step 1: 失败测试**
```go
func TestUIRequiresSessionAndShowsRuns(t *testing.T) {
	s := newServerFx(t); id := s.seedRun("20261216T010203-demo-abcd", "done", "passed")
	if s.do("GET", "/", "", "", "", "").Code != 302 || s.do("GET", "/static/app.css", "", "", "", "").Code != 302 { t.Fatal("anon redirect") }
	body := s.uiBody(s.loginCookie())
	if !strings.Contains(body, id) || !strings.Contains(body, "passed") { t.Fatalf("missing %s", id) }
}
```
- [x] **Step 2: 运行**：`go test ./internal/server -run TestUI -v` → FAIL（`undefined: uiBody`）。
- [x] **Step 3: 实现**（`//go:embed`；未登录 `/` 302 到 `/login`，`/login` 由内嵌页面提供；数据走 Task 8 接口与 redact 出口）。
- [x] **Step 4: 提交** `git add web internal/server && git commit -m "feat: add embedded ui"`

---

## Task 11: 配置示例、LXC 部署、备份与升级

**Files:** `deploy/lxc/{pve-ci.service,pve-ci-backup.service,pve-ci-backup.timer,config.example.json,install.md,backup.sh,tls.sh}`、`testdata/v1-default.json`（从现有 v1 `default.json` 复制并脱敏）；Modify `internal/config/{config.go,config_test.go}`、`internal/secrets/{secrets.go,secrets_test.go}`、`cmd/pve-ci/{main.go,server_cmd.go}`、`.gitignore`

- [x] **Step 1: 失败测试**
```go
func TestConfigExampleAndUnknownFields(t *testing.T) {
	p := filepath.Join("..", "..", "deploy", "lxc", "config.example.json")
	if _, err := config.Load(p); err != nil { t.Fatal(err) }
	if _, err := config.Load("../../testdata/v1-default.json"); err != nil { t.Fatalf("v1 config: %v", err) }
	base := readJSON(t, p); base["bogus"] = 1
	if _, err := config.Load(writeTemp(t, base)); err == nil { t.Fatal("unknown field") }
}
func TestSecretsCreateIsExclusiveAndChecksMode(t *testing.T) {
	dir := t.TempDir(); p := filepath.Join(dir, "k")
	var wg sync.WaitGroup; keys := make([]string, 2)
	for i := range keys { wg.Add(1); go func(i int) { defer wg.Done(); k, err := secrets.LoadOrCreate(p); if err == nil { keys[i] = k.Fingerprint() } }(i) }
	wg.Wait()
	if keys[0] == "" || keys[0] != keys[1] { t.Fatalf("%q %q", keys[0], keys[1]) }
	os.Chmod(p, 0o644)
	if _, err := secrets.LoadOrCreate(p); err == nil { t.Fatal("0644") }
}
```
- [x] **Step 2: 运行** → FAIL（example、fixture、`Fingerprint` 不存在）。
- [x] **Step 3: 实现**
  新增字段全部可选（含 `QueueDeadline`、`MaxSourceBytes`，默认见 spec）；`Build.WindowsCI` 在 server 模式必填；`StateDir` 不进 config（`--state-dir` > `PVE_CI_STATE_DIR`，main 早期 `os.Setenv`）。
  unit：`User=pve-ci`、`StateDirectory=pve-ci`、`StateDirectoryMode=0700`、`Environment=PVE_CI_STATE_DIR=/var/lib/pve-ci`、`Restart=on-failure`、`RestartSec=10`、`TimeoutStopSec=600`、`NoNewPrivileges=yes`、`ProtectSystem=strict`、`ProtectHome=yes`、`PrivateTmp=yes`、`ReadWritePaths=/var/lib/pve-ci`。
  备份：`sqlite3 .backup` + rsync，0700/0600，`OnFailure=` 放 service，timer 只留 `Persistent=true`，落点独立于状态卷，能加密就 age。
  `secrets.LoadOrCreate` 用临时文件 + `os.Link` 原子落地；校验 0600/属主；`Key.Fingerprint()`；三个调用点迁到 `<stateDir>/reap-hmac.key`。
  `server migrate` 显式；启动只校验 `schema_version`；v1 的 launchd/scheduler 标注 macOS-only。
- [x] **Step 4: 覆盖清单**：`migrate` 幂等；恢复后 `integrity_check` 与 fingerprint；备份权限；属主不符拒绝。
- [x] **Step 5: 提交** `git add deploy/lxc testdata internal cmd .gitignore && git commit -m "feat: add config, lxc units, backup and migrate"`

---

## Task 12: hello-win 全链路验收

**Files:** `deploy/lxc/acceptance-phase1.md`、`scripts/acceptance/{gen-log.sh,run-phase1.sh}`、`scripts/acceptance/variants/{min-build.json,other-exe.json}`

- [x] **Step 1**：`pve-ci server migrate`（fresh stateDir 显式建库）；server 停止时 `pve-ci user add --offline --org admin`（bootstrap）；起 server（内网 + TLS）；`login`；建 project `hello-win`、注册集群、`config publish examples/hello-win/ci.json`（记 `config_sha`）。
- [x] **Step 2 正向**：`run submit --force --config-sha <sha>`，断言 `state=done`、`verdict=passed`、`cleanup.destroyed/isoDeleted=true`、events 含 `clone_started`、`artifacts/1` 的 `X-Archive-SHA256` == 本地 shasum、body 已脱敏。
- [x] **Step 3 负向（`run-phase1.sh` 按序执行；变体经 `config publish` 得新 `config_sha`；故障注入只经 faults 双门控；错误响应体统一 `{"code":"<snake_case>"}`）**
```text
测试失败      min-build.json (-min-build 99999)          -> failed/test_failed/10
构建守卫失败  other-exe.json                             -> failed/build_failed/10，无 clone_started
构建机不可达  PVE_CI_FAULT_ALLOW=1 PVE_CI_FAULT=build_unreachable -> build_infra_failed/20，重试 2 次
Journal 写失败 PVE_CI_FAULT_ALLOW=1 PVE_CI_FAULT=journal_fail     -> internal/50，无 clone/destroy
排队超时      config `queueDeadline=1s` + 长任务占槽          -> queue_refused/22
快照 ../      构造 tar                                   -> 400 path_escape（无 run）
快照 >256MiB  构造 tar                                   -> 413
快照弱化      快照内放弱化 ci.json + 正常配置               -> 仍按注册表配置执行
跨项目        第二项目临时创建后删                        -> 403 + 审计行
取消他人 run  runner token                               -> 403
无 CSRF/双凭据 cookie 直连 / cookie+Bearer                -> 403 / 400
VM 出站       `qm-guest-exec` 在 guest 内 curl 外网           -> 网关拒绝（keep-on-failure 现场手工执行）
candidate 崩  PVE_CI_FAULT_ALLOW=1 PVE_CI_FAULT=after_candidate -> VM 不存在则 aborted，存在则 unreachable→lost；均无第二台 VM
worker kill   杀 server 后重启                            -> 不重派，到期回收
同内容并发    两 agent 同源快照                            -> 1 leader + 1 attached
不同内容并发  两个 tar_sha                                -> 串行两个 run
```
- [x] **Step 4**：`gen-log.sh` 经真实 server 日志路径产生 >50MiB，验证轮转/压缩/保留；写事务中备份→删状态→恢复→`integrity_check`→历史可读→fingerprint 一致；演练升级/回滚；复核构建机防火墙残余风险。
- [x] **Step 5: 提交** `git add deploy/lxc/acceptance-phase1.md scripts/acceptance && git commit -m "test: record phase-1 acceptance"`

---

## Task 13: 通用化与开源收口

**Files:** `SECURITY.md`、`CONTRIBUTING.md`、`examples/README.md`、`.github/workflows/ci.yml`、`scripts/{audit-generic.sh,audit-allowlist.txt}`、`.gitignore`、`CHANGELOG.md`

- [x] **Step 1**：审计脚本扫 `internal/`、`cmd/` 的 `.go`（含 `_test.go`），allowlist 逐文件（`cmd/pve-ci/run_cmd_test.go`、脱敏样本正则、`internal/testutil/`）；扫描项含内网网段、绝对 home、用户名、公司名、项目名、`<pve-data-mount>`、`<pve-manager-version>`。
- [x] **Step 2**：运行，预期非 0，列出夹具（`internal/ciproj/ciproj_test.go`、`internal/paths/paths_test.go`，以及 `internal/pipeline`/`internal/staging`/`internal/preflight` 里残留的 `<pve-data-mount>`、`<pve-manager-version>` 字面量）。
- [x] **Step 3**：夹具改占位值；确认 `MirrorRoot`/`MinPVEVersion` 已进配置、核心无残留；SECURITY 写构建机防火墙例外、wrapper 与 env_keep 依赖、`local` 后端二期、共享 lan 机残余风险、审计哈希链未做；CI 跑 `gofmt -l`、`go vet`、`go test`、audit、`gitleaks`。
- [x] **Step 4**：Linux 与 macOS 各跑 `go test ./...`、`make build`、`dist/pve-ci --version`。
- [x] **Step 5: 提交** `git add -A && git commit -m "chore: release gate and security notes"`