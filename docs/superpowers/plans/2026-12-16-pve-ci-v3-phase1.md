# pve-ci v3 一期实施计划（LXC 单机 · v3.7）

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 在 PVE 的 LXC 里跑 `pve-ci server` 单进程，用 SQLite + 本地目录提供 API/UI/内嵌 worker，只接 `examples/hello-win`，构建经 Windows CI 实例，跑通"提交 → 构建 → 克隆 VM → 测试 → verdict → 销毁 → 归档"并留下可核对证据。

**Architecture:** `server`（API/UI/本地账号）、`store`（SQLite）、`runner`（包装 v1 pipeline）、`worker`（进程内领取 run、VMID、合并、reconcile、reaper）、`buildbackend`（一期只做 `windows-ci`）、宿主访问经 root 侧白名单 `pve-ci-host`。

**Tech Stack:** Go 1.27；`net/http`；`modernc.org/sqlite`；现有 `internal/pipeline`、`internal/pvetransport`、`internal/staging`、`internal/guestassets`；SQLite WAL；systemd。

**Spec:** `docs/superpowers/specs/2026-12-15-pve-ci-v3-architecture-design.md`（§25 为一期硬契约，§25.8 范围外；状态/事件/失败分类以附录 A 为准，表名与约束以附录 B 为准）。

## Global Constraints

- 模块 `github.com/MisonL/pve-ci`；Apache-2.0；无 CGO。
- 一期：一个项目（`examples/hello-win`）、一个集群、`maxParallel=1`；同 `pre_key+flags` 合并/attach，不同内容排队；**不做预热 spare**。
- **一期不做**（spec §25.8）：调度器、`local` 构建后端、PVE API token/transport、池/ACL、多集群、Postgres/对象存储/远程 worker、模板自动创建。
- 部署：unprivileged LXC（`192.0.2.10`/`vmbr0`），测试 VM 走 NAT `vmbr-ci`/`198.51.100.0/24`（网关 CT `192.0.2.11`/`198.51.100.1`）；LXC/CT 的 VMID 在 900–999 之外。
- 宿主访问（spec §16.2）：客户端只发裸动词，**ssh destination 之后不加 `--`**；`authorized_keys` 是 `command="sudo /usr/local/sbin/pve-ci-host",restrict,from="192.0.2.10"`；sudoers drop-in 两行（`Defaults:pve-ci env_keep += "SSH_ORIGINAL_COMMAND"` + 单条命令规则），安装为 `/etc/sudoers.d/pve-ci`（文件名为点号会被 sudo 静默忽略）；每个动词有固定参数元组，标志由 host 常量决定；wrapper 是唯一宿主出口。
- 构建机：`lan`（默认）/`nat`，防火墙默认关闭（用户拍板，显式例外）；专用**非管理员**账户，key 放 `%USERPROFILE%\.ssh\authorized_keys`；`C:\ci\runs\<runId>`、串行、20 分钟超时、无 PVE 凭据。
- 状态：中间态用附录 A 列表，终态一律 `state='done'` + verdict（`passed/failed/no_change/cancelled/aborted/lost`）；没有 `attached` 状态，follower 保持 `queued` + `attached_to=<leader>`；队列过滤 `attached_to = ''`。
- 表名：`vm_allocation`、`lease`、`event`、`idempotency_key`。
- 事件单一事实源：`journal.View`（Append/Events/CurrentEpoch/RetainUntil）；v3 用 store 实现，v1 CLI 用 ledger 适配器。**写失败不得执行破坏性操作**（clone/stop/start/destroy/ISO 删除/spare/supervisor/reap）。
- 任何 destroy 前复核 HMAC 标记且标记绑定 vmid（purpose 含 `<id>:<vmid>:<ts>`）。
- 快照：上传即校验 + 解包再校验（同一规则集）；`tar_sha`（寻址）与 `content_sha`（身份）分开；`(project, tar_sha)` 唯一；快照内 `ci.json` 永不执行。
- 标识符先过 `internal/schema` 再拼路径/SSH 参数。
- 失败分类/退出码：`test_failed`/`build_failed`→10，`infra_failed`/`build_infra_failed`→20，`queue_refused`→22，`config_invalid`→30，`internal`→50；仅 `build_infra_failed` 可重试（≤2 次，30s/2m）。
- 单写者：`server.cmd` 是唯一持锁者（复用现有 `lock.Acquire(dir, LeaseSpec)`）；worker 不取锁。
- 核心（`internal/`、`cmd/`）不出现内网 IP、绝对 home、用户名、公司名、项目名；白名单：`C:\ci\`、`testdata/`、`examples/`、`docs/`、`github.com/MisonL/pve-ci`。
- 每任务先写失败测试（真实断言，`ctx := context.Background()` 写全）、看它红，再实现；`go test ./...` 全绿才算完成。禁止改断言/跳步/改账本换绿。

## Review Focus

1. 畸形快照（两种分隔符、`..`、末尾点空格、保留名、重复路径、PAX 长名、炸弹、跨项目）→ Task 3。
2. 写不进去（SQLite/journal 失败）→ Task 1/6/7 断言不 clone/destroy/删 ISO。
3. 关键点死掉（candidate 后崩溃、kill -9、重启）→ Task 7。
4. 产物不可信（残缺/哈希不符/编译失败被当 infra）→ Task 4/6。
5. 越权（他人 run、日志、取消、成员、PAT 残留、双凭据）→ Task 2/8。

---

## Task 0: 前置（LXC / 网络 / wrapper / 构建机 / 割接）

**Files:** `deploy/pve-host/{pve-ci-host,sudoers.pve-ci,authorized_keys.example,selftest.sh}`、`deploy/lxc/README.md`

- [ ] **Step 1: 盘点**：PVE 必须 `pve-manager/9.3.x`；记录 900–999 存量、模板 899 保护位、thin 水位、ISO 存储、镜像挂载点、登记模板 VMID（写入 wrapper 常量）、回滚。

- [ ] **Step 2: 网络**：LXC 2C/2G/30G + 路由 `198.51.100.0/24 via 192.0.2.11`；`vmbr-ci` 无上行；网关 CT 双网卡，dnsmasq 只 bind 测试口，`ip_forward` + nftables 默认拒绝。验证：DHCP 可用、网关可达、出站被拒。

- [ ] **Step 3: wrapper / sudoers / authorized_keys**
  wrapper 按 spec §16.2 的动词表与逐动词参数元组实现：裸动词精确匹配 `^[a-z0-9-]+$`；参数按元组从 stdin 读、多余行 `exit 65`；标志全由 host 常量决定；校验 `..`/绝对路径/VMID 段（写 900–999，只读 900–999 ∪ 模板）/volid 前缀/镜像根/`realpath` 前缀/`iso-put` 上限/`exposure-probe` 网段。
  sudoers 装成 `/etc/sudoers.d/pve-ci`（0440 root:root），两行：`Defaults:pve-ci env_keep += "SSH_ORIGINAL_COMMAND"` 与 `pve-ci ALL=(root) NOPASSWD: /usr/local/sbin/pve-ci-host`。
  `authorized_keys`：`command="sudo /usr/local/sbin/pve-ci-host",restrict,from="192.0.2.10"`；控制器专用 ed25519 key + 预置 `known_hosts`（0600）。

- [ ] **Step 4: 真实往返自检**（`deploy/pve-host/selftest.sh`，裸动词 + stdin 参数，断言 wrapper 的具体拒绝原因；`sudo -l -U pve-ci` 显示唯一规则）
  正例：`qm-list`、`qm-config`（stdin `899`）、`qm-status`（`899`）、`qm-clone`（源 `899` 目标 `950`）、`pvesh-get`（`/nodes/<node>/status`）。
  负例：`qm-set-tags`（`899`）、`qm-destroy`（`899`）、`qm-clone`（目标 `899`）、`qm-config`（`100`）、`iso-delete`（`100:iso/x`）、`sha256`（`/etc/shadow`）、`exposure-probe`（`8.8.8.8`）、`qm-destroy` 多传一行、`scp`/`sftp` 连接。每条断言退出码与 stderr 关键字。
  最后在 900–999 用一次性 VM 跑 clone/start/stop/destroy。

- [ ] **Step 5: Windows CI**：`lan`（`windows-build-host` `192.0.2.19:8165`）或 `nat`；防火墙默认关闭；专用非管理员账户 + `%USERPROFILE%\.ssh\authorized_keys`；固定 host key；Go + Git Bash。验证交叉编译 `examples/hello-win` → PE32+ console → 三条 `buildGuards` 全过。未就绪则 Task 12 暂缓。

- [ ] **Step 6: 割接**：停 v1 launchd/cron/supervisor；v3 状态目录 `/var/lib/pve-ci`；独立 HMAC key（`<stateDir>/reap-hmac.key`）；确认 900–999 无 v1 遗留 VM；记录 v1/v3 key fingerprint 不同。

- [ ] **Step 7: 提交** `git add deploy && git commit -m "feat: add pve host wrapper and prerequisites"`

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
    PreKey, FullKey, EnvFingerprint, TarSHA, ContentSHA, ConfigSHA, FlagsJSON, IdempotencyKey, RequestHash string
    CreatedAt, StartedAt, FinishedAt, Deadline time.Time; Epoch int; VerdictJSON []byte }
type CreateRunParams struct{ ID, Project, Actor, Cluster, PreKey, TarSHA, ContentSHA, ConfigSHA,
    FlagsJSON, IdempotencyKey, RequestHash string; Priority int; Deadline time.Time }
func (s *Store) CreateRun(ctx, p CreateRunParams) (run *Run, created bool, err error) // ErrIdempotencyConflict, ErrDuplicateRun
func (s *Store) SealRun(ctx, id, preKey, fullKey, envFingerprint string) error
func (s *Store) AttachRun(ctx, followerID, leaderID string) error
func (s *Store) GetRun(ctx, id string) (*Run, error)
func (s *Store) TransitionRun(ctx, id, from, to string, epoch int) (*Run, error)   // ErrStateConflict
func (s *Store) SetVerdict(ctx, id string, raw []byte) error
func (s *Store) NextQueued(ctx, cluster string, now time.Time) (*Run, error)       // ErrNoSlot；attached_to = ''
func (s *Store) ActiveRunByKey(ctx, project, preKey, flagsJSON string) (*Run, error) // ErrNotFound，只匹配未终态
func (s *Store) FollowersOf(ctx, leaderID string) ([]*Run, error)
func (s *Store) RecordAttempt(ctx, runID string, outcome, errText string) (int, error) // 返回第几次
func (s *Store) Attempts(ctx, runID string) (int, error)
func (s *Store) AppendEvent(ctx, ev Event) (int64, error)                          // ErrDuplicateEvent
func (s *Store) Events(ctx, runID string, afterSeq int64) ([]Event, error)
type Lease struct{ Kind, Resource, InstanceID string; Epoch int; ExpiresAt time.Time }
func (s *Store) ClaimLease(ctx, kind, resource, instanceID string, ttl time.Duration, now time.Time) (*Lease, error) // ErrLeaseBusy
func (s *Store) RenewLease(ctx, kind, resource, instanceID string, ttl time.Duration, now time.Time) error
func (s *Store) LeaseOf(ctx, kind, resource string) (*Lease, error)
func (s *Store) ReleaseLease(ctx, kind, resource, instanceID string) error
func (s *Store) AllocateVMID(ctx, cluster, runID string, from, to int) (int, error) // ErrNoVMID
func (s *Store) ReleaseVMID(ctx, cluster string, vmid int, runID string) error
func (s *Store) PutSnapshot(ctx, p SnapshotRow) error
func (s *Store) GetSnapshot(ctx, project, tarSHA string) (*SnapshotRow, error)
type SnapshotRow struct{ Project, TarSHA, ContentSHA, Actor string; Size int64; CreatedAt time.Time }
func (s *Store) PutCIConfig(ctx, project, sha, schemaVersion string, raw []byte) error
func (s *Store) GetCIConfig(ctx, project, sha string) (*CIConfigRow, error)
func (s *Store) ListCIConfigs(ctx, project string) ([]CIConfigRow, error)
type CIConfigRow struct{ Project, SHA, SchemaVersion string; Raw []byte; CreatedAt time.Time }
func (s *Store) ListRuns(ctx, project string, limit int) ([]*Run, error)
func (s *Store) CreateProject(ctx, id, name string) error; func (s *Store) ListProjects(ctx) ([]Project, error)
func (s *Store) DeleteProject(ctx, id string) error
func (s *Store) AddMember(ctx, projectID, userID, role string) error
func (s *Store) ListMembers(ctx, projectID string) ([]Member, error)
func (s *Store) RemoveMember(ctx, projectID, userID string) error
func (s *Store) ProjectRole(ctx, userID, projectID string) (string, error) // ErrNotMember
func (s *Store) CreateCluster(ctx, id, node string) error; func (s *Store) ListClusters(ctx) ([]Cluster, error)
func (s *Store) ListAudit(ctx, limit int) ([]AuditRow, error)
func (s *Store) PruneIdempotency(ctx, before time.Time) (int, error)
```
表：`schema_version`、`runs(attached_to TEXT NOT NULL DEFAULT '')`、`attempt(id,run_id,n,outcome,err_text,at)`、`event`（`UNIQUE(run_id,epoch,seq)`）、`lease`（部分唯一 `WHERE active=1`）、`vm_allocation`（部分唯一 `WHERE state<>'released'`）、`idempotency_key`（`UNIQUE(actor,project_id,key)` + `expires_at`）、`users`、`sessions`、`tokens`、`projects`、`project_members`、`clusters`、`ci_configs`、`source_snapshots`、`audit_log` + 禁改删 trigger。不建 `schedule_fire`。

