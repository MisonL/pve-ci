# pve-ci v3 一期实施计划（LXC 单机 · v3.6）

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 在 PVE 的 LXC 里跑 `pve-ci server` 单进程，用 SQLite + 本地目录提供 API/UI/内嵌 worker，只接 `examples/hello-win`，构建经 Windows CI 实例，跑通"提交 → 构建 → 克隆 VM → 测试 → verdict → 销毁 → 归档"并留下可核对证据。

**Architecture:** `server`（API/UI/本地账号）、`store`（SQLite）、`runner`（包装 v1 pipeline）、`worker`（进程内领取 run、VMID、合并、reconcile、reaper）、`buildbackend`（一期只做 `windows-ci`）、宿主访问经 root 侧白名单 `pve-ci-host`。

**Tech Stack:** Go 1.27；`net/http`；`modernc.org/sqlite`；现有 `internal/pipeline`、`internal/pvetransport`、`internal/staging`、`internal/guestassets`；SQLite WAL；systemd。

**Spec:** `docs/superpowers/specs/2026-12-15-pve-ci-v3-architecture-design.md`（§25 为一期硬契约，§25.8 为本期范围外；状态/事件/失败分类命名以附录 A 为准，表名与约束以附录 B 为准）。

## Global Constraints

- 模块 `github.com/MisonL/pve-ci`；Apache-2.0；无 CGO。
- 一期：一个项目（`examples/hello-win`）、一个集群、`maxParallel=1`；同 `pre_key+flags` 合并/attach，不同内容排队。
- **一期不做**（spec §25.8）：进程内/HA 调度器、`local` 构建后端、PVE API token/transport、池/ACL、多集群、Postgres/对象存储/远程 worker、模板自动创建、预热 spare。
- 部署：unprivileged LXC（管理口 `192.0.2.10`/`vmbr0`），测试 VM 走 NAT `vmbr-ci`/`198.51.100.0/24`（网关 CT `192.0.2.11`/`198.51.100.1`）。LXC 与网关 CT 的 VMID 必须在 900–999 之外。
- 宿主访问协议（spec §16.2）：客户端**只发裸动词** `^[a-z0-9-]+$`；`authorized_keys` 是 `command="sudo /usr/local/sbin/pve-ci-host",restrict,from="<LXC 地址>"`；sudoers 一个 drop-in 两行：`Defaults:pve-ci env_keep += "SSH_ORIGINAL_COMMAND"` 与 `pve-ci ALL=(root) NOPASSWD: /usr/local/sbin/pve-ci-host`。**env_keep 缺失则 wrapper 拿不到动词。** wrapper 是唯一宿主出口，transport 不允许任何内联远端命令，也不接受调用方传镜像根/校验基准。
- 构建机：`lan`（默认）/`nat`，防火墙默认关闭（用户拍板，显式例外，残余风险入 SECURITY）；专用**非管理员**账户，key 放 `%USERPROFILE%\.ssh\authorized_keys`；`C:\ci\runs\<runId>`、串行、20 分钟超时、无 PVE 凭据。
- 状态命名用 spec 附录 A（`submitted/validating/queued/.../done`；终态 `passed/failed/no_change/cancelled/aborted/lost`）；**没有 `attached` 状态**，follower 保持 `queued` 并用 `attached_to` 指向 leader。
- 表名用附录 B：`vm_allocation`、`lease`、`event`、`idempotency_key`。
- 事件单一事实源：`internal/journal.Journal`；v3 用 store 事件，v1 CLI 用 ledger 适配器。**Journal 写失败不得执行破坏性操作**（clone/destroy/ISO 删除/spare/supervisor/reap）。
- 所有 destroy 前（teardown/supervisor/reconcile/reap）复核 HMAC 标记且标记绑定 vmid（`run=<id>:<vmid>:<ts>`）。
- 快照：上传即校验 + 解包再校验（同一规则集，含 Windows 安全名）；`tar_sha`（寻址）与 `content_sha`（身份）分开；`(project, tar_sha)` 唯一；快照内 `ci.json` 永不执行。
- 标识符先过 `internal/schema` 再拼路径/SSH 参数。
- 失败分类与退出码：`test_failed`/`build_failed`→10，`infra_failed`/`build_infra_failed`→20，`queue_refused`→22，`config_invalid`→30，`internal`→50；`cliexit.CodeForClass(string)` 表驱动。仅 `build_infra_failed` 可重试（≤2 次，30s/2m）。
- 核心（`internal/`、`cmd/`）不出现内网 IP、绝对 home、用户名、公司名、项目名；白名单：`C:\ci\`、`testdata/`、`examples/`、`docs/`、模块路径 `github.com/MisonL/pve-ci`。
- 每任务先写失败测试、跑一次看它红（真实断言，不得用注释体），再实现；`go test ./...` 全绿才算完成。禁止改断言/跳步/改账本换绿。

## Review Focus

1. 畸形快照（`..`、`/` 与 `\`、绝对路径、symlink、Windows 保留名/末尾点、重复路径、炸弹、跨项目引用）→ Task 3。
2. 写不进去（SQLite/journal 失败）→ Task 1/6/7 断言不 clone/destroy/删 ISO。
3. 关键点死掉（candidate 后崩溃、kill -9、重启）→ Task 7。
4. 产物不可信（残缺/哈希不符/编译失败被当 infra）→ Task 4/6。
5. 越权（他人 run/日志/取消/成员/PAT 残留/双凭据）→ Task 2/8。

---

## Task 0: 前置（LXC / 网络 / wrapper / 构建机 / 割接）

**Files:** `deploy/pve-host/pve-ci-host`、`deploy/pve-host/sudoers.pve-ci`、`deploy/pve-host/authorized_keys.example`、`deploy/lxc/README.md`

**Interfaces:** wrapper 的动词表与校验规则就是 spec §16.2；本任务产出可复跑的负向自检脚本 `deploy/pve-host/selftest.sh`。

- [ ] **Step 1: 盘点**：PVE 必须 `pve-manager/9.3.x`；记录 900–999 存量、模板 899 保护位、thin 水位、ISO 存储、镜像挂载点、登记模板 VMID（写进 wrapper 常量）、不可逆动作与回滚；LXC/CT VMID 取 900–999 之外。

- [ ] **Step 2: 网络**：LXC 2C/2G/30G + 路由 `198.51.100.0/24 via 192.0.2.11`；`vmbr-ci` 无上行；网关 CT 双网卡，dnsmasq 只 bind 测试口，`ip_forward` + nftables 默认拒绝。验证：DHCP 可用、网关可达、出站被拒。

- [ ] **Step 3: wrapper、sudoers、authorized_keys**
  `deploy/pve-host/pve-ci-host`（root:root 0755）：`SSH_ORIGINAL_COMMAND` 必须精确匹配 `^[a-z0-9-]+$` 且在动词表内（多词/引号/分号/换行拒绝）；参数按行从 stdin 读，不做 shell 求值；校验 `..`、绝对路径、VMID 段（写动词 900–999；只读动词 900–999 ∪ 模板常量）、volid 前缀 `<iso-storage>:iso/ci-*.iso`、镜像根常量、`sha256`/`iso-delete` 的 `realpath`+`lstat`、`iso-put` 大小上限、`exposure-probe` 的 CI 网段常量。
  `deploy/pve-host/sudoers.pve-ci` 两行（见 Global Constraints）；`authorized_keys.example` 给 `command="sudo /usr/local/sbin/pve-ci-host",restrict,from="192.0.2.10"`。
  控制器侧专用 ed25519 key + 预置 `known_hosts`（0600）。

- [ ] **Step 4: 真实往返自检**（`deploy/pve-host/selftest.sh`，只读 + 一次一次性 VM）
  `ssh pve-ci@<host> qm-list` 成功；wrapper 日志里能看到 `SSH_ORIGINAL_COMMAND=qm-list`（证明 env_keep 生效）。负向：`qm-clone ../x`、`qm-set 899`、`qm-destroy 899`、`qm-config 899` 允许而 `qm-destroy 899` 拒绝、`iso-delete 100:iso/x`、`sha256 /etc/shadow`、`exposure-probe 8.8.8.8`、`scp`/`sftp` 连接被 `restrict` 拒绝，全部按预期失败。再在 900–999 用一次性 VM 做 clone/start/stop/destroy 跑一遍。

- [ ] **Step 5: Windows CI**：`lan` 模式（`windows-build-host` `192.0.2.19:8165`）或 `nat`；防火墙默认关闭；专用非管理员账户 + `%USERPROFILE%\.ssh\authorized_keys`（收紧 ACL）；固定 host key；Go + Git Bash。验证交叉编译 `examples/hello-win` → PE32+ console → 三条 `buildGuards` 全过。实例未就绪则 Task 12 暂缓。

- [ ] **Step 6: 割接**：停 v1 launchd/cron/supervisor；v3 状态目录 `/var/lib/pve-ci`；独立 HMAC key（`<stateDir>/reap-hmac.key`）；确认 900–999 无 v1 遗留 VM；记录 v1/v3 key fingerprint 不同。

- [ ] **Step 7: 提交** `git add deploy && git commit -m "feat: add pve host wrapper and prerequisites"`

---

## Task 1: SQLite 状态库

**Files:** `internal/store/{store.go,schema.sql,store_test.go,store_export_test.go}`、`internal/testutil/testutil.go`、`go.mod`

**Interfaces:**
```go
func Open(path string, opts Options) (*Store, error)       // ErrReadyOnly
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
func (s *Store) SealRun(ctx, id, preKey, fullKey, envFingerprint string) error         // 构建后补身份
func (s *Store) AttachRun(ctx, followerID, leaderID string) error
func (s *Store) GetRun(ctx, id string) (*Run, error)                                   // ErrNotFound
func (s *Store) TransitionRun(ctx, id, from, to string, epoch int) (*Run, error)       // ErrStateConflict
func (s *Store) SetVerdict(ctx, id string, raw []byte) error
func (s *Store) NextQueued(ctx, cluster string, now time.Time) (*Run, error)           // ErrNoSlot；过滤 attached_to IS NULL
func (s *Store) AppendEvent(ctx, ev Event) (int64, error)                              // ErrDuplicateEvent，seq 事务内分配
func (s *Store) Events(ctx, runID string, afterSeq int64) ([]Event, error)
type Lease struct{ Kind, Resource, InstanceID string; Epoch int; ExpiresAt time.Time }
func (s *Store) ClaimLease(ctx, kind, resource, instanceID string, ttl time.Duration, now time.Time) (*Lease, error) // ErrLeaseBusy
func (s *Store) RenewLease(ctx, kind, resource, instanceID string, ttl time.Duration, now time.Time) error
func (s *Store) LeaseOf(ctx, kind, resource string) (*Lease, error)                    // ErrNotFound
func (s *Store) ReleaseLease(ctx, kind, resource, instanceID string) error
func (s *Store) AllocateVMID(ctx, cluster, runID string, from, to int) (int, error)    // ErrNoVMID
func (s *Store) ReleaseVMID(ctx, cluster string, vmid int, runID string) error
func (s *Store) PutSnapshot(ctx, p SnapshotRow) error
func (s *Store) GetSnapshot(ctx, project, tarSHA string) (*SnapshotRow, error)
type SnapshotRow struct{ Project, TarSHA, ContentSHA, Actor string; Size int64; CreatedAt time.Time }
func (s *Store) PutCIConfig(ctx, project, sha, schemaVersion string, raw []byte) error
func (s *Store) GetCIConfig(ctx, project, sha string) (*CIConfigRow, error)
type CIConfigRow struct{ Project, SHA, SchemaVersion string; Raw []byte; CreatedAt time.Time }
func (s *Store) ProjectRole(ctx, userID, projectID string) (string, error)             // ErrNotMember
func (s *Store) PruneIdempotency(ctx, before time.Time) (int, error)
```
表：`schema_version`、`runs(attached_to TEXT NOT NULL DEFAULT '')`、`event`（`UNIQUE(run_id,epoch,seq)`）、`lease`（部分唯一 `WHERE active=1`）、`vm_allocation`（部分唯一 `WHERE state<>'released'`）、`idempotency_key`（`UNIQUE(actor,project_id,key)` + `expires_at`）、`users`、`sessions`、`tokens`、`projects`、`project_members`、`clusters`、`ci_configs`（`UNIQUE(project,sha)`，含 `schema_version`）、`source_snapshots`（`UNIQUE(project,tar_sha)`）、`audit_log(id,at,actor,action,target,result,detail_json)` + `BEFORE UPDATE/DELETE … RAISE(ABORT)`。不建 `schedule_fire`（调度器二期）。

- [ ] **Step 1: 失败测试（真实断言）**
```go
// internal/testutil/testutil.go
package testutil
func Hex64(seed string) string { sum := sha256.Sum256([]byte(seed)); return hex.EncodeToString(sum[:]) }