- [ ] **Step 1: 失败测试**
```go
func TestCreateRunIdempotencyTTLAndVMIDReuse(t *testing.T) {
	s := openTemp(t); ctx := context.Background(); now := time.Unix(1781000000, 0)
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
	if _, created3, err := s.CreateRun(ctx, mk("20261216T010203-demo-efgh", "rh2")); err != nil || !created3 { t.Fatalf("reuse after ttl: %v %v", created3, err) }
	v, err := s.AllocateVMID(ctx, "c1", r.ID, 900, 999); if err != nil { t.Fatal(err) }
	if err := s.ReleaseVMID(ctx, "c1", v, r.ID); err != nil { t.Fatal(err) }
	if v2, err := s.AllocateVMID(ctx, "c1", r.ID, 900, 999); err != nil || v2 != v { t.Fatalf("reuse: %d %v", v2, err) }
}
func TestQueueFollowerAndLeaseFence(t *testing.T) {
	s := openTemp(t); ctx := context.Background(); now := time.Unix(1781000000, 0)
	leader, _ := s.CreateRun(ctx, mkRun("20261216T010203-demo-abcd")); f, _ := s.CreateRun(ctx, mkRun("20261216T010203-demo-efgh"))
	if err := s.AttachRun(ctx, f.ID, leader.ID); err != nil { t.Fatal(err) }
	got, err := s.NextQueued(ctx, "c1", now)
	if err != nil || got.ID != leader.ID { t.Fatalf("leader only: %v %v", got, err) }
	if err := s.TransitionRun(ctx, leader.ID, "queued", "running", leader.Epoch); err != nil { t.Fatal(err) }
	if _, err := s.NextQueued(ctx, "c1", now); !errors.Is(err, ErrNoSlot) { t.Fatalf("follower must stay queued: %v", err) }
	if _, err := s.ClaimLease(ctx, "worker", "c1", "inst1", time.Minute, now); err != nil { t.Fatal(err) }
	if _, err := s.ClaimLease(ctx, "worker", "c1", "inst2", time.Minute, now); !errors.Is(err, ErrLeaseBusy) { t.Fatal("fence") }
	l, err := s.ClaimLease(ctx, "worker", "c1", "inst2", time.Minute, now.Add(2*time.Minute))
	if err != nil || l.Epoch != 2 { t.Fatalf("takeover: %+v %v", l, err) }
	if err := s.RawExecForTest(`DELETE FROM audit_log`); err == nil { t.Fatal("audit delete must abort") }
}
```
- [ ] **Step 2: 运行**：`go test ./internal/store -run 'TestCreateRun|TestQueue' -v` → FAIL（`undefined: Open`）。
- [ ] **Step 3: 实现**：DSN `_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)`；库 0600；`EffectivePriority=priority+min(wait/Hour,10)`；`TransitionRun` 用 `WHERE id=? AND state=? AND epoch=?`；`ActiveRunByKey` 过滤 `state<>'done'`。
- [ ] **Step 4: 覆盖清单（每条一个子测试）**：只读目录 `CreateRun` 返回错误（`Open` 允许只读打开）；两实例并发 `AppendEvent` 均成功且 seq 不重；`GetSnapshot` 跨项目 `ErrNotFound`；`SealRun` 后 `FullKey/EnvFingerprint` 可读；`RecordAttempt` 三次返回 1/2/3。
- [ ] **Step 5: 提交** `git add internal/store internal/testutil go.mod go.sum && git commit -m "feat: add sqlite store"`

---

## Task 2: 标识符 schema、账号、角色、会话、令牌与审计

**Files:** `internal/schema/{schema.go,schema_test.go}`、`internal/auth/{auth.go,roles.go,auth_test.go,roles_test.go}`、Modify `internal/store/store.go`

**Interfaces:**
```go
// internal/schema
func ValidHex64(s string) bool; func ValidProjectSlug(s string) bool
func ValidRunID(s string) bool;  func ValidClusterID(s string) bool

// internal/auth
type Subject struct{ ID, Name, OrgRole string }
type Action string // read_run/read_logs/submit_run/cancel_own/cancel_other/publish_config/manage_members/manage_tokens/manage_clusters/read_audit/reap/destroy
func Allowed(orgRole string, a Action) bool
func ProjectAllowed(projectRole string, a Action) bool
func RoleRank(role string) int
func HashPassword(pw string) (string, error); func VerifyPassword(stored, pw string) error
func NewLocal(st *store.Store, now func() time.Time) *Authenticator
func (a *Authenticator) CreateUser(ctx, name, pw, orgRole string) (id string, err error) // id = "u_<name>"
func (a *Authenticator) DisableUser(ctx, id string) error
func (a *Authenticator) ChangePassword(ctx, id, pw string) error
func (a *Authenticator) Login(ctx, name, pw, ua, ip string) (token, csrf string, err error)
func (a *Authenticator) Authenticate(ctx, token, bearer string) (*Subject, error) // ErrAmbiguousCredentials
func (a *Authenticator) Logout(ctx, token string) error
func (a *Authenticator) CreateToken(ctx, issuer *Subject, projectID, role string, ttl time.Duration) (id, plain string, err error) // ErrForbidden
func (a *Authenticator) RevokeToken(ctx, id string) error
func (a *Authenticator) Audit(ctx, actor, action, target, result string, detail map[string]any) error
```
- [ ] **Step 1: 失败测试**
```go
func TestIdentifierSchema(t *testing.T) {
	slug := map[string]bool{"demo-app": true, "Demo": false, "a..b": false, "-lead": false, strings.Repeat("a", 65): false}
	for s, ok := range slug { if schema.ValidProjectSlug(s) != ok { t.Fatalf("slug %q", s) } }
	run := map[string]bool{"20261216T010203-demo-abcd": true, "20261216T010203-demo-ABCD": false, "20261216T010203-demoapp-abcd": true}
	for s, ok := range run { if schema.ValidRunID(s) != ok { t.Fatalf("run %q", s) } }
	cl := map[string]bool{"c1": true, "C1": false, strings.Repeat("a", 33): false}
	for s, ok := range cl { if schema.ValidClusterID(s) != ok { t.Fatalf("cluster %q", s) } }
	for _, bad := range []string{"abc", strings.Repeat("g", 64), strings.ToUpper(testutil.Hex64("x"))} {
		if schema.ValidHex64(bad) { t.Fatalf("%q", bad) }
	}
}
func TestSessionRevocationPaths(t *testing.T) {
	a, clk := newAuth(t); ctx := context.Background()
	tok, csrf, err := a.Login(ctx, "admin", "pw", "ua", "192.0.2.5"); if err != nil || csrf == "" { t.Fatalf("%v", err) }
	clk.Advance(3 * time.Hour)
	if _, err := a.Authenticate(ctx, tok, ""); !errors.Is(err, ErrUnauthenticated) { t.Fatal("idle expiry") }
	tok, _, _ = a.Login(ctx, "admin", "pw", "ua", "192.0.2.5"); clk.Advance(13 * time.Hour)
	if _, err := a.Authenticate(ctx, tok, ""); !errors.Is(err, ErrUnauthenticated) { t.Fatal("absolute expiry") }
	tok, _, _ = a.Login(ctx, "admin", "pw", "ua", "192.0.2.5")
	_ = a.Logout(ctx, tok)
	if _, err := a.Authenticate(ctx, tok, ""); !errors.Is(err, ErrUnauthenticated) { t.Fatal("logout") }
	tok, _, _ = a.Login(ctx, "admin", "pw", "ua", "192.0.2.5")
	uid, _ := a.CreateUser(ctx, "bob", "pw2", "runner")
	if err := a.DisableUser(ctx, uid); err != nil { t.Fatal(err) }
	if _, err := a.Authenticate(ctx, tok, ""); !errors.Is(err, ErrUnauthenticated) { t.Fatal("disable must revoke") }
}
func TestPATCeilingAndDisable(t *testing.T) {
	a, _ := newAuth(t); ctx := context.Background()
	if _, _, err := a.CreateToken(ctx, &auth.Subject{ID: "u_r", Name: "r", OrgRole: "runner"}, "p1", "admin", time.Hour); !errors.Is(err, ErrForbidden) { t.Fatal("ceiling") }
	admin := &auth.Subject{ID: "u_a", Name: "a", OrgRole: "admin"}
	_, plain, err := a.CreateToken(ctx, admin, "p1", "runner", 90*24*time.Hour); if err != nil { t.Fatal(err) }
	if _, err := a.Authenticate(ctx, "", plain); err != nil { t.Fatal(err) }
	_ = a.DisableUser(ctx, "u_a")
	if _, err := a.Authenticate(ctx, "", plain); !errors.Is(err, ErrUnauthenticated) { t.Fatal("disabled PAT must 401") }
	if _, err := a.Authenticate(ctx, "sess", "pat"); !errors.Is(err, ErrAmbiguousCredentials) { t.Fatal("dual creds") }
}
```
- [ ] **Step 2: 运行** → FAIL（`undefined: ValidProjectSlug`、`undefined: NewLocal`）。
- [ ] **Step 3: 实现**：PBKDF2-SHA256 ≥600k；session 存 `sha256(token)` + `csrf_hash`，12h 绝对 + 2h 空闲；禁用/改密/移除成员删会话并吊销 token；PAT 32B、90 天、签发角色 ≤ 签发者（org 角色仅 org admin；项目角色仅 project admin 且 ≤ 自身）；登录限流 10/min、5 次锁 5 分钟；`Authenticate` 每请求校验 `users.status` 与成员关系。
- [ ] **Step 4: 覆盖清单**：项目 admin 签 ≤ 自身成功、签更高 403；非成员签项目 token 403；成员移除后 PAT 读该项目 403；`Audit` 写失败返回错误。
- [ ] **Step 5: 提交** `git add internal/schema internal/auth internal/store && git commit -m "feat: add identifier schema and local auth"`

---

## Task 3: 源码快照（上传即校验 + 安全解包）

**Files:** `internal/source/{source.go,unpack.go,rules.go,source_test.go,unpack_test.go}`