// internal/store/store_test.go
func TestCreateRunIdempotencyTTLAndVMIDReuse(t *testing.T) {
	s := openTemp(t); ctx := context.Background(); now := time.Unix(1781000000, 0)
	p := CreateRunParams{ID: "20261216T010203-demo-abcd", Project: "demo", Actor: "a", Cluster: "c1",
		PreKey: "pk", TarSHA: testutil.Hex64("t"), ContentSHA: testutil.Hex64("c"), ConfigSHA: testutil.Hex64("g"),
		FlagsJSON: "{}", IdempotencyKey: "k1", RequestHash: "rh1", Priority: 1, Deadline: now.Add(time.Hour)}
	r, created, err := s.CreateRun(ctx, p)
	if err != nil || !created { t.Fatalf("%v %v", created, err) }
	again, created2, err := s.CreateRun(ctx, p)
	if err != nil || created2 || again.ID != r.ID { t.Fatalf("replay must return same run: %v %v", created2, err) }
	p.RequestHash = "rh2"
	if _, _, err := s.CreateRun(ctx, p); !errors.Is(err, ErrIdempotencyConflict) { t.Fatalf("diff body: %v", err) }
	if n, err := s.PruneIdempotency(ctx, now.Add(25*time.Hour)); err != nil || n != 1 { t.Fatalf("prune: %d %v", n, err) }
	if _, created3, err := s.CreateRun(ctx, p); err != nil || !created3 { t.Fatalf("reuse after ttl: %v %v", created3, err) }
	v, err := s.AllocateVMID(ctx, "c1", r.ID, 900, 999); if err != nil { t.Fatal(err) }
	if err := s.ReleaseVMID(ctx, "c1", v, r.ID); err != nil { t.Fatal(err) }
	if v2, err := s.AllocateVMID(ctx, "c1", r.ID, 900, 999); err != nil || v2 != v { t.Fatalf("reuse: %d %v", v2, err) }
}
func TestAuditRowsAreImmutableAndLeasesFence(t *testing.T) {
	s := openTemp(t); ctx := context.Background(); now := time.Unix(1781000000, 0)
	if err := s.RawExecForTest(`INSERT INTO audit_log(at,actor,action,target,result) VALUES(1,'a','x','y','ok')`); err != nil { t.Fatal(err) }
	if err := s.RawExecForTest(`UPDATE audit_log SET result='bad'`); err == nil { t.Fatal("update must abort") }
	if err := s.RawExecForTest(`DELETE FROM audit_log`); err == nil { t.Fatal("delete must abort") }
	if _, err := s.ClaimLease(ctx, "worker", "c1", "inst1", time.Minute, now); err != nil { t.Fatal(err) }
	if _, err := s.ClaimLease(ctx, "worker", "c1", "inst2", time.Minute, now); !errors.Is(err, ErrLeaseBusy) { t.Fatalf("fence: %v", err) }
	l, err := s.ClaimLease(ctx, "worker", "c1", "inst2", time.Minute, now.Add(2*time.Minute))
	if err != nil || l.Epoch != 2 { t.Fatalf("takeover epoch: %+v %v", l, err) }
}
```
- [ ] **Step 2: 运行**：`go test ./internal/store -run 'TestCreateRun|TestAuditRows' -v` → FAIL（`undefined: Open`）。
- [ ] **Step 3: 实现**：DSN 设 `_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)`；库文件 0600；`AttachedTo` 在 `NextQueued` 过滤；`EffectivePriority = priority + int(now.Sub(created)/Hour)`（封顶 +10）；`TransitionRun` 用 `UPDATE ... WHERE id=? AND state=? AND epoch=?`。
- [ ] **Step 4: 覆盖清单（每条一个子测试，真实夹具）**：只读目录 `Open` 后 `CreateRun` 返回错误；两个 `*Store` 并发 `AppendEvent` 均成功且 seq 不重；`GetSnapshot` 跨项目 `ErrNotFound`；`AttachRun` 后 `NextQueued` 不再返回 follower；`SealRun` 写入 `full_key/env_fingerprint`。
- [ ] **Step 5: 提交** `git add internal/store internal/testutil go.mod go.sum && git commit -m "feat: add sqlite store"`

---

## Task 2: 标识符 schema、账号、角色、会话、令牌与审计

**Files:** `internal/schema/{schema.go,schema_test.go}`、`internal/auth/{auth.go,roles.go,auth_test.go,roles_test.go}`、Modify `internal/store/store.go`

**Interfaces:**
```go
// internal/schema
var Hex64RE, ProjectSlugRE, RunIDRE, ClusterIDRE *regexp.Regexp
func ValidHex64(s string) bool; func ValidProjectSlug(s string) bool
func ValidRunID(s string) bool;  func ValidClusterID(s string) bool

// internal/auth
type Subject struct{ ID, Name, OrgRole string }              // 不带项目上下文，按需查 store.ProjectRole
type Action string // read_run/read_logs/submit_run/cancel_own/cancel_other/publish_config/manage_members/manage_tokens/manage_clusters/read_audit/reap/destroy
func Allowed(orgRole string, a Action) bool
func ProjectAllowed(projectRole string, a Action) bool
func RoleRank(role string) int                                 // viewer<runner<maintainer<admin
func HashPassword(pw string) (string, error); func VerifyPassword(stored, pw string) error
func NewLocal(st *store.Store, now func() time.Time) *Authenticator
func (a *Authenticator) CreateUser(ctx, name, pw, orgRole string) (id string, err error)
func (a *Authenticator) DisableUser(ctx, id string) error
func (a *Authenticator) ChangePassword(ctx, id, pw string) error
func (a *Authenticator) Login(ctx, name, pw, ua, ip string) (token, csrf string, err error)
func (a *Authenticator) Authenticate(ctx, token, bearer string) (*Subject, error) // 双凭据→ErrAmbiguousCredentials
func (a *Authenticator) Logout(ctx, token string) error
func (a *Authenticator) CreateToken(ctx, issuer *Subject, projectID, role string, ttl time.Duration) (id, plain string, err error) // 越级 ErrForbidden
func (a *Authenticator) RevokeToken(ctx, id string) error
func (a *Authenticator) Audit(ctx, actor, action, target, result string, detail map[string]any) error
```
- [ ] **Step 1: 失败测试**
```go
func TestIdentifierSchema(t *testing.T) {
	cases := []struct{ s string; ok bool }{
		{"demo-app", true}, {"Demo", false}, {"a..b", false}, {"-lead", false}, {strings.Repeat("a", 65), false},
		{"20261216T010203-demo-abcd", true}, {"20261216T010203-demo-ABCD", false}, {"20261216T010203-demoapp-abcd", true},
	}
	for _, c := range cases {
		if got := schema.ValidProjectSlug(c.s) || schema.ValidRunID(c.s) || schema.ValidClusterID(c.s); got != c.ok {
			t.Fatalf("%q => %v", c.s, got)
		}
	}
	for _, bad := range []string{"abc", strings.Repeat("g", 64), strings.ToUpper(testutil.Hex64("x"))} {
		if schema.ValidHex64(bad) { t.Fatalf("%q must be invalid", bad) }
	}
}
func TestSessionRevocationPaths(t *testing.T) {
	a, clk := newAuth(t); ctx := context.Background()
	tok, csrf, err := a.Login(ctx, "admin", "pw", "ua", "192.0.2.5")
	if err != nil || csrf == "" { t.Fatalf("%v", err) }
	if _, err := a.Authenticate(ctx, tok, ""); err != nil { t.Fatal(err) }
	clk.Advance(3 * time.Hour)                                     // 空闲 2h 过期
	if _, err := a.Authenticate(ctx, tok, ""); !errors.Is(err, ErrUnauthenticated) { t.Fatal("idle expiry") }
	tok, _, _ = a.Login(ctx, "admin", "pw", "ua", "192.0.2.5")
	if err := a.Logout(ctx, tok); err != nil { t.Fatal(err) }
	if _, err := a.Authenticate(ctx, tok, ""); !errors.Is(err, ErrUnauthenticated) { t.Fatal("logout must revoke") }
	tok, _, _ = a.Login(ctx, "admin", "pw", "ua", "192.0.2.5")
	if err := a.ChangePassword(ctx, "u_admin", "newpw"); err != nil { t.Fatal(err) }
	if _, err := a.Authenticate(ctx, tok, ""); !errors.Is(err, ErrUnauthenticated) { t.Fatal("password change must revoke") }
}
func TestPATCeilingAndDualCredentials(t *testing.T) {
	a, _ := newAuth(t); ctx := context.Background()
	maint := &auth.Subject{ID: "u_m", Name: "m", OrgRole: "runner"}
	if _, _, err := a.CreateToken(ctx, maint, "p1", "admin", time.Hour); !errors.Is(err, ErrForbidden) { t.Fatal("ceiling") }
	if _, err := a.Authenticate(ctx, "sess", "pat"); !errors.Is(err, ErrAmbiguousCredentials) { t.Fatal("dual creds") }
	if auth.RoleRank("maintainer") >= auth.RoleRank("admin") || auth.RoleRank("runner") <= auth.RoleRank("viewer") { t.Fatal("rank") }
	if auth.Allowed("runner", "reap") || !auth.ProjectAllowed("runner", "read_run") { t.Fatal("matrix") }
}
```
- [ ] **Step 2: 运行** → FAIL（`undefined: schema.ValidProjectSlug`、`undefined: NewLocal`）。
- [ ] **Step 3: 实现**：PBKDF2-SHA256 ≥600k；session 行存 `sha256(token)` 与 `csrf_hash`，12h 绝对 + 2h 空闲滑动；禁用/改密/角色变更/移除成员删会话并吊销该用户 token；PAT 32B、只存 hash、90 天、签发角色 ≤ 签发者（org 角色仅 org admin 可签）；登录每 IP 10/min、账号 5 次失败锁 5 分钟并写审计；`Authenticate` 校验 `users.status`、`project_members` 后在请求期解析角色（token 只记 scope）。
- [ ] **Step 4: 覆盖清单（真实断言）**：5 次失败后第 6 次 `ErrLocked` 且 `audit_log` ≥5 行；过期 PAT→401；吊销→401；项目成员移除后 PAT 读该项目→`ErrForbidden`；`Audit` 写失败返回错误。
- [ ] **Step 5: 提交** `git add internal/schema internal/auth internal/store && git commit -m "feat: add identifier schema and local auth"`

---

## Task 3: 源码快照（上传即校验 + 安全解包）

**Files:** `internal/source/{source.go,unpack.go,rules.go,source_test.go,unpack_test.go}`

**Interfaces:**
```go
func NewStore(root string, st *store.Store) *Store
func (s *Store) Save(ctx, project, actor string, r io.Reader, maxBytes int64) (*store.SnapshotRow, error) // ErrTooLarge/ErrSecretDetected
func (s *Store) Open(ctx, tarSHA string) (*os.File, error)
type Limits struct{ MaxEntryBytes, MaxTotalBytes int64; MaxEntries int }
func DefaultLimits() Limits                     // 64MiB / 512MiB / 20000
type Manifest struct{ Files map[string]string; TotalBytes int64 }
func Validate(archivePath string, lim Limits) (*Manifest, error)
func Unpack(archivePath, dst, wantTarSHA string, lim Limits) (*Manifest, error)  // 内部重跑 Validate
func ContentSHA(m *Manifest) (string, error)
var ErrPathEscape, ErrUnsupportedEntry, ErrArchiveTooLarge, ErrTarSHAMismatch, ErrSecretDetected error
```
- [ ] **Step 1: 失败测试**
```go
func TestValidateMatrix(t *testing.T) {
	for _, c := range []struct{ name string; typ byte; want error }{
		{"../evil", tar.TypeReg, ErrPathEscape}, {"/abs", tar.TypeReg, ErrPathEscape},
		{"a\\..\\..\\x", tar.TypeReg, ErrPathEscape}, {"a/../../x", tar.TypeReg, ErrPathEscape},
		{".. ", tar.TypeReg, ErrPathEscape}, {"dir/x. ", tar.TypeReg, ErrUnsupportedEntry},
		{"CON", tar.TypeReg, ErrUnsupportedEntry}, {"CON.txt", tar.TypeReg, ErrUnsupportedEntry},
		{"dir/NUL/x", tar.TypeReg, ErrUnsupportedEntry}, {"a\u0001b", tar.TypeReg, ErrUnsupportedEntry},
		{"link", tar.TypeSymlink, ErrUnsupportedEntry}, {"dev", tar.TypeChar, ErrUnsupportedEntry},
	} {
		if _, err := Validate(mkTar(t, []entry{{c.name, c.typ}}), DefaultLimits()); !errors.Is(err, c.want) {
			t.Fatalf("%q: %v", c.name, err)
		}
	}
}
func TestValidateDuplicatesPrefixAndLimits(t *testing.T) {
	lim := Limits{MaxEntryBytes: 1 << 20, MaxTotalBytes: 1 << 20, MaxEntries: 2}
	dup := mkTar(t, []entry{{"a.txt", tar.TypeReg}, {"a.txt", tar.TypeReg}})
	if _, err := Validate(dup, lim); !errors.Is(err, ErrUnsupportedEntry) { t.Fatalf("dup: %v", err) }
	conflict := mkTar(t, []entry{{"a", tar.TypeReg}, {"a/b", tar.TypeReg}})
	if _, err := Validate(conflict, lim); !errors.Is(err, ErrUnsupportedEntry) { t.Fatalf("prefix: %v", err) }
	tooMany := mkTar(t, []entry{{"a", tar.TypeReg}, {"b", tar.TypeReg}, {"c", tar.TypeReg}})
	if _, err := Validate(tooMany, lim); !errors.Is(err, ErrArchiveTooLarge) { t.Fatalf("count: %v", err) }
}
func TestUnpackRevalidatesAndCleans(t *testing.T) {
	bad := mkTar(t, []entry{{"../x", tar.TypeReg}}); dst := t.TempDir()
	if _, err := Unpack(bad, dst, "", DefaultLimits()); !errors.Is(err, ErrPathEscape) { t.Fatal(err) }
	if ents, _ := os.ReadDir(dst); len(ents) != 0 { t.Fatal("dst must stay empty") }
	good := mkTar(t, []entry{{"a.txt", tar.TypeReg}})
	if _, err := Unpack(good, dst, testutil.Hex64("wrong"), DefaultLimits()); !errors.Is(err, ErrTarSHAMismatch) { t.Fatal("sha gate") }
}
func TestSaveRejectsSecretsBeforeCommit(t *testing.T) {
	s := openSource(t)
	body := mkTar(t, []entry{{"id_rsa", tar.TypeReg, "-----BEGIN OPENSSH PRIVATE KEY-----\nAAA\n-----END OPENSSH PRIVATE KEY-----\n"}})
	if _, err := s.Save(ctx, "demo", "actor", bytes.NewReader(body), 1<<20); !errors.Is(err, ErrSecretDetected) {
		t.Fatalf("secret: %v", err)
	}
	if ents, _ := os.ReadDir(filepath.Join(s.root, "sources")); len(ents) != 0 { t.Fatal("nothing committed") }
}
```
- [ ] **Step 2: 运行** → FAIL（`undefined: Validate`）。
- [ ] **Step 3: 实现**：`rules.go` 收敛全部名称规则（两种分隔符、末尾点空格、保留名按基名、非法字符、分量长度、大小写碰撞用清洗后比较、PAX/GNU 长名解析后复检）；`Save` 流式算 `tar_sha` → `Validate` → 密钥模式扫描 → 落 `sources/<tar_sha>.tar` → 写库；`Unpack` 先 `Validate` 再校验 `wantTarSHA`，失败不留残留；`ContentSHA` 用排序后的 `path\0sha\n` 序列化。
- [ ] **Step 4: 覆盖清单（真实夹具）**：单条目 65MiB、总量 >512MiB、PAX 长名合法通过、hardlink/FIFO 拒绝、大小写碰撞 `A.txt`/`a.txt` 拒绝、`Save` 超 256MiB → `ErrTooLarge`。
- [ ] **Step 5: 提交** `git add internal/source && git commit -m "feat: add validated source snapshots"`

---

## Task 4: 构建后端（一期只做 windows-ci）

**Files:** `internal/buildbackend/{backend.go,windows.go,windows_test.go}`

**Interfaces:**
```go
type Request struct{ RunID, Project, SourceTar string; Env map[string]string; Timeout time.Duration }
type Result struct{ ProductsDir, ManifestPath, LogPath, EnvFingerprint string }
type Backend interface{ Name() string; Build(ctx, Request) (Result, error); EnvFingerprint(ctx) (string, error) }
var ErrBuildFailed, ErrBuildInfra error
type ExecFn func(ctx context.Context, argv []string, stdin []byte) (stdout, stderr []byte, err error)
type WindowsCIConfig struct{ Host string; Port int; User, RemoteRoot, IdentityFile, KnownHosts string
    NetworkMode, FirewallMode string; BuildTimeout time.Duration }