**Interfaces:**
```go
func NewStore(root string, st *store.Store) *Store
func (s *Store) Save(ctx, project, actor string, r io.Reader, maxBytes int64) (*store.SnapshotRow, error) // ErrTooLarge/ErrSecretDetected
func (s *Store) Open(ctx, tarSHA string) (*os.File, error)
func (s *Store) Path(tarSHA string) (string, error)
type Limits struct{ MaxEntryBytes, MaxTotalBytes int64; MaxEntries int }
func DefaultLimits() Limits
type Manifest struct{ Files map[string]string; TotalBytes int64 }
func Validate(archivePath string, lim Limits) (*Manifest, error)
func Unpack(archivePath, dst, wantTarSHA string, lim Limits) (*Manifest, error)
func ContentSHA(m *Manifest) (string, error)
var ErrPathEscape, ErrUnsupportedEntry, ErrArchiveTooLarge, ErrTarSHAMismatch, ErrSecretDetected error
```
校验顺序固定：归一化分隔符（`/` 与 `\` 都是分隔符）→ 路径逃逸（绝对、`..` 段、修剪末尾点空格后变成 `..`）→ 名称规则（保留名按基名、非法字符、空分量、>255、大小写碰撞）→ 重复路径/前缀冲突 → 体积/条目数。
- [ ] **Step 1: 失败测试**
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
		if _, err := Validate(mkTar(t, []entry{{c.name, c.typ}}), DefaultLimits()); !errors.Is(err, c.want) {
			t.Fatalf("%q: %v", c.name, err)
		}
	}
}
```
```go
func TestValidateDuplicatesPrefixLimitsAndPax(t *testing.T) {
	lim := Limits{MaxEntryBytes: 1 << 20, MaxTotalBytes: 1 << 20, MaxEntries: 2}
	if _, err := Validate(mkTar(t, []entry{{"a.txt", tar.TypeReg}, {"a.txt", tar.TypeReg}}), lim); !errors.Is(err, ErrUnsupportedEntry) { t.Fatal("dup") }
	if _, err := Validate(mkTar(t, []entry{{"a", tar.TypeReg}, {"a/b", tar.TypeReg}}), lim); !errors.Is(err, ErrUnsupportedEntry) { t.Fatal("prefix") }
	if _, err := Validate(mkTar(t, []entry{{"a", tar.TypeReg}, {"b", tar.TypeReg}, {"c", tar.TypeReg}}), lim); !errors.Is(err, ErrArchiveTooLarge) { t.Fatal("count") }
	if _, err := Validate(mkTarWithPax(t, "../../evil"), lim); !errors.Is(err, ErrPathEscape) { t.Fatal("pax longname recheck") }
	if _, err := Validate(mkTarWithGnuLongName(t, "../../evil"), lim); !errors.Is(err, ErrPathEscape) { t.Fatal("gnu longname recheck") }
}
func TestUnpackRevalidatesAndCleans(t *testing.T) {
	bad := mkTar(t, []entry{{"../x", tar.TypeReg}}); dst := t.TempDir()
	if _, err := Unpack(bad, dst, "", DefaultLimits()); !errors.Is(err, ErrPathEscape) { t.Fatal(err) }
	if ents, _ := os.ReadDir(dst); len(ents) != 0 { t.Fatal("dst must stay empty") }
	good := mkTar(t, []entry{{"a.txt", tar.TypeReg}})
	if _, err := Unpack(good, dst, testutil.Hex64("wrong"), DefaultLimits()); !errors.Is(err, ErrTarSHAMismatch) { t.Fatal("sha gate") }
	if _, err := Unpack(good, dst, "", DefaultLimits()); err != nil { t.Fatal(err) }
}
func TestSaveRejectsSecretsBeforeCommit(t *testing.T) {
	s := openSource(t); var sha [32]byte
	_, err := s.Save(ctx, "demo", "actor", bytes.NewReader(mkTar(t, []entry{{"id_rsa", tar.TypeReg, "-----BEGIN OPENSSH PRIVATE KEY-----\nAAA\n-----END OPENSSH PRIVATE KEY-----\n"}})), 1<<20)
	if !errors.Is(err, ErrSecretDetected) { t.Fatal(err) }
	if _, statErr := os.Stat(filepath.Join(s.root, "sources", hex.EncodeToString(sha[:])+".tar")); !os.IsNotExist(statErr) { t.Fatal("must not commit") }
}
func TestContentSHAIsDeterministic(t *testing.T) {
	m1 := &Manifest{Files: map[string]string{"b": testutil.Hex64("b"), "a": testutil.Hex64("a")}}
	m2 := &Manifest{Files: map[string]string{"a": testutil.Hex64("a"), "b": testutil.Hex64("b")}}
	s1, _ := ContentSHA(m1); s2, _ := ContentSHA(m2)
	if s1 != s2 || len(s1) != 64 { t.Fatalf("%q %q", s1, s2) }
}
```
- [ ] **Step 2: 运行** → FAIL（`undefined: Validate`）。
- [ ] **Step 3: 实现**：`rules.go` 单一校验器按上述顺序；`Save` 流式算 `tar_sha` → 密钥模式（PEM 块、`PVEAPIToken=`、`Bearer `、`AKIA`）→ `Validate` → 写临时文件 → `rename`；命中模式写审计行；`Unpack` 重跑 `Validate` 后校验 `wantTarSHA`，失败清空目标。
- [ ] **Step 4: 覆盖清单**：setuid 位（`tar.TypeReg | 0o4000`）拒绝；`ContentSHA` 大小写/顺序稳定；`Save` 超 256MiB → `ErrTooLarge`。
- [ ] **Step 5: 提交** `git add internal/source && git commit -m "feat: add validated source snapshots"`

---

## Task 4: 构建后端（一期只做 windows-ci）

**Files:** `internal/buildbackend/{backend.go,windows.go,windows_test.go}`