func NewWindowsCI(cfg WindowsCIConfig) Backend
func newWindowsCI(cfg WindowsCIConfig, exec ExecFn) Backend
```
- [ ] **Step 1: 失败测试**
```go
func TestWindowsBuildSuccessAndCleanup(t *testing.T) {
	tarPath := writeTar(t, "main.go", "package main\n")
	ex := &fakeExec{steps: []fakeStep{{stdout: "go1.27.5 windows/amd64"}, {stdout: "built"},
		{stdout: testutil.Hex64("p") + "  hello-win.exe\n"}}}
	b := newWindowsCI(WindowsCIConfig{Host: "h", Port: 22, User: "ci", RemoteRoot: `C:\ci\runs`, BuildTimeout: time.Minute}, ex.fn)
	res, err := b.Build(ctx, Request{RunID: "20261216T010203-demo-abcd", Project: "demo", SourceTar: tarPath})
	if err != nil || res.EnvFingerprint == "" { t.Fatalf("%v %+v", err, res) }
	if !ex.cleanedRunDir("20261216T010203-demo-abcd") { t.Fatal("remote dir must be removed") }
	for _, argv := range ex.sshArgvs {
		for _, want := range []string{"-i", "-o IdentitiesOnly=yes", "-o StrictHostKeyChecking=yes", "-o BatchMode=yes"} {
			if !slices.Contains(argv, want) { t.Fatalf("argv %v missing %s", argv, want) }
		}
	}
}
func TestWindowsBuildClassification(t *testing.T) {
	exit1 := newWindowsCI(WindowsCIConfig{Host: "h", BuildTimeout: time.Minute}, (&fakeExec{err: &exec.ExitError{Code: 1}}).fn)
	if _, err := exit1.Build(ctx, req()); !errors.Is(err, ErrBuildFailed) || errors.Is(err, ErrBuildInfra) {
		t.Fatalf("exit1: %v", err)
	}
	to := newWindowsCI(WindowsCIConfig{Host: "h", BuildTimeout: time.Minute}, (&fakeExec{err: context.DeadlineExceeded}).fn)
	if _, err := to.Build(ctx, req()); !errors.Is(err, ErrBuildInfra) || errors.Is(err, ErrBuildFailed) {
		t.Fatalf("timeout: %v", err)
	}
}
func TestWindowsBuildRejectsInjectionAndSerializes(t *testing.T) {
	for _, rid := range []string{"a;b", "a&&b", "a`b", "../a"} {
		ex := &fakeExec{}
		if _, err := newWindowsCI(WindowsCIConfig{Host: "h"}, ex.fn).Build(ctx, Request{RunID: rid, SourceTar: writeTar(t, "x", "y")}); err == nil || ex.calls != 0 {
			t.Fatalf("%q: err=%v calls=%d", rid, err, ex.calls)
		}
	}
	if max := runTwoConcurrentBuilds(t); max > 1 { t.Fatalf("serial: %d", max) }
}
```
- [ ] **Step 2: 运行** → FAIL（`undefined: newWindowsCI`）。
- [ ] **Step 3: 实现**：源码以 tar 走 stdin，远端只做解包（复用 `source.Validate` 的规则集），`RemoteRoot` 下目录名只允许 runID 正则；命令白名单 + 变量 stdin；超时后远端 `taskkill /T` 并清目录（失败路径同样清理）；`EnvFingerprint` = `go version` + Git Bash 版本；`Result.ProductsDir` 按 manifest 还原成普通文件树供 staging 读。
- [ ] **Step 4: 覆盖清单**：产物缺失/sha 不符 → `ErrBuildFailed`；ssh 连接失败 → `ErrBuildInfra`；清理在成功与失败两条路径都执行。
- [ ] **Step 5: 提交** `git add internal/buildbackend && git commit -m "feat: add windows ci build backend"`

---

## Task 5: 宿主 wrapper 接入、平台化 ISO、preflight 与配置字段

**Files:** `internal/pvetransport/{ssh.go,wrapper.go,wrapper_test.go,transport_test.go,scripts_contract_test.go}`、`internal/staging/{iso.go,linux.go,builder_test.go}`、`internal/preflight/{preflight.go,preflight_test.go}`、`internal/config/{config.go,config_test.go}`

**Interfaces:**
```go
func (t *SSHTransport) HostVerb(ctx, verb string, args []string, stdin []byte) ([]byte, error) // ErrTokenInvalid
func LinuxBuilder() ISOBuilder; func DefaultBuilder() ISOBuilder
func Build(req staging.Request, builder ISOBuilder) (staging.Result, error) // builder nil 时用 DefaultBuilder()
func CheckBuildChain(lookup func(string)(string,error), goos string) Item
// config 新增扁平字段（本任务定义）：IdentityFile, KnownHosts, MirrorRoot, BackupWindow, StateDir, Addr, TLSCert, TLSKey
```
**transport → wrapper 动词映射（实现即按此表，逐项负向测试）**
| Transport 方法 | 动词 | 校验点 |
|---|---|---|
| QmClone/Start/Stop/Shutdown/Destroy/Set/Unlock | `qm-*` | vmid 900–999；clone 源=登记模板 |
| QmConfig/QmStatus/QmList/QmPending/QmListSnapshot | `qm-*` | 只读；vmid 900–999 ∪ 模板 |
| QmAgent | `qm-agent` | vmid 900–999；子命令白名单 |
| PveshGet(PNodeStatus/PStorageStatus/PStorageContent/PTasksList/PQemuConfig/PQgaFileRead) | `pvesh-get` | path 模板匹配；vmid 段 |
| PvesmList/Path/Alloc/Free | `pvesm-*` | 存储名常量 |
| StorageStatus | `storage-status` | 存储名常量 |
| Lvs/Vgs/ThinWater | `lvs/vgs/thin-water` | 固定参数 |
| IsoAlloc/IsoPut/IsoPath/IsoDelete/Sha256 | `iso-*`/`sha256` | volid 前缀；realpath+lstat；大小上限 |
| LogMirrorPut/Get（原内联 `sh -c`） | `mirror-put/mirror-get` | 根为 host 常量；客户端根一致性校验 |
| TaskStatus/TaskLog | `task-status/task-log` | node+upid 正则 |
| SshAudit/ExposureProbe | `ssh-audit/exposure-probe` | CI 网段常量 |

- [ ] **Step 1: 失败测试**
```go
func TestHostVerbProtocol(t *testing.T) {
	var got [][]string
	tp := newSSHWithExec(t, func(ctx context.Context, name string, argv []string, stdin string) ([]byte, []byte, error) {
		got = append(got, append([]string{name}, argv...)); return []byte("ok"), nil, nil
	})
	if _, err := tp.HostVerb(ctx, "qm;rm", nil, nil); !errors.Is(err, ErrTokenInvalid) { t.Fatal("verb must be bare token") }
	if _, err := tp.HostVerb(ctx, "qm-clone", []string{"../x"}, nil); !errors.Is(err, ErrTokenInvalid) { t.Fatal("arg escape") }
	if _, err := tp.HostVerb(ctx, "qm-clone", []string{"1000"}, nil); !errors.Is(err, ErrTokenInvalid) { t.Fatal("vmid range") }
	if _, err := tp.HostVerb(ctx, "qm-clone", []string{"950"}, nil); err != nil { t.Fatal(err) }
	argv := got[len(got)-1]
	want := []string{"ssh", "-i", "id", "-o", "IdentitiesOnly=yes", "-o", "StrictHostKeyChecking=yes",
		"-o", "UserKnownHostsFile=/kh", "-p", "22", "pve-ci@host", "--", "qm-clone"}
	if !slices.Equal(argv, want) { t.Fatalf("argv=%v", argv) }
}
func TestEveryTransportCallUsesWhitelistedVerb(t *testing.T) {
	// 表驱动：对 transport 每个远端方法用 fake exec 调用一次，断言远端命令是单个白名单 token（不含 "exec "、";"、"&&"）
	for _, c := range transportCalls() { if !wrapperVerbs[c.verb] { t.Fatalf("%s -> %q", c.name, c.verb) } }
}
func TestDefaultBuilderPerPlatform(t *testing.T) {
	if runtime.GOOS == "darwin" && DefaultBuilder() == nil { t.Fatal("darwin") }
	if runtime.GOOS == "linux" && LinuxBuilder() == nil { t.Fatal("linux") }
	if _, err := Build(staging.Request{RepoDir: t.TempDir(), Out: filepath.Join(t.TempDir(), "x.iso")}, nil); err != nil {
		t.Fatalf("nil builder must fall back to DefaultBuilder: %v", err)
	}
}
```
- [ ] **Step 2: 运行** → FAIL（`undefined: HostVerb`）。
- [ ] **Step 3: 实现**：**删除 `t.call` 内联模板与 `ScpUpload`**，所有远端方法改走 `HostVerb`（上表全覆盖）；`LogMirrorPut/Get`、`HostSh` 一并替换；`staging.Build` 的 nil builder 默认改 `DefaultBuilder()`；`run_cmd.go` 与 Task 6 的 runner 注入 `DefaultBuilder()`；`MirrorRoot` 只用于控制器侧拼路径，preflight 与 wrapper 常量做一致性探针；`CheckBuildChain(lookup, goos)` 按平台查 `go,bash,xorriso`（linux）或 `go,bash,go-winres,shasum,hdiutil`（darwin）；`CheckLogMirror`/`CheckBackupWindow` 读配置。
- [ ] **Step 4: 覆盖清单（真实断言）**：每个 transport 方法调一次，断言远端 argv 末位是白名单动词；`transport_test.go` 改「动词映射」断言；`scripts_contract_test.go` 改为穷举 `scriptDefs` 的动词；`preflight_test.go` 直调签名更新；config 新字段进入 `fullJSON` 夹具。
- [ ] **Step 5: 提交** `git add internal/pvetransport internal/staging internal/preflight internal/config internal/pipeline && git commit -m "feat: route host ops through pve-ci-host"`

---

## Task 6: Journal、verdict/cliexit、脱敏、runner 抽取与破坏性闸门

**Files:** `internal/journal/{journal.go,journal_test.go}`、`internal/verdict/verdict.go`、`internal/cliexit/{cliexit.go,cliexit_test.go}`、`internal/archive/{redact.go,redact_test.go}`、`internal/runner/{runner.go,runner_test.go}`、`internal/pipeline/{run.go,run_test.go,products_store.go,products_test.go,supervisor.go,spare.go,reap.go,reconcile.go}`、`internal/supervisor/supervisor.go`、`cmd/pve-ci/{run_cmd.go,products.go,products_test.go}`、`skill/references/errors.md`

**Interfaces:**
```go
// internal/journal
type Journal interface{ Append(ctx context.Context, typ string, data any) error }
func NewLedger(l *ledger.Ledger) Journal
func NewStore(st *store.Store, runID string, epoch int, now func() time.Time) Journal

// internal/runner
type Request struct{ RunID, Project, SourceDir, CIJSONPath string; VMID, Epoch int; Flags pipeline.RunOptions }
type Result struct{ RunID string; Verdict *verdict.Verdict; ArchivePath string }
type Deps struct{ T pvetransport.Transport; J journal.Journal; Cache *pipeline.Cache; StateDir string
    Cfg *config.Config; Backend buildbackend.Backend; ISOBuild staging.ISOBuilder; AllocVM func(ctx) (int, error)
    Now func() time.Time; Loc *time.Location; Emit io.Writer }
func New(d Deps) *Runner
func (r *Runner) Run(ctx, Request) (Result, error)

// internal/pipeline
type Deps struct{ ...; J journal.Journal; ISOBuild staging.ISOBuilder; AllocVM func(ctx)(int,error); Backend buildbackend.Backend }
// 产品缓存
func StoreProducts(root string, ci []string, srcDir string) (string, error)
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
	in := "PVEAPIToken=root@pam!ci=secret\nAuthorization: Bearer abc\n" +
		"-----BEGIN OPENSSH PRIVATE KEY-----\nAAAAB3NzaC1yc2E\n-----END OPENSSH PRIVATE KEY-----\n" +
		"preChecksSha=" + testutil.Hex64("d") + "\nsha256:" + testutil.Hex64("e")
	out := string(archive.Redact([]byte(in)))
	if strings.Contains(out, "secret") || strings.Contains(out, "abc") || strings.Contains(out, "AAAAB3NzaC1yc2E") {
		t.Fatalf("leak: %q", out)
	}
	if !strings.Contains(out, testutil.Hex64("d")) || !strings.Contains(out, testutil.Hex64("e")) {
		t.Fatal("evidence digests must survive")
	}
}
func TestJournalFailureStopsCloneAndDestroy(t *testing.T) {
	fx := newRunnerFx(t, failingJournal{})
	if _, err := fx.r.Run(ctx, fx.request()); err == nil { t.Fatal("must fail") }
	if fx.QmCloneCalls != 0 || fx.QmDestroyCalls != 0 || fx.IsoDeleteCalls != 0 {
		t.Fatalf("destructive ops ran: %s", fx.calls())
	}
}
func TestTeardownDestroysBeforeISODelete(t *testing.T) {
	fx := newRunnerFx(t, okJournal{})
	fx.IsoDeleteErr = errors.New("iso busy")
	_, _ = fx.r.Run(ctx, fx.request())
	if fx.QmDestroyCalls != 1 { t.Fatal("destroy must still run when ISO delete fails") }
	if !fx.hasEvents("destroy_issued", "iso_delete_issued") { t.Fatal("both intents recorded") }
}
func TestBuildErrorMappingAndNoGitSourceDigest(t *testing.T) {
	fx := newRunnerFx(t, okJournal{})
	fx.BuildErr = buildbackend.ErrBuildFailed
	res, _ := fx.r.Run(ctx, fx.request())
	if res.Verdict.FailureClass != verdict.BuildFailed || res.Verdict.Retryable { t.Fatal("build_failed must be 10/no-retry") }
	fx.BuildErr = buildbackend.ErrBuildInfra
	res, _ = fx.r.Run(ctx, fx.request())
	if res.Verdict.FailureClass != verdict.BuildInfraFailed || !res.Verdict.Retryable { t.Fatal("build_infra must retry") }
	if d1, d2 := fx.sourceDigestNoGit(), fx.sourceDigestNoGit(); d1 == "" || d1 != d2 { t.Fatalf("stable digest: %q %q", d1, d2) }
}
```
- [ ] **Step 2: 运行** → FAIL（`undefined: verdict.BuildFailed`、`undefined: NewStore`）。
- [ ] **Step 3: 实现**：verdict 补 `BuildFailed/BuildInfraFailed/QueueRefused/ConfigInvalid/Internal`；`Code(v)` 内部走 `CodeForClass`；`isInfraClass` 扩到 `build_infra_failed`；redact 先具体（PVEAPIToken/PEM/Bearer 大小写）后宽泛，保留 64-hex；**事件 Data 与 mirror 出口也走 redact**（`NewStore` journal 写库前 Redact，`/events` 出口 Redact）；`ev()` 改为返回错误的 `d.J.Append`；破坏性阶段（clone/stop/start/teardown/spare/supervisor/reconcile/reap）Append 失败即中止并判 `internal`；`doTeardown` 改为 shutdown→destroy→证明→ISO 删除、`iso_delete_issued` 先写；`supervisor`/`reconcile`/`reap` 的 destroy 前统一 `parseMarker+key.Verify`（绑定 vmid）；`FileReadAll` 上限 64MiB/文件、512MiB/run；`products.go` 拆成 `pipeline.StoreProducts/ProductsExist(root,…)`，root 来自 `Deps.StateDir`，`TestReadGuestLogErrorSurfaces` 留在 cmd 并随 `readGuestLog` 处理；`Deps` 增加 `Backend`/`ISOBuild`/`AllocVM`；无 `.git` 时 `source_digest` 用文件清单规范化哈希。
- [ ] **Step 4: 覆盖清单（真实断言）**：`supervisor`/`spare`/`reap` 各一条「Append 失败 → QmDestroy 0 次」；`TestArchiveWrittenRedacted`（落盘内容不含 token）；`TestSnapshotConfigNotExecuted`（runner 只读 registry 物化配置，快照内同名 `ci.json` 被忽略）；配置物化路径在 `<stateDir>/configs/<config_sha>/ci.json`（不在源码树内）。
- [ ] **Step 5: 提交** `git add internal cmd skill && git commit -m "feat: journal, redact at write, runner extraction and destructive gates"`

---

## Task 7: 队列、worker、VMID、合并、reconcile、reaper、重试预算

**Files:** `internal/worker/{worker.go,queue.go,vmid.go,coalesce.go,reconcile.go,reap.go,worker_test.go}`、`internal/lock/{lock.go,lock_test.go}`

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
func (w *Worker) RunOnce(ctx) (Outcome, error)
func (w *Worker) Reconcile(ctx) (Report, error)
func (w *Worker) Reap(ctx, dryRun bool) ([]Action, error)
// internal/lock
func Acquire(path string) (*Lock, error) // ErrLockHeld
func (l *Lock) Release() error
```
- [ ] **Step 1: 失败测试**
```go
func TestVMIDReleaseOnCloneFailure(t *testing.T) {
	fx := newWorkerFx(t); fx.Transport.CloneErr = errors.New("boom")
	if err := fx.w.RunOnceErr(); err == nil { t.Fatal("must fail") }
	v1 := fx.lastVMID()
	fx.Transport.CloneErr = nil; fx.run1Passes()
	if v2 := fx.lastVMID(); v2 != v1 { t.Fatalf("vmid not reused: %d vs %d", v2, v1) }
}
func TestRestartAbortsWithoutDuplicateVM(t *testing.T) {
	fx := newWorkerFx(t); fx.Store.SeedRun("r1", "queued", "")
	fx.Store.SetLease("worker", "c1", "dead-instance", 1, time.Now())
	if _, err := fx.w.RunOnceErr(); err == nil { t.Fatal("stale run must abort") }
	if fx.Transport.CloneCalls != 0 || fx.Store.StateOf("r1") != "aborted" { t.Fatalf("%d %s", fx.Transport.CloneCalls, fx.Store.StateOf("r1")) }
}
func TestCoalesceKeyAndAttach(t *testing.T) {
	fx := newWorkerFx(t)
	a, _ := fx.w.Submit(ctx, SubmitParams{Project: "demo", TarSHA: testutil.Hex64("t"), ConfigSHA: testutil.Hex64("g"), PreKey: "pk", FlagsJSON: "{}", IdempotencyKey: "k1"})
	b, _, _ := fx.w.Submit(ctx, SubmitParams{Project: "demo", TarSHA: testutil.Hex64("t2"), ConfigSHA: testutil.Hex64("g"), PreKey: "pk", FlagsJSON: "{}", IdempotencyKey: "k2"})
	if b.AttachedTo != a.ID { t.Fatalf("same pre_key+flags must attach: %q", b.AttachedTo) }
	f, _, _ := fx.w.Submit(ctx, SubmitParams{Project: "demo", TarSHA: testutil.Hex64("t3"), ConfigSHA: testutil.Hex64("g"), PreKey: "pk", FlagsJSON: `{"force":true}`, IdempotencyKey: "k3"})
	if f.AttachedTo != "" { t.Fatal("different flags must not merge") }
	c, _, _ := fx.w.Submit(ctx, SubmitParams{Project: "demo", TarSHA: testutil.Hex64("t4"), ConfigSHA: testutil.Hex64("g2"), PreKey: "pk2", FlagsJSON: "{}", IdempotencyKey: "k4"})
	if c.AttachedTo != "" { t.Fatal("different pre_key must not merge") }
}
func TestRetryBudgetOnlyForBuildInfra(t *testing.T) {
	fx := newWorkerFx(t); fx.Transport.BuildErr = buildbackend.ErrBuildInfra
	fx.runToTerminal()
	if fx.attempts() != 3 { t.Fatalf("build_infra attempts: %d", fx.attempts()) }
	fx2 := newWorkerFx(t); fx2.Transport.BuildErr = buildbackend.ErrBuildFailed
	fx2.runToTerminal()
	if fx2.attempts() != 1 { t.Fatalf("build_failed attempts: %d", fx2.attempts()) }
}
func TestReapOnlyHmacMarkedAndSingleWriterLock(t *testing.T) {
	fx := newWorkerFx(t); fx.addVMs(VM{ID: 950, Marker: "run=x:950:1"}, VM{ID: 951, Marker: "bad"})
	acts, err := fx.w.Reap(ctx, true)
	if err != nil || len(acts) != 0 { t.Fatalf("bad marker: %+v %v", acts, err) }
	if _, err := lock.Acquire(fx.stateDir); !errors.Is(err, lock.ErrLockHeld) { t.Fatalf("second writer: %v", err) }
}
```
- [ ] **Step 2: 运行** → FAIL（`undefined: New`、`undefined: lock.Acquire`）。
- [ ] **Step 3: 实现**：`Run` 启动先 `lock.Acquire(<stateDir>/server.lock)`，失败拒启；`Submit` 做 schema 校验 + 快照归属校验 + 幂等（store 事务）+ 合并（`project+pre_key+flags_json`，同键活 run 则 `AttachRun`）；领取 `NextQueued` 后 `ClaimLease`；clone 前 `AllocateVMID`、失败必 `ReleaseVMID`；`RunOnce` 用 `epoch` 做 CAS；重启判据 = lease `instance_id` 非本代 → `aborted`；`build_infra_failed` 重试 ≤2 次（30s/2m，`Sleep` 注入）复用 VMID；leader 终态时把 verdict 复制给 `attached_to` followers；`Reconcile` 三类；`Reap` 三级证据 + HMAC/vmid 绑定；`Deps.Source.Open`+`Unpack` 产出 `SourceDir`，配置从 `<stateDir>/configs/<config_sha>/ci.json` 物化。
- [ ] **Step 4: 覆盖清单（真实断言）**：aging（`Now` 推进 1h，`EffectivePriority` +1）；`AfterCandidate` 钩子触发后模拟 kill → 重启判 `aborted` 且不第二次 clone；`Reconcile` 三类各一条；不同 `content_sha` 串行两个 run。
- [ ] **Step 5: 提交** `git add internal/worker internal/lock && git commit -m "feat: add worker, coalescing, reconcile and reaper"`