**Interfaces:**
```go
type Request struct{ RunID, Project, SourceTar string; CIJSON []byte; Timeout time.Duration }
type Result struct{ ProductsDir, ManifestPath, LogPath, EnvFingerprint string }
type Backend interface{ Name() string; Build(ctx, Request) (Result, error); EnvFingerprint(ctx) (string, error) }
var ErrBuildFailed, ErrBuildInfra error
type ExecFn func(ctx context.Context, argv []string, stdin io.Reader) (stdout, stderr []byte, err error)
type WindowsCIConfig struct{ Host string; Port int; User, RemoteRoot, IdentityFile, KnownHosts string
    NetworkMode, FirewallMode string; BuildTimeout time.Duration }
func NewWindowsCI(cfg WindowsCIConfig) Backend
func newWindowsCI(cfg WindowsCIConfig, exec ExecFn) Backend
```
- [ ] **Step 1: 失败测试**
```go
func TestWindowsBuildSuccessAndCleanup(t *testing.T) {
	tarPath := writeTar(t, "main.go", "package main\n")
	ex := &fakeExec{steps: []fakeStep{{stdout: "go1.27.5 windows/amd64"}, {stdout: "built"}, {stdout: testutil.Hex64("p") + "  hello-win.exe\n"}}}
	b := newWindowsCI(WindowsCIConfig{Host: "h", Port: 22, User: "ci", RemoteRoot: `C:\ci\runs`,
		IdentityFile: "/k", KnownHosts: "/kh", BuildTimeout: time.Minute}, ex.fn)
	res, err := b.Build(ctx, Request{RunID: "20261216T010203-demo-abcd", Project: "demo", SourceTar: tarPath, CIJSON: []byte(`{"build":[]}`)})
	if err != nil || res.EnvFingerprint == "" { t.Fatalf("%v %+v", err, res) }
	if !ex.cleanedRunDir("20261216T010203-demo-abcd") { t.Fatal("cleanup") }
	for _, argv := range ex.sshArgvs {
		for _, want := range []string{"-i", "-o", "IdentitiesOnly=yes", "StrictHostKeyChecking=yes", "BatchMode=yes", "UserKnownHostsFile=/kh"} {
			if !slices.Contains(argv, want) { t.Fatalf("argv %v missing %s", argv, want) }
		}
	}
}
func TestWindowsBuildClassification(t *testing.T) {
	exit1 := newWindowsCI(WindowsCIConfig{Host: "h", BuildTimeout: time.Minute}, (&fakeExec{err: &exec.ExitError{Code: 1}}).fn)
	if _, err := exit1.Build(ctx, req()); !errors.Is(err, ErrBuildFailed) || errors.Is(err, ErrBuildInfra) { t.Fatalf("exit1: %v", err) }
	to := newWindowsCI(WindowsCIConfig{Host: "h", BuildTimeout: time.Minute}, (&fakeExec{err: context.DeadlineExceeded}).fn)
	if _, err := to.Build(ctx, req()); !errors.Is(err, ErrBuildInfra) || errors.Is(err, ErrBuildFailed) { t.Fatalf("timeout: %v", err) }
}
func TestWindowsBuildRejectsInjectionAndUnsafeTar(t *testing.T) {
	for _, rid := range []string{"a;b", "a&&b", "a`b", "../a"} {
		ex := &fakeExec{}
		if _, err := newWindowsCI(WindowsCIConfig{Host: "h"}, ex.fn).Build(ctx, Request{RunID: rid, SourceTar: writeTar(t, "x", "y")}); err == nil || ex.calls != 0 { t.Fatalf("%q", rid) }
	}
	ex := &fakeExec{}
	if _, err := newWindowsCI(WindowsCIConfig{Host: "h"}, ex.fn).Build(ctx, Request{RunID: "20261216T010203-demo-abcd", SourceTar: mkTar(t, []entry{{"../evil", tar.TypeReg}})}); err == nil || ex.calls != 0 { t.Fatal("unsafe tar must not reach remote") }
	if max := runTwoConcurrentBuilds(t); max > 1 { t.Fatalf("serial: %d", max) }
}
```
- [ ] **Step 2: 运行** → FAIL（`undefined: newWindowsCI`）。
- [ ] **Step 3: 实现**：先 `source.Validate`；源码 tar 走 stdin；远端算 sha 比对后 `tar -xf`（不含 `--no-same-owner` 之类的可变项，固定 argv）；`RemoteRoot` 目录名只允许 runID 正则；超时后 `taskkill /T` 并清目录（成功/失败都清）；`EnvFingerprint` = 远端 `go version` + Git Bash 版本；`Result.ProductsDir` 按 manifest 还原文件树。
- [ ] **Step 4: 覆盖清单**：产物缺失/sha 不符 → `ErrBuildFailed`；ssh 连接失败 → `ErrBuildInfra`；清理在两条路径都执行。
- [ ] **Step 5: 提交** `git add internal/buildbackend && git commit -m "feat: add windows ci build backend"`

---

## Task 5: 宿主 wrapper 接入、平台化 ISO、preflight 与配置字段

**Files:** `internal/pvetransport/{ssh.go,transport.go,fake.go,wrapper.go,wrapper_test.go,transport_test.go,scripts_contract_test.go}`、`internal/staging/{iso.go,linux.go,builder_test.go,iso_test.go}`、`internal/preflight/{preflight.go,preflight_test.go}`、`internal/config/{config.go,config_test.go}`、`internal/pipeline/{run.go,water.go,reconcile.go,reap.go}`、`cmd/pve-ci/supervisor_cmd.go`

**Interfaces:**
```go
func (t *SSHTransport) HostVerb(ctx, verb string, stdin io.Reader) ([]byte, error) // 裸动词 + 元组校验；ErrTokenInvalid
func LinuxBuilder() ISOBuilder
func DefaultBuilder() ISOBuilder
func CheckBuildChain(lookup func(string)(string,error), goos string) Item
// config 新增（可选字段，v1 default.json 仍可 Load）：
//   IdentityFile, KnownHosts, MirrorRoot, MinPVEVersion, BackupWindow, Addr, TLSCert, TLSKey
```
**transport → wrapper 动词（行 = 现有 Transport 接口方法；一个都不能漏）**
| 方法 | 动词 | 校验 |
|---|---|---|
| QmClone/QmStart/QmStop/QmShutdown/QmDestroy/QmUnlock | `qm-*` | vmid 900–999；clone 源=模板常量 |
| QmConfig/QmStatus/QmList/QmPending/QmListSnapshot | `qm-*` | 只读；vmid 900–999 ∪ 模板 |
| QmSet*（tags/digest/scsi-iso/protection/delete） | `qm-set-*` | 键集合固定；vmid 900–999 |
| GuestExecSync/GuestExecAsync | `qm-guest-exec` | vmid；子命令白名单 |
| ExecStatus | `qm-guest-exec-status` | vmid + pid 数字 |
| GuestCmd | `qm-guest-cmd` | vmid + 子命令白名单 |
| FileRead/FileReadAll | `pvesh-get`（`.../agent/file-read`） | vmid 段；count/offset 上限 |
| PveshGet（node/storage/task/qemu/pending/status/current） | `pvesh-get` | path 模板 + vmid 段 |
| PvesmPath | `pvesm-path` | 存储名常量 |
| StorageStatus/PStorageContent | `storage-status`/`pvesh-get` | 存储名常量 |
| scriptDefs（lvs/vgs/thin-water/task/ssh-audit/exposure-probe/mirror/iso/sha256） | 各自动词 | 常量/前缀/网段 |
| LogMirrorPut/Get/ProbeDelete（原内联 `sh -c`） | `mirror-put/get/probe-delete` | 根为 host 常量 |
| IsoAlloc/IsoPut/IsoPath/IsoDelete | `iso-*` | volid 前缀；realpath; 上限 |
| HostSh 调用点（run/water/reconcile/reap/supervisor_cmd） | 改走对应 HostVerb 方法 | 不允许保留 `exec sh -c` |

- [ ] **Step 1: 失败测试**
```go
func TestHostVerbProtocol(t *testing.T) {
	var got [][]string
	tp := newSSHWithExec(t, func(ctx context.Context, name string, argv []string, stdin io.Reader) ([]byte, []byte, error) {
		got = append(got, append([]string{name}, argv...)); return []byte("ok"), nil, nil
	})
	if _, err := tp.HostVerb(ctx, "qm;rm", nil); !errors.Is(err, ErrTokenInvalid) { t.Fatal("bare verb") }
	if _, err := tp.HostVerb(ctx, "qm-clone", strings.NewReader("../x\n")); !errors.Is(err, ErrTokenInvalid) { t.Fatal("arg escape") }
	if _, err := tp.HostVerb(ctx, "qm-clone", strings.NewReader("899\n")); !errors.Is(err, ErrTokenInvalid) { t.Fatal("target 899") }
	if _, err := tp.HostVerb(ctx, "qm-clone", strings.NewReader("950\n")); err != nil { t.Fatal(err) }
	argv := got[len(got)-1]
	if argv[len(argv)-1] != "qm-clone" || argv[len(argv)-2] == "--" { t.Fatalf("argv=%v", argv) }
	for _, want := range []string{"-i", "IdentitiesOnly=yes", "StrictHostKeyChecking=yes", "BatchMode=yes", "ConnectTimeout=10", "ServerAliveInterval=30"} {
		if !slices.Contains(argv, want) { t.Fatalf("argv %v missing %s", argv, want) }
	}
}
func TestEveryTransportMethodIsWhitelisted(t *testing.T) {
	for name, c := range transportCases() {
		if !wrapperVerbs[c.verb] { t.Fatalf("%s -> %q", name, c.verb) }
		if strings.Contains(c.verb, " ") || strings.Contains(c.verb, ";") { t.Fatalf("%s compound verb", name) }
	}
}
func TestDefaultBuilderSelectionOnly(t *testing.T) {
	if DefaultBuilder() == nil || LinuxBuilder() == nil { t.Fatal("builders") }
	switch runtime.GOOS {
	case "linux": if reflect.ValueOf(DefaultBuilder()).Pointer() != reflect.ValueOf(LinuxBuilder()).Pointer() { t.Fatal("linux default") }
	}
}
```
- [ ] **Step 2: 运行** → FAIL（`undefined: HostVerb`）。
- [ ] **Step 3: 实现**：私有 `hostVerb(verb string, stdin io.Reader, validate func() error)` 是唯一出口；typed 方法各自校验后调用；删除 `ScpUpload` 与所有内联 `sh -c`；`staging.Build` 的 nil builder 默认 `DefaultBuilder()`；`runner` 注入 `DefaultBuilder()`；`CheckBuildChain(lookup, goos)` 按平台查工具；`CheckLogMirror`/`CheckBackupWindow` 读配置；`/mnt/pve-data` 与 `pve-manager/9.3` 从核心移除（`MirrorRoot`/`MinPVEVersion`）。
- [ ] **Step 4: 覆盖清单**：`transportCases()` 枚举所有方法（编译期接口断言 + AST 检查漏项）；每个方法一次调用断言末位是白名单动词；config 新字段进 `fullJSON` 夹具且 `default.json` 仍可 Load。
- [ ] **Step 5: 提交** `git add internal/pvetransport internal/staging internal/preflight internal/config internal/pipeline cmd/pve-ci && git commit -m "feat: route host ops through pve-ci-host"`

---

## Task 6: Journal、verdict/cliexit、脱敏、runner 抽取与破坏性闸门

**Files:** `internal/journal/{journal.go,journal_test.go}`、`internal/verdict/verdict.go`、`internal/cliexit/{cliexit.go,cliexit_test.go}`、`internal/archive/{redact.go,redact_test.go,archive.go}`、`internal/runner/{runner.go,runner_test.go}`、`internal/pipeline/{run.go,run_test.go,build_test.go,products_store.go,products_test.go,spare_wiring_test.go,spare.go,reap.go,reconcile.go}`、`internal/supervisor/{supervisor.go,supervisor_test.go}`、`internal/pvetransport/{ssh.go,transport.go}`、`cmd/pve-ci/{run_cmd.go,supervisor_cmd.go,products.go,products_test.go}`、`skill/references/errors.md`

**Interfaces:**
```go
// internal/journal
type View interface {
	Append(ctx context.Context, typ string, data any) error
	Events() ([]ledger.Event, error)
	CurrentEpoch() int
	RetainUntil() time.Time
}
func NewLedger(l *ledger.Ledger) View
func NewStore(st *store.Store, runID string, epoch int, now func() time.Time) View