---

## Task 8: HTTP API、客户端 CLI 与 worker 接线

**Files:** `internal/server/{server.go,handlers_runs.go,handlers_source.go,handlers_admin.go,middleware.go,server_test.go}`、`internal/client/{client.go,client_test.go}`、`cmd/pve-ci/{client_cmd.go,main.go,server_cmd.go}`

**Interfaces:** 路由 `/healthz`、`/readyz`、`/v1/login|logout`、`/v1/source-snapshots`、`/v1/runs`、`/v1/runs/{id}`、`/wait`、`/events`、`/logs/{step}`、`/artifacts/{n}`、`/cancel`、`/v1/projects`(POST/GET)、`/v1/projects/{id}/members`、`/v1/projects/{id}/ci-configs`、`/v1/admin/clusters`、`/v1/admin/tokens`、`/v1/admin/reap`、`/v1/capacity`、`/v1/audit`。
客户端：`login`、`project create`、`cluster add`、`config publish`、`snapshot upload`、`run submit|wait|logs|artifacts|cancel`、`token create|revoke|list`、`user add`；旗标 `--server`、`--cacert`、`--force`、`--config-sha`；口令从 stdin/终端读，不进 argv。

- [ ] **Step 1: 失败测试**
```go
func TestSubmitContract(t *testing.T) {
	s := newServerFx(t); tok := s.login()
	if s.do("POST", "/v1/runs", tok, "", `{}`).Code != 422 { t.Fatal("missing idempotency key must be 422") }
	body := s.submitBody()
	r1 := s.do("POST", "/v1/runs", tok, "idem-1", body)
	r2 := s.do("POST", "/v1/runs", tok, "idem-1", body)
	if r1.Code != 200 || r1.RunID() != r2.RunID() { t.Fatalf("replay: %d %s %s", r1.Code, r1.RunID(), r2.RunID()) }
	if s.do("POST", "/v1/runs", tok, "idem-1", strings.Replace(body, "force", "x", 1)).Code != 409 { t.Fatal("body change must 409") }
	if s.uploadOversize(tok).Code != 413 { t.Fatal("oversize snapshot") }
}
func TestCSRFCookieOnlyAndDualCredential(t *testing.T) {
	s := newServerFx(t); tok := s.login()
	if s.do("POST", "/v1/runs", tok, "k", s.submitBody()).Code != 403 { t.Fatal("cookie write without csrf") }
	if s.doWithCSRF("POST", "/v1/runs", tok, "k", s.submitBody()).Code != 200 { t.Fatal("csrf ok") }
	pat := s.patFor("p1", "runner")
	if s.do("POST", "/v1/runs", pat, "k2", s.submitBody()).Code != 200 { t.Fatal("bearer exempt from csrf") }
	if s.doWithBoth(tok, pat, "POST", "/v1/runs", "k3", s.submitBody()).Code != 400 { t.Fatal("dual creds must 400") }
}
func TestProjectScopedReadsAndAuditGate(t *testing.T) {
	s := newServerFx(t); a := s.project("a"); b := s.project("b")
	runnerB := s.patFor(b, "runner")
	if s.do("GET", "/v1/runs/"+s.runOf(a), runnerB, "", "").Code != 403 { t.Fatal("cross project read") }
	if s.do("GET", "/v1/audit", runnerB, "", "").Code != 403 { t.Fatal("audit gate") }
	if s.do("GET", "/v1/audit", s.adminPAT(), "", "").Code != 200 { t.Fatal("admin audit") }
}
func TestArtifactsHeaderAndRedaction(t *testing.T) {
	s := newServerFx(t); r := s.completedRunWithArchive("PVEAPIToken=root@pam!t=s3cr3t")
	resp := s.do("GET", "/v1/runs/"+r+"/artifacts/1", s.adminPAT(), "", "")
	if resp.Header.Get("X-Archive-SHA256") != s.archiveSHA() { t.Fatal("raw sha header") }
	if strings.Contains(resp.Body, "s3cr3t") { t.Fatal("leak") }
}
```
- [ ] **Step 2: 运行** → FAIL（`undefined: New`）。
- [ ] **Step 3: 实现**：中间件顺序 限流→认证（双凭据 400）→项目成员/角色（`store.ProjectRole`）→CSRF（仅 cookie 写）→handler；错误闭集；写操作与 401/403 一律审计；`/events` 与归档出口统一 redact；`/artifacts/{n}` 带原文 sha 头；`/v1/projects/{id}/members` 仅 project admin，`/v1/admin/*` 仅 org admin；`server.cmd` 启动 `lock.Acquire` + `worker.Run`（SIGTERM 先 cancel 再等 `StopGrace`）。
- [ ] **Step 4: 覆盖清单（真实断言）**：401/403 产生审计行；`--force` 映射到 flags；`--config-sha` 选择注册表版本；`410/404` 语义；`/wait` 超时返回 408；`logout` 后旧 cookie 401。
- [ ] **Step 5: 提交** `git add internal/server internal/client cmd && git commit -m "feat: add http api, client cli and worker wiring"`

---

## Task 9: 日志轮转与归档 GC

**Files:** `internal/logging/{rotate.go,rotate_test.go}`、`internal/archive/{gc.go,gc_test.go}`

**Interfaces:** `func Open(path string, maxBytes int64, maxFiles, maxAgeDays int) (*Writer, error)`；`func Collect(dir string, retain time.Duration, now time.Time, referenced map[string]bool) ([]string, error)`

- [ ] **Step 1: 失败测试**
```go
func TestRotateAndCompress(t *testing.T) {
	dir := t.TempDir(); w, err := Open(filepath.Join(dir, "server.log"), 1024, 3, 14)
	if err != nil { t.Fatal(err) }
	for i := 0; i < 100; i++ { _, _ = w.Write([]byte(strings.Repeat("x", 64) + "\n")) }
	_ = w.Close()
	ents, _ := os.ReadDir(dir)
	if len(ents) > 3 { t.Fatalf("kept %d", len(ents)) }
	if !hasGz(ents) { t.Fatal("rotated file must be gzipped") }
}
func TestGCKeepsFailureAndStepLogs(t *testing.T) {
	dir := t.TempDir(); old := time.Now().Add(-40 * 24 * time.Hour)
	mkArchive(t, dir, "ok-1", old, false); mkArchive(t, dir, "failed-1", old, true)
	steps := filepath.Join(dir, "failed-1", "steps"); os.MkdirAll(steps, 0o700); os.WriteFile(filepath.Join(steps, "a.log"), []byte("x"), 0o600)
	gone, err := Collect(dir, 30*24*time.Hour, time.Now(), map[string]bool{})
	if err != nil || !slices.Contains(gone, "ok-1") { t.Fatalf("%v %v", gone, err) }
	if !exists(filepath.Join(dir, "failed-1", "steps", "a.log")) { t.Fatal("failure logs must stay") }
}
```
- [ ] **Step 2: 运行** → FAIL（`undefined: Open`）。
- [ ] **Step 3: 实现**：按天压缩、`maxFiles` 外删除、`maxAgeDays` 到期删除；GC 保留期 30 天 + 磁盘水位，最旧成功归档优先，失败现场与被引用产物不删；server 日志路径由 Task 11 的 `StateDir/logs/server.log` 接线。
- [ ] **Step 4: 提交** `git add internal/logging internal/archive && git commit -m "feat: add rotation and archive gc"`