// internal/runner
type Request struct{ RunID, Project, SourceDir, CIJSONPath string; VMID, Epoch int; Flags pipeline.RunOptions }
type Result struct{ RunID string; Verdict *verdict.Verdict; ArchivePath string }
type Deps struct{ T pvetransport.Transport; J journal.View; Cache *pipeline.Cache; StateDir string
	Cfg *config.Config; Backend buildbackend.Backend; ISOBuild func(staging.BuildRequest) (staging.ISOInfo, error)
	HMACKey *secrets.Key; AllocVM func(ctx context.Context) (int, error); ProductsExist func(sha string) bool
	Now func() time.Time; Loc *time.Location; Emit io.Writer }
func New(d Deps) *Runner
func (r *Runner) Run(ctx, Request) (Result, error) // 正常终态返回 (Result,nil)；journal/internal 事件失败返回 error 且 Result.Verdict 尽量填充
func (k *secrets.Key) MarkRun(runID string, vmid int, now time.Time) string // purpose 含 <id>:<vmid>:<ts>

// internal/pipeline
type Deps struct{ ...; L journal.View; ISOBuild func(staging.BuildRequest) (staging.ISOInfo, error); Backend buildbackend.Backend }
func StoreProducts(root string, p *ciproj.Project, srcDir string) (string, error)
func ProductsExist(root, sha string) bool
// cliexit
func CodeForClass(class string) int // 10/20/22/30/50
```
- [ ] **Step 1: 失败测试**
```go
func TestFailureClassExitCodes(t *testing.T) {
	for _, c := range []struct{ c string; code int }{{verdict.BuildFailed, 10}, {verdict.BuildInfraFailed, 20},
		{verdict.QueueRefused, 22}, {verdict.ConfigInvalid, 30}, {verdict.Internal, 50}, {verdict.TestFailed, 10}} {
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
	for _, typ := range []string{"clone_started", "stop_issued", "destroy_issued", "iso_delete_issued"} {
		fx := newRunnerFx(t, failingAtJournal{typ: typ})
		_, _ = fx.r.Run(ctx, fx.request())
		if fx.calls.count("QmClone") != 0 && typ == "clone_started" { t.Fatalf("%s cloned", typ) }
		if typ == "destroy_issued" && fx.calls.count("QmDestroy") != 0 { t.Fatal("destroyed without intent") }
		if typ == "iso_delete_issued" && fx.calls.count("IsoDelete") != 0 { t.Fatal("iso deleted without intent") }
	}
}
func TestTeardownOrderAndNoSkip(t *testing.T) {
	fx := newRunnerFx(t, okJournal{})
	_, _ = fx.r.Run(ctx, fx.request())
	seq := fx.calls.sequence()
	want := []string{"QmShutdown", "QmDestroy", "IsoDelete"}
	if !slices.IsSubset(want, seq) || index(seq, "QmDestroy") > index(seq, "IsoDelete") { t.Fatalf("seq %v", seq) }
	fx2 := newRunnerFx(t, okJournal{}); fx2.T.DestroyErr = errors.New("busy")
	_ = fx2.r.Run(ctx)
	if fx2.calls.count("IsoDelete") != 1 { t.Fatal("ISO delete must still run when destroy fails") }
}
func TestBuildErrorMappingAndNoSpare(t *testing.T) {
	fx := newRunnerFx(t, okJournal{}); fx.BuildErr = buildbackend.ErrBuildFailed
	res, _ := fx.r.Run(ctx, fx.request())
	if res.Verdict.FailureClass != verdict.BuildFailed || res.Verdict.Retryable { t.Fatal("build_failed") }
	fx.BuildErr = nil; _, _ = fx.r.Run(ctx, fx.request())
	if fx.calls.count("QmClone") != 1 { t.Fatal("no spare clone allowed") }
}
```
- [ ] **Step 2: 运行** → FAIL（`undefined: verdict.BuildFailed`、`undefined: NewStore`）。
- [ ] **Step 3: 实现**：verdict 补 5 个类；`Code(v)` 走 `CodeForClass`；`isInfraClass` 加 `build_infra_failed`；redact 先具体后宽泛并**保留 64-hex**，在归档写入、事件 data（store journal）、mirror 出口统一调用；`ev()` 返回错误；**意图事件移到远端调用之前**（clone/stop/start/destroy/iso_delete/spare/supervisor/reconcile/reap）；`doTeardown` 顺序 shutdown→destroy→证明→ISO，两段互不跳过；`runMarker` 签名 purpose 含 `<id>:<vmid>:<ts>`，所有验证点传 vmid；`supervisor`/`reconcile` 改用 HMAC 校验；v1 spare 路径在 v3 强制关闭（`WarmSpare=0`，`provisionSpareAfterRun` 不进入 server 路径）；`FileReadAll` 文件级 64MiB、run 级 512MiB（runner 包装层）；`products.go` 拆成 `pipeline.StoreProducts(root, p, srcDir)`，`readGuestLog` 随 runner 迁走、测试同步。
- [ ] **Step 4: 覆盖清单**：`TestArchiveWrittenRedacted`（落盘无 token）；`/events` 与 mirror 数据源来自 journal；快照内 `ci.json` 不执行（runner 只读 `<stateDir>/configs/<config_sha>/ci.json`）；无 `.git` 时 `source_digest` 稳定。
- [ ] **Step 5: 提交** `git add internal cmd skill && git commit -m "feat: journal, redact at write, runner extraction and destructive gates"`

---

## Task 7: 队列、worker、VMID、合并、reconcile、reaper、重试预算

**Files:** `internal/worker/{worker.go,queue.go,vmid.go,coalesce.go,reconcile.go,reap.go,worker_test.go}`

**Interfaces:**
```go
type Config struct{ Cluster, InstanceID string; Interval, ReconcileInterval, RunDeadline, StopGrace time.Duration }
type Deps struct{ Store *store.Store; Source *source.Store; Runner *runner.Runner; Transport pvetransport.Transport
	Key *secrets.Key; Cfg *config.Config; Now func() time.Time; Sleep func(ctx context.Context, d time.Duration) error
	Hooks Hooks }
type Hooks struct{ AfterCandidate func(runID string) }
type Outcome struct{ RunID, State string; Verdict []byte }
type Report struct{ Aborted, Reaped, OrphanISOs []string }
type Action struct{ VMID int; Kind, Reason string }
type SubmitParams struct{ Project, Actor, TarSHA, ConfigSHA, PreKey, FlagsJSON, IdempotencyKey, RequestHash string; Priority int }
func New(d Deps, cfg Config) *Worker
func (w *Worker) Submit(ctx, p SubmitParams) (*store.Run, bool, error)
func (w *Worker) Run(ctx) error
func (w *Worker) RunOnce(ctx) (Outcome, error) // 正常终态 (Outcome,nil)；内部错误返回 error
func (w *Worker) Reconcile(ctx) (Report, error)
func (w *Worker) Reap(ctx, dryRun bool) ([]Action, error)
```
- [ ] **Step 1: 失败测试**
```go
func TestVMIDReleaseOnCloneFailure(t *testing.T) {
	fx := newWorkerFx(t); fx.Transport.CloneErr = errors.New("boom")
	if _, err := fx.w.RunOnce(ctx); err == nil { t.Fatal("must fail") }
	v1 := fx.lastVMID()
	fx.Transport.CloneErr = nil; fx.enqueuePassingRun()
	if _, err := fx.w.RunOnce(ctx); err != nil { t.Fatal(err) }
	if v2 := fx.lastVMID(); v2 != v1 { t.Fatalf("vmid not reused: %d vs %d", v2, v1) }
}
func TestRestartAbortsWithoutDuplicateVM(t *testing.T) {
	fx := newWorkerFx(t); fx.seedRun("r1", "queued", "")
	fx.seedLease("dead-instance", 1)
	if _, err := fx.w.RunOnce(ctx); err != nil { t.Fatal(err) }
	if fx.Transport.CloneCalls != 0 || fx.Store.StateOf("r1") != "done" || fx.Store.VerdictOf("r1") != "aborted" { t.Fatal("stale run") }
}
func TestCoalesceKeyAndAttach(t *testing.T) {
	fx := newWorkerFx(t)
	a, _ := fx.submit("t1", "pk", "{}", "k1"); b, _ := fx.submit("t2", "pk", "{}", "k2")
	if b.AttachedTo != a.ID { t.Fatalf("attach: %q", b.AttachedTo) }
	f, _ := fx.submit("t3", "pk", `{"force":true}`, "k3")
	if f.AttachedTo != "" { t.Fatal("flags must split") }
	c, _ := fx.submit("t4", "pk2", "{}", "k4")
	if c.AttachedTo != "" { t.Fatal("pre_key must split") }
}
func TestRetryBudgetOnlyForBuildInfra(t *testing.T) {
	fx := newWorkerFx(t); fx.Transport.BuildErr = buildbackend.ErrBuildInfra
	fx.runToTerminal()
	if fx.Store.AttemptsOf(fx.runID()) != 3 { t.Fatalf("attempts: %d", fx.Store.AttemptsOf(fx.runID())) }
	fx2 := newWorkerFx(t); fx2.Transport.BuildErr = buildbackend.ErrBuildFailed
	fx2.runToTerminal()
	if fx2.Store.AttemptsOf(fx2.runID()) != 1 { t.Fatal("build_failed must not retry") }
}
func TestReapOnlyHmacMarked(t *testing.T) {
	fx := newWorkerFx(t); key := fx.key
	fx.addVM(950, key.MarkRun("r1", 950, time.Now()))   // 有效
	fx.addVM(951, "run=r1:951:1 tok=deadbeef ts=1")    // 坏 HMAC
	acts, err := fx.w.Reap(ctx, true)
	if err != nil || len(acts) != 1 || acts[0].VMID != 950 { t.Fatalf("%+v %v", acts, err) }
	if fx.Transport.DestroyCalls != 0 { t.Fatal("dry-run must not destroy") }
}
```
- [ ] **Step 2: 运行** → FAIL（`undefined: New`）。
- [ ] **Step 3: 实现**：`Submit` 做 schema + 快照归属 + 幂等 + `ActiveRunByKey` 合并；`NextQueued` → `ClaimLease` → `RecordAttempt`；`runner.Request` 用 `source.Path` + `Unpack` 到 `<stateDir>/work/<runID>`；配置从 `<stateDir>/configs/<config_sha>/ci.json`；leader 终态把 verdict 复制给 followers（`state='done'`）；`Run` 循环 + `Reconcile`（60s）+ `Reap`（三级证据 + HMAC/vmid）；`build_infra_failed` 重试 ≤2（`Sleep` 注入，复用 VMID）；`AfterCandidate` 钩子仅测试用。
- [ ] **Step 4: 覆盖清单**：aging（`Now` +1h → priority +1）；`AfterCandidate` 后模拟崩溃 → 重启 `aborted` 且不再 clone；`Reconcile` 三类；不同 `content_sha` 串行。
- [ ] **Step 5: 提交** `git add internal/worker && git commit -m "feat: add worker, coalescing, reconcile and reaper"`

---

## Task 8: HTTP API、客户端 CLI 与 worker 接线

**Files:** `internal/server/{server.go,handlers_runs.go,handlers_source.go,handlers_admin.go,middleware.go,server_test.go}`、`internal/client/{client.go,client_test.go}`、`cmd/pve-ci/{client_cmd.go,main.go,server_cmd.go}`

**路由与状态码**
| 方法/路径 | 成功 | 错误 |
|---|---|---|
| POST `/v1/login` `/v1/logout` | 200/204 | 401/423/429 |
| POST `/v1/source-snapshots` | 201 | 400/401/413 |
| POST `/v1/runs` | 200/202 | 400/401/403/409/422/503 |
| GET `/v1/runs` `/v1/runs/{id}` `/events` `/logs/{step}` `/artifacts/{n}` | 200 | 401/403/404/410 |
| POST `/v1/runs/{id}/cancel` | 200 | 401/403/404/409 |
| GET `/v1/runs/{id}/wait` | 200 | 401/403/404/408 |
| POST/GET `/v1/projects`、`/v1/projects/{id}/members`、`/ci-configs`、`DELETE /v1/projects/{id}` | 200/201 | 400/401/403/404/422 |
| `/v1/admin/clusters`、`/v1/admin/tokens`、`/v1/admin/reap`、`/v1/capacity`、`/v1/audit` | 200 | 401/403/404/422 |

**Interfaces（客户端）**：`login`、`project create|delete`、`cluster add`、`config publish`、`snapshot upload`、`run submit|wait|logs|artifacts|cancel`、`token create|revoke|list`、`user add`；旗标 `--server`、`--cacert`、`--force`、`--config-sha`；口令从 stdin/终端读。
- [ ] **Step 1: 失败测试**
```go
func TestSubmitContract(t *testing.T) {
	s := newServerFx(t); tok, csrf := s.login()
	if s.doWithCSRF("POST", "/v1/runs", tok, csrf, "", `{}`).Code != 422 { t.Fatal("idempotency key required") }
	body := s.submitBody("force", false)
	r1 := s.doWithCSRF("POST", "/v1/runs", tok, csrf, "idem-1", body)
	r2 := s.doWithCSRF("POST", "/v1/runs", tok, csrf, "idem-1", body)
	if r1.Code != 200 || r1.RunID() != r2.RunID() { t.Fatal("replay") }
	if s.doWithCSRF("POST", "/v1/runs", tok, csrf, "idem-1", s.submitBody("force", true)).Code != 409 { t.Fatal("body change") }
	if s.uploadOversize(tok).Code != 413 { t.Fatal("413") }
}
func TestCSRFCookieOnlyAndDualCredential(t *testing.T) {
	s := newServerFx(t); tok, csrf := s.login()
	if s.do("POST", "/v1/runs", tok, "", "k", s.submitBody("force", false)).Code != 403 { t.Fatal("csrf required") }
	pat := s.patFor("p1", "runner")
	if s.do("POST", "/v1/runs", pat, "", "k2", s.submitBody("force", false)).Code != 200 { t.Fatal("pat exempt") }
	if s.doWithBoth(tok, pat, "POST", "/v1/runs", "k3", s.submitBody("force", false)).Code != 400 { t.Fatal("dual 400") }
	_ = csrf
}
func TestProjectScopedReadsAuditGateAndSecondInstance(t *testing.T) {
	s := newServerFx(t); a := s.project("a"); b := s.project("b"); runnerB := s.patFor(b, "runner")
	if s.do("GET", "/v1/runs/"+s.runOf(a), runnerB, "", "", "").Code != 403 { t.Fatal("cross project") }
	if s.do("GET", "/v1/audit", runnerB, "", "", "").Code != 403 { t.Fatal("audit gate") }
	if s.do("GET", "/v1/audit", s.adminPAT(), "", "", "").Code != 200 { t.Fatal("admin") }
	if err := s.startSecondInstance(); !errors.Is(err, lock.ErrHeld) { t.Fatalf("single writer: %v", err) }
}
func TestArtifactsHeaderAndRedaction(t *testing.T) {
	s := newServerFx(t); r := s.completedRunWithArchive("PVEAPIToken=root@pam!t=s3cr3t")
	resp := s.do("GET", "/v1/runs/"+r+"/artifacts/1", s.adminPAT(), "", "", "")
	if resp.Header.Get("X-Archive-SHA256") != s.archiveSHA() { t.Fatal("raw sha") }
	if strings.Contains(resp.Body, "s3cr3t") { t.Fatal("leak") }
}
```
- [ ] **Step 2: 运行** → FAIL（`undefined: New`）。
- [ ] **Step 3: 实现**：中间件顺序 限流→认证（双凭据 400）→项目角色（`store.ProjectRole`）→CSRF（仅 cookie 写）→handler；401/403 与写操作写审计；`/events`、`/logs`、归档出口统一 redact；`server_cmd` 用 `lock.Acquire`（现有签名）作唯一持锁者，再启 `worker.Run`，SIGTERM 先 cancel 再等 `StopGrace`；`Addr` 非环回（按解析 IP）且无 TLS → 拒启。
- [ ] **Step 4: 覆盖清单**：`--force`/`--config-sha` 映射；`/wait` 408；`logout` 后旧 cookie 401；`DELETE /v1/projects/{id}` 仅 org admin。
- [ ] **Step 5: 提交** `git add internal/server internal/client cmd && git commit -m "feat: add http api, client cli and worker wiring"`

---

## Task 9: 日志轮转与归档 GC

**Files:** `internal/logging/{rotate.go,rotate_test.go}`、`internal/archive/{gc.go,gc_test.go}`

**Interfaces:** `func Open(path string, maxBytes int64, maxFiles, maxAgeDays int, now func() time.Time) (*Writer, error)`；`func Collect(dir string, retain time.Duration, now time.Time, referenced map[string]bool, diskFree func() (int64, error), minFree int64) ([]string, error)`（`referenced` 的键是归档目录名）。
- [ ] **Step 1: 失败测试**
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
	if len(gone2) == 0 { t.Fatal("watermark must reclaim successful archives") }
}
```
- [ ] **Step 2: 运行** → FAIL（`undefined: Open`）。
- [ ] **Step 3: 实现**：按天压缩、`maxFiles`/`maxAgeDays` 删除；GC 保留期 + 水位，失败现场与被引用产物不删。
- [ ] **Step 4: 提交** `git add internal/logging internal/archive && git commit -m "feat: add rotation and archive gc"`

---

## Task 10: 内嵌只读 UI

**Files:** `web/{index.html,static/app.css,embed.go}`、`internal/server/{ui.go,ui_test.go}`

- [ ] **Step 1: 失败测试**
```go
func TestUIRequiresSessionAndShowsRuns(t *testing.T) {
	s := newServerFx(t); id := s.seedRun("20261216T010203-demo-abcd", "done", "passed")
	if s.do("GET", "/", "", "", "", "").Code != 302 { t.Fatal("anon redirect") }
	if s.do("GET", "/static/app.css", "", "", "", "").Code != 302 { t.Fatal("css redirect") }
	body := s.uiBody(s.loginCookie())
	if !strings.Contains(body, id) || !strings.Contains(body, "passed") { t.Fatalf("missing %s", id) }
}
```
- [ ] **Step 2-3: 实现**（`//go:embed`；日志尾部/事件/容量取 Task 8 接口，统一 redact 出口）。
- [ ] **Step 4: 提交** `git add web internal/server && git commit -m "feat: add embedded ui"`

---

## Task 11: 配置示例、LXC 部署、备份与升级

**Files:** `deploy/lxc/{pve-ci.service,pve-ci-backup.service,pve-ci-backup.timer,config.example.json,install.md,backup.sh,tls.sh}`；Modify `internal/config/{config.go,config_test.go}`、`internal/secrets/{secrets.go,secrets_test.go}`、`cmd/pve-ci/main.go`、`.gitignore`

- [ ] **Step 1: 失败测试**
```go
func TestConfigExampleAndUnknownFields(t *testing.T) {
	p := filepath.Join("..", "..", "deploy", "lxc", "config.example.json")
	if _, err := config.Load(p); err != nil { t.Fatal(err) }
	if _, err := config.Load("../../../testdata/v1-default.json"); err != nil { t.Fatalf("v1 config must stay loadable: %v", err) }
	base := readJSON(t, p); base["bogus"] = 1
	bad := writeTemp(t, base)
	if _, err := config.Load(bad); err == nil { t.Fatal("unknown field") }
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
- [ ] **Step 2: 运行** → FAIL（example/`testdata/v1-default.json` 不存在、无 `Fingerprint`）。
- [ ] **Step 3: 实现**
  新增字段全部**可选**（有默认值），server 模式启动时校验必需项；`StateDir` 不进 config（唯一来源 `--state-dir` > `PVE_CI_STATE_DIR`，main 早期 `os.Setenv`）。
  unit：`User=pve-ci`、`StateDirectory=pve-ci`、`StateDirectoryMode=0700`、`Environment=PVE_CI_STATE_DIR=/var/lib/pve-ci`、`Restart=on-failure`、`RestartSec=10`、`TimeoutStopSec=600`、`NoNewPrivileges=yes`、`ProtectSystem=strict`、`ProtectHome=yes`、`PrivateTmp=yes`、`ReadWritePaths=/var/lib/pve-ci`。
  备份：`sqlite3 .backup` + rsync（DB/归档/HMAC key/PVE key/known_hosts/TLS），0700/0600，`OnFailure=` 放 `pve-ci-backup.service`，timer 只留 `Persistent=true`，落点独立于状态卷，能加密就 age。
  `secrets.LoadOrCreate` 用临时文件 + `os.Link` 原子落地（败者读不到半截文件），校验 0600/属主；`Key.Fingerprint()` 新增；三个调用点迁到 `<stateDir>/reap-hmac.key`。
  `server migrate` 显式执行；启动只校验 `schema_version`。`deploy/scheduler/*`、`deploy/launchd/*` 标注 v1/macOS-only。
- [ ] **Step 4: 覆盖清单**：`migrate` 两次幂等；恢复后 `PRAGMA integrity_check` 与 fingerprint；备份权限；属主不符拒绝。
- [ ] **Step 5: 提交** `git add deploy/lxc internal cmd .gitignore && git commit -m "feat: add config, lxc units, backup and migrate"`

---

## Task 12: hello-win 全链路验收

**Files:** `deploy/lxc/acceptance-phase1.md`、`scripts/acceptance/gen-log.sh`、`scripts/acceptance/variants/{min-build.json,other-exe.json,slow-build.json}`、`scripts/acceptance/run-phase1.sh`

- [ ] **Step 1**：CLI 建 project `hello-win`、注册集群、`config publish examples/hello-win/ci.json`（记 `config_sha`）；起 server（内网 + TLS）。`run-phase1.sh` 按序执行全部用例，失败即停并保留日志。
- [ ] **Step 2 正向**：`run submit --force --config-sha <sha>`，断言 `state=done`、`verdict=passed`、`cleanup.destroyed/isoDeleted=true`、events 含 `clone_started`、`artifacts/1` 的 `X-Archive-SHA256` == 本地 shasum、body 已脱敏。
- [ ] **Step 3 负向（变体经 `config publish scripts/acceptance/variants/*.json` 得到新 `config_sha`）**
```text
测试失败      min-build.json (-min-build 99999)      -> failed/test_failed/10
构建守卫失败  other-exe.json                         -> failed/build_failed/10，无 clone_started
构建机不可达  variant 错端口 + 变体 config           -> build_infra_failed/20，重试 2 次后终态
Journal 写失败 PVE_CI_FAULT_ALLOW=1 PVE_CI_FAULT=journal_fail -> internal/50，无 clone/destroy
快照 ../      构造 tar                               -> 400 path_escape（无 run）
快照 >256MiB  构造 tar                               -> 413
跨项目        第二项目临时创建（project create/delete 已实现）-> 403 + 审计行，测后删除
取消他人 run  runner token                           -> 403
无 CSRF/双凭据 cookie 直连 / cookie+Bearer            -> 403 / 400（共用一个 archive fixture）
VM 出站       guest 访问外网                          -> 网关拒绝
candidate 崩  PVE_CI_FAULT_ALLOW=1 PVE_CI_FAULT=after_candidate -> aborted，无第二台 VM
worker kill   杀 server 进程后重启                    -> 不重派，到期回收
同内容并发    两 agent 同 tar_sha+pre_key             -> 1 leader + 1 attached
不同内容并发  两个 tar_sha                            -> 串行两个 run
```
- [ ] **Step 4**：`gen-log.sh` 经真实 server 日志路径产生 >50MiB 流量，验证轮转/压缩/保留；写事务中备份→删状态→恢复→`integrity_check`→历史可读→fingerprint 一致；演练升级与回滚；复核构建机防火墙残余风险。
- [ ] **Step 5: 提交** `git add deploy/lxc/acceptance-phase1.md scripts/acceptance && git commit -m "test: record phase-1 acceptance"`

---

## Task 13: 通用化与开源收口

**Files:** `SECURITY.md`、`CONTRIBUTING.md`、`examples/README.md`、`.github/workflows/ci.yml`、`scripts/{audit-generic.sh,audit-allowlist.txt}`、`.gitignore`、`CHANGELOG.md`

- [ ] **Step 1**：审计脚本扫描 `internal/`、`cmd/` 的 `.go` 文件（**包含 `_test.go`**），allowlist 逐文件：`cmd/pve-ci/run_cmd_test.go`（护栏字面量）、脱敏样本正则文件、`internal/testutil/`；扫描项含内网网段、绝对 home、用户名、公司名、项目名、`/mnt/pve-data`、`pve-manager/9.3`。
- [ ] **Step 2**：运行，预期非 0，列出夹具（`internal/ciproj/ciproj_test.go`、`internal/paths/paths_test.go` 等）。
- [ ] **Step 3**：夹具改占位值；`MirrorRoot`/`MinPVEVersion` 已在 Task 5 进配置，确认核心无残留；SECURITY 写构建机防火墙例外（显式）、wrapper 与 env_keep 依赖、`local` 后端二期、项目代码在共享 lan 机执行的残余风险、审计哈希链未做；CI 跑 `gofmt -l`、`go vet`、`go test`、audit、`gitleaks`（固定版本）。
- [ ] **Step 4**：Linux 与 macOS 各跑 `go test ./...`、`make build`、`dist/pve-ci --version`。
- [ ] **Step 5: 提交** `git add -A && git commit -m "chore: release gate and security notes"`