---

## Task 10: 内嵌只读 UI

**Files:** `web/{index.html,static/app.css,embed.go}`、`internal/server/{ui.go,ui_test.go}`

- [ ] **Step 1: 失败测试**：未登录 `GET /` → 302；登录后 200 且含 run 行；未登录 `GET /static/app.css` → 302；`GET /` 输出不含 token/凭据。
- [ ] **Step 2-3: 实现**（`//go:embed index.html static/*`；日志尾部、事件、容量取 Task 8 接口，全部走同一 redact 出口）。
- [ ] **Step 4: 提交** `git add web internal/server && git commit -m "feat: add embedded ui"`

---

## Task 11: 配置示例、LXC 部署、备份与升级

**Files:** `deploy/lxc/{pve-ci.service,pve-ci-backup.service,pve-ci-backup.timer,config.example.json,install.md,backup.sh,tls.sh}`；Modify `internal/config/config_test.go`、`internal/secrets/{secrets.go,secrets_test.go}`、`cmd/pve-ci/main.go`、`.gitignore`

- [ ] **Step 1: 失败测试**
```go
func TestConfigExampleAndUnknownFields(t *testing.T) {
	p := filepath.Join("..", "..", "deploy", "lxc", "config.example.json")
	if _, err := config.Load(p); err != nil { t.Fatal(err) }
	bad := filepath.Join(t.TempDir(), "c.json")
	os.WriteFile(bad, []byte(`{"SSHHost":"h","SSHUser":"u","SSHPort":22,"Node":"n","VMID":950,"Storage":"s","Thresholds":{},"Reuse":{},"Bogus":1}`), 0o600)
	if _, err := config.Load(bad); err == nil { t.Fatal("unknown field must fail") }
}
func TestSecretsCreateIsExclusiveAndChecksMode(t *testing.T) {
	dir := t.TempDir(); p := filepath.Join(dir, "k")
	var wg sync.WaitGroup; keys := make([]string, 2)
	for i := range keys { wg.Add(1); go func(i int) { defer wg.Done(); k, err := secrets.LoadOrCreate(p); if err == nil { keys[i] = k.Fingerprint() } }(i) }
	wg.Wait()
	if keys[0] == "" || keys[0] != keys[1] { t.Fatalf("exclusive create: %q %q", keys[0], keys[1]) }
	os.Chmod(p, 0o644)
	if _, err := secrets.LoadOrCreate(p); err == nil { t.Fatal("0644 must be rejected") }
}
```
- [ ] **Step 2: 运行** → FAIL（example 不存在、`LoadOrCreate` 不独占）。
- [ ] **Step 3: 实现**
  配置保持扁平，只补 `ArchiveRetentionDays`（其余字段 Task 5 已定义）；`main.go` 早期 `os.Setenv("PVE_CI_STATE_DIR", *stateDir)` 让 `--state-dir` 生效，删掉 config 回退。
  unit：`User=pve-ci`、`StateDirectory=pve-ci`、`StateDirectoryMode=0700`、`Environment=PVE_CI_STATE_DIR=/var/lib/pve-ci`、`TimeoutStopSec=600`、`RestartSec=10`、`NoNewPrivileges=yes`、`ProtectSystem=strict`、`ProtectHome=yes`、`PrivateTmp=yes`、`ReadWritePaths=/var/lib/pve-ci`；`Addr` 非 `127.0.0.1` 时必须配 TLS，否则拒绝启动。
  备份：`sqlite3 .backup` + rsync（DB/归档/账本/HMAC key/PVE key/known_hosts/TLS），0700/0600，`OnFailure=` 放在 `pve-ci-backup.service`（timer 只留 `Persistent=true`），落点独立于状态卷，能加密就 age 加密。
  `secrets.LoadOrCreate` 用 `O_CREAT|O_EXCL` 并校验 0600/属主；三个调用点（`run_cmd.go`、`preflight` 默认 KeyFile、`spare`）同步到 `<stateDir>/reap-hmac.key`。
  `server migrate` 显式执行；启动只校验 `schema_version` 不匹配拒启。
  `deploy/scheduler/*` 与 `deploy/launchd/*` 标注 v1/macOS-only，不得在 LXC 安装。
- [ ] **Step 4: 覆盖清单**：`migrate` 两次幂等；恢复后 `PRAGMA integrity_check` ok 且 key fingerprint 一致；备份文件权限断言。
- [ ] **Step 5: 提交** `git add deploy/lxc internal cmd .gitignore && git commit -m "feat: add config, lxc units, backup and migrate"`

---

## Task 12: hello-win 全链路验收

**Files:** `deploy/lxc/acceptance-phase1.md`、`scripts/acceptance/gen-log.sh`

- [ ] **Step 1**：CLI 建 project `hello-win`、注册集群、`config publish examples/hello-win/ci.json`（记 `config_sha`）；起 server（内网监听 + TLS）。
- [ ] **Step 2 正向**：`run submit --force --config-sha <sha>`，断言 `state=done`、`verdict=passed`、`cleanup.destroyed/isoDeleted=true`、events 含 `clone_started`、`artifacts/1` 的 `X-Archive-SHA256` == 本地 shasum、body 已脱敏。
- [ ] **Step 3 负向（固定期望；每条先 `config publish` 变体并记新 `config_sha`）**
```text
测试失败      -min-build 99999              -> failed/test_failed/10
构建守卫失败  -o bin/other.exe               -> failed/build_failed/10，无 clone_started
构建机不可达  变体错端口                      -> build_infra_failed/20，重试 2 次后终态
Journal 写失败 只读 DB / 注入 store 错误      -> internal/50，无 clone/destroy
快照 ../      构造 tar                      -> 400 path_escape（上传即拒绝，无 run）
快照 >256MiB  构造 tar                      -> 413
跨项目快照/读取 同项目两 actor + 第二项目临时创建后删 -> 403 + 审计行
取消他人 run  runner token                  -> 403，状态不变
无 CSRF       cookie 会话直连                -> 403
双凭据        cookie+Bearer                  -> 400
VM 出站       guest 访问外网                 -> 网关拒绝
candidate 崩  钩子 kill -9                   -> aborted，无第二台 VM
worker kill   杀 server 进程后重启            -> 不重派，到期回收
同内容并发    两 agent 同 tar_sha+pre_key     -> 1 leader + 1 attached
不同内容并发  两个 tar_sha                    -> 串行两个 run
```
- [ ] **Step 4**：`gen-log.sh` 经真实 server 日志路径产生 >50MiB 流量，验证轮转/压缩/保留；写事务中备份→删状态→恢复→`integrity_check`→历史可读→key fingerprint 一致；演练升级与回滚；复核构建机防火墙残余风险（默认关闭为显式例外）。
- [ ] **Step 5: 提交** `git add deploy/lxc/acceptance-phase1.md scripts/acceptance && git commit -m "test: record phase-1 acceptance"`

---

## Task 13: 通用化与开源收口

**Files:** `SECURITY.md`、`CONTRIBUTING.md`、`examples/README.md`、`.github/workflows/ci.yml`、`scripts/audit-generic.sh`、`.gitignore`、`CHANGELOG.md`

- [ ] **Step 1**：审计脚本扫描 `internal/`、`cmd/` 的内网网段、绝对 home、用户名、公司名、项目名；白名单 `C:\ci\`、`testdata/`、`examples/`、`docs/`、`github.com/MisonL/pve-ci`、脱敏样本正则字面量；`--include='*.go'` 且跳过 `_test.go` 或逐文件 allowlist；`/mnt/pve-data` 与 `pve-manager/9.3` 也在扫描项。
- [ ] **Step 2**：运行，预期非 0，列出夹具（`internal/ciproj/ciproj_test.go`、`internal/paths/paths_test.go` 等）。
- [ ] **Step 3**：夹具改占位值（`/tmp/example-project`、`build-host`、`demo`），脱敏样本移 `testdata/`；SECURITY 写构建机防火墙例外（默认关闭为显式例外）、wrapper 边界与 env_keep 依赖、`local` 后端二期、项目代码在共享 lan 机以该账户执行的残余风险、审计哈希链未做；CI 跑 `gofmt -l`、`go vet`、`go test`、audit、`gitleaks`（固定版本）。
- [ ] **Step 4**：Linux 与 macOS 各跑 `go test ./...`、`make build`、`dist/pve-ci --version`。
- [ ] **Step 5: 提交** `git add -A && git commit -m "chore: release gate and security notes"`