# pve-ci v3 一期实施计划（LXC 单机 · v3.4 评审修订）

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 在 PVE 的 LXC 里跑一个 `pve-ci server` 单进程，用 SQLite + 本地目录提供 API/UI/调度/内嵌 worker，只接 `examples/hello-win` 一个项目，构建经 Windows CI 实例，跑通"提交 → 构建 → 克隆 VM → 测试 → verdict → 销毁 → 归档"全链路并留下可核对证据。

**Architecture:** `server` 提供 HTTP API/UI 与本地账号；`store` 用 SQLite 保存 run/事件/租约/VMID/用户/会话/令牌/审计；`runner` 包装 v1 pipeline；`worker` 在进程内领取 run、分配 VMID；`buildbackend` 实现 `local` 与 `windows-ci`；`scheduler` 进程内 cron；日志轮转；进程内 reconcile + reaper。宿主访问一律经 root 侧白名单 wrapper（`pve-ci-host`），不用 root 登录。

**Tech Stack:** Go 1.27；`net/http`；`database/sql` + `modernc.org/sqlite`；现有 `internal/pipeline`、`internal/pvetransport`、`internal/staging`、`internal/guestassets`；SQLite WAL；systemd。

**Spec:** `docs/superpowers/specs/2026-12-15-pve-ci-v3-architecture-design.md`（§25 为一期硬契约）。

## Global Constraints

- 模块路径 `github.com/MisonL/pve-ci`；Apache-2.0；不引入 CGO。
- 一期一个项目（`examples/hello-win`）、一个集群、`maxParallel=1`；同源码合并/attach，不同源码排队。
- 不引入 Postgres、对象存储、Redis、K8s、远程 worker、mTLS。
- 部署：unprivileged LXC，管理口 `192.0.2.10`/`vmbr0`；测试 VM 走 NAT `vmbr-ci` + `198.51.100.0/24`（网关 CT `192.0.2.11`/`198.51.100.1`，默认无出站）。LXC 与网关 CT 的 VMID 必须落在 900–999 之外（否则会被当 CI 资产回收）。
- 宿主访问：PVE 用户 `pve-ci` + SSH key + `ForceCommand /usr/local/sbin/pve-ci-host`；所有宿主操作由该 root 侧脚本按白名单子命令执行，变量走 stdin。**不使用 root 登录，也不声称 PVE ACL 能约束宿主命令**（qm/pvesh 在宿主本地执行不过 ACL）。
- 构建机：`lan`（默认）/`nat` 两模式，防火墙默认关闭（用户拍板，显式例外）；专用非管理员账户、`authorized_keys`、固定 host key、`C:\ci\runs\<runId>` 独立目录、串行、超时 20 分钟、无 PVE 凭据。
- 安全硬约束（spec §25）：快照解包拒绝 `..`/绝对路径/symlink、有上限、上传即校验；两个摘要分开（`tar_sha` 寻址、`content_sha` 身份）；标识符先过 schema 再拼路径；会话 12h + 空闲 2h + 撤销 + CSRF；PAT 90 天 + 吊销；审计只插入（trigger 禁改删）；账本/事件写失败不得执行破坏性操作；归档落盘前脱敏。
- 重试预算：仅 `build_infra_failed` 可重试，最多 2 次、退避 30s/2m；`build_failed`/`test_failed` 永不重试。
- 核心（`internal/`、`cmd/`）不得出现内网 IP、绝对 home 路径、用户名、公司名、项目名；`C:\ci\` 与 `testdata/` 属白名单。
- 每任务先写失败测试、看它失败、再实现；`go test ./...` 全绿；禁止改断言/跳步/改账本换绿。

## Review Focus

1. **畸形源码快照**（`..`、绝对路径、symlink、炸弹、清单不符、跨项目引用）→ Task 3。
2. **写不进去**（SQLite 异常、事件写失败、账本木栅栏）→ Task 1/6/7 断言不 clone/destroy。
3. **关键点死掉**（candidate 后崩溃、已 clone 未记事件、kill -9、重启）→ Task 7。
4. **产物不可信**（残缺、哈希不符、编译失败被当 infra）→ Task 4/6。
5. **越权**（他人 run 读/日志/取消/成员/快照复用）→ Task 2/8。

---

## Task 0: 前置（LXC / 网络 / 宿主 wrapper / 构建机 / 割接）

**Files:**
- Create: `deploy/pve-host/pve-ci-host`（root 侧 wrapper）、`deploy/lxc/README.md`

**Interfaces:**
- Produces: 可运行 LXC；NAT 网关 CT；宿主 wrapper 与 `pve-ci` 用户；Windows CI 账户；停用的 v1 调度。

- [ ] **Step 1: 盘点与前提**
  PVE 必须 `pve-manager/9.3.x`。盘点 900–999 现有 VM、模板 899 保护位、thin 水位、ISO 存储名、镜像挂载点（默认见配置项 `cluster.mirrorRoot`）。记录不可逆动作与回滚。**LXC/网关 CT 指定 900–999 之外 VMID。**

- [ ] **Step 2: 网络**
  LXC 2 vCPU/2 GiB/30 GiB，管理口 `192.0.2.10` + 路由 `198.51.100.0/24 via 192.0.2.11`；`vmbr-ci` 无上行；网关 CT 双网卡，DHCP/DNS 只监听测试口，`ip_forward` + nftables 默认拒绝。验证：测试 VM 拿 DHCP、到网关、出站被拒。

- [ ] **Step 3: 宿主 wrapper 与受限账号**
  写 `deploy/pve-host/pve-ci-host`（root:root 0755）：
  - 只接受固定动词：`thin-water`、`vgs`、`sha256 <path>`、`iso-path <volid>`、`iso-alloc`、`iso-put`（stdin 流写到已分配 volid）、`iso-delete <volid>`（`pvesm free`）、`mirror-put`/`mirror-get`（根由配置传入、校验前缀与 `..`）、`task-status`/`task-log`、`ssh-audit`、`exposure-probe <ip>`（IP 必须在配置的 CI 网段内）。
  - 每个动词自己校验参数（`..`、绝对路径、VMID 900–999、volid 前缀）；不执行任意 shell。
  用户 `pve-ci` 只允许控制器来源地址，`authorized_keys` 里加 `command="/usr/local/sbin/pve-ci-host",no-pty,no-port-forwarding`。验证：能跑 `qm clone/start/stop/destroy`、ISO 写入与删除、mirror 读写；不能读写 899/100、不能改 `/etc/pve`。控制器侧专用 ed25519 key，预置 `known_hosts`。

- [ ] **Step 4: Windows CI 实例**
  `lan`（默认，`windows-build-host` `192.0.2.19:8165`）或 `nat`（独立网段，控制器经网关/端口映射可达；写清拓扑并演练 `lan→nat→lan`）。防火墙默认关闭（显式例外）；收紧时 allowlist。专用非管理员账户（只写 `C:\ci`），公钥入 `authorized_keys`；控制器固定 host key。工具链 Go + Git Bash（`core_perl`/`shasum`）。验证一次完整构建：交叉编译 `examples/hello-win`，PE32+ console，三条 `buildGuards` 全过。**实例未就绪则 Task 12 暂缓。**

- [ ] **Step 5: 割接准备**
  停用 v1 launchd/cron/supervisor；v3 用独立状态目录 `/var/lib/pve-ci` 与独立 HMAC key（key 在状态目录内，见 Task 11）；确认 900–999 无 v1 遗留 VM。记录 v1/v3 key fingerprint 不同。

- [ ] **Step 6: 提交**

```bash
git add deploy/pve-host deploy/lxc/README.md && git commit -m "feat: add pve host wrapper and phase-1 prerequisites"
```

---

## Task 1: SQLite 状态库

**Files:**
- Create: `internal/store/store.go`, `internal/store/schema.sql`, `internal/store/store_test.go`
- Modify: `go.mod`

**Interfaces:**
- Produces:
  ```go
  func Open(path string, opts Options) (*Store, error)          // Options{Now func() time.Time}
  func (s *Store) Migrate(ctx context.Context) error
  type Run struct{ ID, Project, Actor, State, Cluster string; Priority, EffectivePriority int
      PreKey, FullKey, EnvFingerprint, TarSHA, ContentSHA, ConfigSHA, IdempotencyKey, RequestHash string
      CreatedAt, StartedAt, FinishedAt, Deadline time.Time; Epoch int; VerdictJSON []byte }
  func (s *Store) CreateRun(ctx context.Context, p CreateRunParams) (run *Run, created bool, err error) // ErrIdempotencyConflict, ErrDuplicateRun
  func (s *Store) GetRun(ctx context.Context, id string) (*Run, error)                                    // ErrNotFound
  func (s *Store) GetRunByIdempotencyKey(ctx context.Context, actor, project, key string) (*Run, error)
  func (s *Store) TransitionRun(ctx context.Context, id, from, to string, epoch int) (*Run, error)        // ErrStateConflict
  func (s *Store) SetVerdict(ctx context.Context, id string, raw []byte) error
  func (s *Store) NextQueued(ctx context.Context, cluster string, now time.Time) (*Run, error)            // ErrNoSlot
  func (s *Store) AppendEvent(ctx context.Context, ev Event) (int64, error)                               // ErrDuplicateEvent
  func (s *Store) Events(ctx context.Context, runID string, afterSeq int64) ([]Event, error)
  func (s *Store) AllocateVMID(ctx context.Context, cluster, runID string, from, to int) (int, error)
  func (s *Store) ReleaseVMID(ctx context.Context, cluster string, vmid int, runID string) error
  func (s *Store) PutSourceSnapshot(ctx context.Context, p SnapshotRow) error
  func (s *Store) GetSourceSnapshot(ctx context.Context, sha string) (*SnapshotRow, error)
  func (s *Store) PutCIConfig(ctx context.Context, p CIConfigRow) error
  func (s *Store) GetCIConfig(ctx context.Context, project, sha string) (*CIConfigRow, error)
  func (s *Store) PutScheduleFire(ctx context.Context, id, fireUTC, runID string) (existing string, err error)
  type Event struct{ RunID string; Epoch int; Seq int64; Type string; At time.Time; Data []byte }
  type SnapshotRow struct{ SHA, Project, Actor string; Size int64; ContentSHA string; CreatedAt time.Time }
  type CIConfigRow struct{ Project, SHA string; Raw []byte; CreatedAt time.Time }
  ```
- 表：`schema_version`、`runs`、`events`、`leases`、`vmid_alloc`、`users`、`sessions`、`tokens`、`project_members`、`projects`、`clusters`、`ci_configs`、`source_snapshots`、`audit_log`、`schedule_fire`。
- `vmid_alloc` 用**部分唯一索引**：`CREATE UNIQUE INDEX ... ON vmid_alloc(cluster_id, vmid) WHERE state <> 'released'`；释放只改 state，号可复用。
- `audit_log` 加 `BEFORE UPDATE`/`BEFORE DELETE` trigger 直接 `RAISE(ABORT)`。

- [ ] **Step 1: Write the failing test**

```go
func TestRunRoundTripIdempotencyAndVMIDReuse(t *testing.T) {
	s := openTemp(t)
	p := CreateRunParams{ID: "20261216T010203-demo-abcd", Project: "demo", Actor: "a",
		PreKey: "pk", FullKey: "fk", EnvFingerprint: "env1", TarSHA: hex64("a"), ContentSHA: hex64("b"),
		ConfigSHA: hex64("c"), IdempotencyKey: "k1", RequestHash: "rh1", Priority: 1, Cluster: "c1"}
	r, created, err := s.CreateRun(ctx, p)
	if err != nil || !created { t.Fatalf("created=%v err=%v", created, err) }
	again, created2, err := s.CreateRun(ctx, p)
	if err != nil || created2 || again.ID != r.ID { t.Fatalf("same key+hash must replay: %v", err) }
	p.RequestHash = "rh2"
	if _, _, err := s.CreateRun(ctx, p); !errors.Is(err, ErrIdempotencyConflict) { t.Fatalf("diff body: %v", err) }

	v, err := s.AllocateVMID(ctx, "c1", r.ID, 900, 999); if err != nil { t.Fatal(err) }
	if err := s.ReleaseVMID(ctx, "c1", v, r.ID); err != nil { t.Fatal(err) }
	if v2, err := s.AllocateVMID(ctx, "c1", r.ID, 900, 999); err != nil || v2 != v { t.Fatalf("reuse: %d %v", v2, err) }

	if err := s.RawExec("UPDATE audit_log SET result='x'"); err == nil { t.Fatal("audit rows must be immutable") }
}
```

- [ ] **Step 2: Run it; expect failure**

Run: `go test ./internal/store -run TestRunRoundTrip -v`
Expected: FAIL —— `undefined: Open`。

- [ ] **Step 3: Implement**

DSN 设 `_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)`；库文件与 `-wal`/`-shm` 0600。`TransitionRun` 用 `WHERE id=? AND state=? AND epoch=?`。`EffectivePriority = priority + int(wait/time.Hour)`（aging，防饿死）；`NextQueued` 按 `effective_priority DESC, created_at ASC`。

- [ ] **Step 4: Durability tests**

```go
func TestWriteFailuresAreVisible(t *testing.T) { /* 只读目录 Open 失败；AppendEvent 返回错误不吞 */ }
func TestConcurrentAppendUsesBusyTimeout(t *testing.T) { /* 两个 Store 并发写均成功，seq 不重 */ }
```

Run: `go test ./internal/store -v` → PASS。

- [ ] **Step 5: Commit**

```bash
git add internal/store go.mod go.sum && git commit -m "feat: add sqlite store with immutable audit and vmid reuse"
```

---

## Task 2: 账号、角色、会话、令牌与审计

**Files:**
- Create: `internal/auth/auth.go`, `internal/auth/roles.go`, `internal/auth/auth_test.go`, `internal/auth/roles_test.go`
- Modify: `internal/store/store.go`

**Interfaces:**
- Produces:
  ```go
  type Subject struct{ ID, Name, OrgRole, ProjectID, ProjectRole string }
  type Action string // ActReadRun/ActReadLogs/ActSubmit/ActCancelOwn/ActCancelOther/ActPublishConfig/
                     // ActManageMembers/ActManageTokens/ActReap/ActDestroy/ActReadAudit
  func Allowed(orgRole string, a Action) bool
  func ProjectAllowed(projectRole string, a Action) bool   // 本项目内
  func HashPassword(pw string) (string, error)             // PBKDF2-SHA256 ≥600k, 16B salt
  func VerifyPassword(stored, pw string) error
  func NewLocal(st *store.Store, now func() time.Time) *Authenticator
  func (a *Authenticator) CreateUser(ctx, name, pw, orgRole string) (string, error)
  func (a *Authenticator) Login(ctx, name, pw, ua, ip string) (sessionToken string, err error) // ErrLocked, ErrBadCredentials
  func (a *Authenticator) Authenticate(ctx, sessionToken, bearer string) (*Subject, error)     // ErrUnauthenticated
  func (a *Authenticator) Logout(ctx, sessionToken string) error
  func (a *Authenticator) CreateToken(ctx, s *Subject, projectID, role string, ttl time.Duration) (id, plain string, err error)
  func (a *Authenticator) RevokeToken(ctx, id string) error
  func (a *Authenticator) Audit(ctx, actor, action, target, result string, detail map[string]any) error
  ```
- 会话：库里只存 `sha256(token)`；12h 绝对 + 2h 空闲，请求滑动；改密/禁用/角色变更删全部会话。
- Cookie 由 HTTP 层设置：`HttpOnly; Secure; SameSite=Strict`；写操作另要求 `X-CSRF-Token`（与会话绑定的随机值，登录时下发）。
- 令牌 32 字节随机，只存 hash，90 天过期，可吊销。
- 登录限流前置（每 IP 10/min），失败 5 次锁 5 分钟（账号维度），每次失败写审计。

- [ ] **Step 1: Write the failing tests**

```go
func TestSessionLifecycleAndCSRF(t *testing.T) {
	a, clk := newAuth(t)
	tok, err := a.Login(ctx, "admin", "pw", "ua", "192.0.2.5"); if err != nil { t.Fatal(err) }
	if _, err := a.Authenticate(ctx, tok, ""); err != nil { t.Fatal(err) }
	clk.Advance(13 * time.Hour)
	if _, err := a.Authenticate(ctx, tok, ""); !errors.Is(err, ErrUnauthenticated) { t.Fatal("absolute expiry") }
}
func TestIdleExpirySlides(t *testing.T) {
	// 1h 内有请求 -> 仍有效；空闲 3h -> 失效
}
func TestDisableUserRevokesSessions(t *testing.T) { /* 禁用后旧 session 401 */ }
func TestTokenExpiryAndRevoke(t *testing.T) { /* 过期 401；revoke 后 401；明文只返回一次 */ }
func TestLoginLockoutAndAudit(t *testing.T) {
	// 5 次错误密码 -> ErrLocked；audit_log 至少 5 行失败记录
}
func TestRoleMatrix(t *testing.T) {
	// org: viewer/runner/admin × 11 Action 表驱动
	// project: viewer/runner/maintainer/admin 表驱动（本项目内）
}
```

- [ ] **Step 2: Run; expect failure**

Run: `go test ./internal/auth -v`
Expected: FAIL —— `undefined: NewLocal`。

- [ ] **Step 3: Implement**（审计点：登录成功/失败、401/403、令牌签发/吊销、改密、成员变更、配置发布、集群注册、取消、reap/destroy）

- [ ] **Step 4: Run; expect PASS**

Run: `go test ./internal/auth -v`

- [ ] **Step 5: Commit**

```bash
git add internal/auth internal/store && git commit -m "feat: add local auth with sessions, csrf, scoped tokens and audit"
```

---

## Task 3: 源码快照（上传即校验 + 安全解包）

**Files:**
- Create: `internal/source/source.go`, `internal/source/unpack.go`, `internal/source/unpack_test.go`, `internal/source/source_test.go`

**Interfaces:**
- Produces:
  ```go
  func NewStore(root string, st *store.Store) *Store
  func (s *Store) Save(ctx, project, actor string, r io.Reader, maxBytes int64) (*store.SnapshotRow, error) // ErrTooLarge
  func (s *Store) Open(ctx, tarSHA string) (*os.File, error)
  func (s *Store) Owner(ctx, tarSHA string) (string, error)

  type Limits struct{ MaxEntryBytes, MaxTotalBytes int64; MaxEntries int }
  func DefaultLimits() Limits // 64MiB / 512MiB / 20000
  type Manifest struct{ Files map[string]string; TotalBytes int64 }
  func Validate(archivePath string, lim Limits) (*Manifest, error)                 // 上传时校验，不落工作树
  func Unpack(archivePath, dst, wantTarSHA string, lim Limits) (*Manifest, error)  // 运行时解包
  var ErrPathEscape, ErrUnsupportedEntry, ErrArchiveTooLarge, ErrTarSHAMismatch error
  ```
- 两个摘要：`tar_sha`（tar 字节 sha256，用于寻址与去重）与 `content_sha`（`Manifest` 规范化序列化的 sha256，用于身份/缓存键）。`Unpack` 只校验 `tar_sha`，返回 `Manifest`；`content_sha` 由 caller 计算。

- [ ] **Step 1: Write the failing tests**

```go
func TestValidateRejectsEscapesAndLinks(t *testing.T) {
	cases := []struct{ name string; want error }{
		{"a/../../evil", ErrPathEscape}, {"../evil", ErrPathEscape}, {"/abs", ErrPathEscape},
	}
	for _, c := range cases {
		if _, err := Validate(mkTar(t, tarSpec{name: c.name, typ: tar.TypeReg, data: "x"}), DefaultLimits()); !errors.Is(err, c.want) {
			t.Fatalf("%s: %v", c.name, err)
		}
	}
	if _, err := Validate(mkTar(t, tarSpec{name: "link", typ: tar.TypeSymlink, link: "/etc/passwd"}), DefaultLimits()); !errors.Is(err, ErrUnsupportedEntry) {
		t.Fatal("symlink must be rejected")
	}
}
func TestValidateEnforcesLimits(t *testing.T) {
	lim := Limits{MaxEntryBytes: 1 << 20, MaxTotalBytes: 1 << 20, MaxEntries: 2}
	if _, err := Validate(mkTarN(t, 3), lim); !errors.Is(err, ErrArchiveTooLarge) { t.Fatal("entries") }
}
func TestUnpackVerifiesTarSHAAndCleansOnFailure(t *testing.T) {
	// wantTarSHA 不匹配 -> ErrTarSHAMismatch；dst 不残留
}
func TestUnpackManifestIsStable(t *testing.T) {
	// 同内容两次解包 -> Manifest 规范化序列化 sha 相同（content_sha 可复现）
}
```

- [ ] **Step 2: Run; expect failure** → `undefined: Validate`。

- [ ] **Step 3: Implement**

`Validate` 只读 tar、不落盘；`Unpack` 写临时目录，全部通过后 rename；条目只允许 `TypeReg`/`TypeDir`；单条目/总量/条目数上限；`filepath.Clean` + `Rel` 判前缀；拒绝 `..`、绝对路径、setuid 位。`Save` 流式写临时文件 + 计 sha，超限删临时文件，成功后原子 rename 到 `sources/<tar_sha>/source.tar`，并写 `source_snapshots`。

- [ ] **Step 4: Upload-time validation test**

```go
func TestSaveValidatesArchive(t *testing.T) {
	// 含 ../ 的 tar 上传 -> ErrPathEscape，不落 sources/，不写 DB
}
```

Run: `go test ./internal/source -v` → PASS。

- [ ] **Step 5: Commit**

```bash
git add internal/source && git commit -m "feat: add validated source snapshots with safe unpack"
```

---

## Task 4: 构建后端（local / windows-ci）

**Files:**
- Create: `internal/buildbackend/backend.go`, `internal/buildbackend/local.go`, `internal/buildbackend/windows.go`, `internal/buildbackend/*_test.go`

**Interfaces:**
- Produces:
  ```go
  type Request struct{ RunID, Project, SourceDir, CIJSON string; Env map[string]string; Timeout time.Duration }
  type Result struct{ ProductsDir, ManifestPath, LogPath, EnvFingerprint string }
  type Backend interface{ Name() string; Build(ctx, Request) (Result, error); EnvFingerprint(ctx) (string, error) }
  var ErrBuildFailed, ErrBuildInfra error
  type WindowsCIConfig struct{ Host string; Port int; User, RemoteRoot, IdentityFile, KnownHosts string
      NetworkMode, FirewallMode string; AllowRemoteLogin bool; BuildTimeout time.Duration }
  func NewLocal(workRoot string, allowUntrusted bool) Backend // allowUntrusted=false 时拒绝跑构建，除非显式开启
  func NewWindowsCI(cfg WindowsCIConfig) Backend
  func newWindowsCI(cfg WindowsCIConfig, exec ExecFn) Backend
  ```
- `local` 与控制器同用户：默认只允许显式 `--allow-local-build`；风险写进 Task 4 的 error message 与 SECURITY（Task 13）。

- [ ] **Step 1: Write the failing tests**

```go
func TestWindowsBuildSuccessChecksProducts(t *testing.T) {
	// fake: 构建输出 + 两个产物 sha；断言 Result.ProductsDir 里文件存在且 sha 匹配、远端目录被清
}
func TestWindowsBuildClassifies(t *testing.T) {
	// exit!=0 -> ErrBuildFailed；ssh 超时/传输失败 -> ErrBuildInfra；二者 errors.Is 互不命中
}
func TestWindowsBuildRejectsInjection(t *testing.T) {
	// RunID "a;b" / "a&&b" -> 错误且 fake 未执行任何命令
}
func TestWindowsBuildSerializes(t *testing.T) {
	// 两个并发 Build 区间不重叠
}
```

- [ ] **Step 2: Run; expect failure** → `undefined: newWindowsCI`。

- [ ] **Step 3: Implement**

`local`：独立 WorkDir，`bash -c` 跑 build 步骤，环境白名单（`PATH`、`GO*`、项目 `env`），不继承全量 `os.Environ()`；默认拒绝（`ErrBuildFailed` 附原因"local build requires --allow-local-build"）。`windows-ci`：源码 tar 经 wrapper/scp 到 `RemoteRoot/<runId>` → 固定 Git Bash 入口 → 逐文件 sha256 对账 → 产物回传 → 清理；参数白名单、变量 stdin、无 shell 拼接；超时后用远端 `taskkill /T` 杀进程树并清目录。`EnvFingerprint` = 远端 `go version` + Git Bash 版本。

- [ ] **Step 4: Retry budget test**

```go
func TestInfraFailureRetryBudget(t *testing.T) {
	// 连续 ErrBuildInfra：3 次后不再重试（2 次重试），退避 30s/2m 由注入时钟断言
}
```

Run: `go test ./internal/buildbackend -v` → PASS。

- [ ] **Step 5: Commit**

```bash
git add internal/buildbackend && git commit -m "feat: add build backends with fingerprint, classification and retry budget"
```

---

## Task 5: 宿主受限通道、平台化 ISO 与 preflight

**Files:**
- Create: `internal/pvetransport/wrapper.go`, `internal/pvetransport/wrapper_test.go`, `internal/staging/linux.go`, `internal/staging/builder_test.go`
- Modify: `internal/pvetransport/ssh.go`（宿主脚本改走 wrapper 动词）、`internal/staging/iso.go`、`internal/preflight/preflight.go`、`internal/config/config.go`（mirrorRoot/identity/knownHosts）

**Interfaces:**
- Produces:
  ```go
  // transport 内部：所有宿主操作 -> `sudo pve-ci-host <verb>`，变量走 stdin
  func (t *SSHTransport) HostVerb(ctx context.Context, verb string, args map[string]string, stdin []byte) ([]byte, error)
  // staging
  type ISOBuilder func(srcDir, outPath string) error          // 现有类型保持不变
  func LinuxBuilder() ISOBuilder                               // xorriso -udf -joliet
  func HdiutilBuilder(srcDir, outPath string) error            // 现有签名保持不变
  func DefaultBuilder() ISOBuilder                             // runtime.GOOS 选择
  func CheckBuildChain(lookup func(string) (string, error), goos string) Item
  ```

- [ ] **Step 1: Write the failing tests**

```go
func TestHostVerbWhitelist(t *testing.T) {
	// 未知动词 -> ErrTokenInvalid；参数含 ".."/绝对路径 -> ErrTokenInvalid；命令 argv 里只有 sudo pve-ci-host <verb>
}
func TestDefaultBuilderByPlatform(t *testing.T) {
	if runtime.GOOS == "linux" { if DefaultBuilder() == nil { t.Fatal("linux builder") } }
}
func TestCheckBuildChainPerPlatform(t *testing.T) {
	// linux: go/bash/xorriso 即可 ok；不要求 hdiutil/go-winres/python3
}
```

- [ ] **Step 2: Run; expect failure** → `undefined: HostVerb` / `DefaultBuilder`。

- [ ] **Step 3: Implement**

把 `scriptDefs` 的宿主脚本替换为 wrapper 动词调用（`sha256`/`iso-path`/`iso-alloc`/`iso-put`/`iso-delete`/`mirror-put`/`mirror-get`/`task-status`/`task-log`/`ssh-audit`/`exposure-probe`/`thin-water`/`vgs`）；镜像根来自 `config.cluster.mirrorRoot`；ISO 上传走 `iso-put`（不再 scp 直写宿主目录）；SSH/scp argv 统一带 `-i <identityFile> -o IdentitiesOnly=yes -o StrictHostKeyChecking=yes -o UserKnownHostsFile=<knownHosts>`。preflight 校验 key fingerprint 与配置一致、状态目录可写。

- [ ] **Step 4: Commit**

```bash
git add internal/pvetransport internal/staging internal/preflight internal/config \
  && git commit -m "feat: route host operations through the pve-ci-host wrapper"
```

---

## Task 6: verdict/cliexit 扩展、脱敏与 runner 抽取

**Files:**
- Create: `internal/runner/runner.go`, `internal/runner/runner_test.go`
- Move: `cmd/pve-ci/products.go` → `internal/pipeline/products.go`；`slugFromProject/makeRunID` 及测试 → `internal/runner`
- Modify: `internal/verdict/verdict.go`（失败类闭集）、`internal/cliexit/cliexit.go`（映射）、`internal/archive/redact.go`（规则）、`internal/pipeline/run.go`、`cmd/pve-ci/run_cmd.go`

**Interfaces:**
- Produces:
  ```go
  // verdict 新增：BuildFailed, BuildInfraFailed, QueueRefused, ConfigInvalid, Internal
  // cliexit：build_failed->10, build_infra_failed->20, queue_refused->22, config_invalid->30, internal->40（与现有码不冲突）
  type Request struct{ RunID, Project, SourceDir, CIJSONPath string; VMID int; Flags pipeline.RunOptions }
  type Deps struct{ T pvetransport.Transport; L *ledger.Ledger; Cache *pipeline.Cache; StateDir string
      Cfg *config.Config; Backend buildbackend.Backend; Now func() time.Time; Loc *time.Location; Emit io.Writer }
  func New(d Deps) *Runner
  func (r *Runner) Run(ctx, Request) (Result, error)
  ```

- [ ] **Step 1: Write the failing tests**

```go
func TestVerdictFailureClassesAndExitCodes(t *testing.T) {
	for _, c := range []struct{ class string; code int }{
		{verdict.BuildFailed, 10}, {verdict.BuildInfraFailed, 20}, {verdict.QueueRefused, 22},
		{verdict.ConfigInvalid, 30}, {verdict.Internal, 40},
	} { if cliexit.Code(c.class) != c.code { t.Fatalf("%s -> %d", c.class, cliexit.Code(c.class)) } }
}
func TestRedactCoversPVETokensAndPrivateKeys(t *testing.T) {
	in := "PVEAPIToken=root@pam!ci=secret Authorization: Bearer abc -----BEGIN OPENSSH PRIVATE KEY-----"
	if out := string(archive.Redact([]byte(in))); strings.Contains(out, "secret") || strings.Contains(out, "abc") {
		t.Fatalf("leaked: %q", out)
	}
}
func TestRunnerOverridesRepoDirAndVMID(t *testing.T) { /* SourceDir 覆盖；clone VMID == 注入值 */ }
func TestLedgerAppendFailureStopsDestructiveOps(t *testing.T) { /* Append 错误 -> 未调用 QmDestroy，非绿 */ }
func TestRunnerWorksWithoutGit(t *testing.T) { /* 无 .git：source_digest 用文件清单 */ }
func TestTeardownDestroysBeforeISODelete(t *testing.T) { /* ISO 删除失败仍 destroy，两段都有事件 */ }
func TestArchiveIsRedactedBeforeWrite(t *testing.T) { /* 落盘内容不含 token */ }
```

- [ ] **Step 2: Run; expect failure** → `undefined: verdict.BuildFailed`。

- [ ] **Step 3: Implement**

扩展 verdict/cliexit（表驱动，更新 `verdict_test`/`cliexit_test`）；扩 redact（`PVEAPIToken`、`Bearer`、私钥块、64 hex、IPv6）；归档写盘前脱敏（读回层统一处理），`logs` 读路径保持脱敏；`Deps.Backend` 用于 build 与 `EnvFingerprint`；`SourceDir` 覆盖 `RepoDir`；`AllocateVMID` 注入；破坏性阶段 ledger 失败即中止；teardown 先 destroy 证明再删 ISO；`FileReadAll` 上限 64 MiB/文件、512 MiB/run。

- [ ] **Step 4: Run affected suites**

Run: `go test ./internal/runner ./internal/pipeline ./internal/verdict ./internal/cliexit ./cmd/pve-ci -v`
Expected: PASS（`TestBuildFailureCarriesReason` 按新闭集更新，属语义修订）。

- [ ] **Step 5: Commit**

```bash
git add internal/runner internal/pipeline internal/verdict internal/cliexit internal/archive cmd/pve-ci \
  && git commit -m "feat: extend failure classes, redact at write and extract runner"
```

---

## Task 7: 队列、worker、VMID、合并、reconcile 与 reaper

**Files:**
- Create: `internal/worker/worker.go`, `queue.go`, `vmid.go`, `coalesce.go`, `reconcile.go`, `reap.go`, `worker_test.go`
- Modify: `cmd/pve-ci/main.go`

**Interfaces:**
- Produces:
  ```go
  type Config struct{ Cluster string; Interval, ReconcileInterval, RunDeadline, StopGrace time.Duration }
  type Outcome struct{ RunID, State string; Verdict []byte }
  type Report struct{ Aborted, Reaped, OrphanISOs []string }
  type Action struct{ VMID int; Kind, Reason string }
  func New(st *store.Store, r *runner.Runner, t pvetransport.Transport, b buildbackend.Backend, cfg Config) *Worker
  func (w *Worker) Run(ctx) error
  func (w *Worker) RunOnce(ctx) (Outcome, error)
  func (w *Worker) Reconcile(ctx) (Report, error)
  func (w *Worker) Reap(ctx, dryRun bool) ([]Action, error)
  ```
- 合并：同 `project+content_sha+config_sha` 且有 leader 在跑 → 新 run `attached`，拿 leader verdict；不同内容各自排队。
- 重启判据：进程内记录 `instance_id` 与启动时间；`building` 且 lease 属于本实例的上一代 → 该 owner 已死 → 标 `aborted`（不 clone、不补绿），残留 VM 交给 Reconcile/Reap。

- [ ] **Step 1: Write the failing tests**

```go
func TestVMIDReleasedWhenCloneFails(t *testing.T) { /* clone 失败 -> 释放，下次能复用 */ }
func TestVMIDChecksPVEBeforeAllocate(t *testing.T) { /* PVE 已有 907 而 DB 空 -> 跳过 907 */ }
func TestRestartAbortsBuildingRunWithoutDuplicateVM(t *testing.T) { /* 不 clone、终态 aborted */ }
func TestCandidateGreenCrashIsNotCompleted(t *testing.T) { /* candidate 落盘后杀 -> aborted，不 passed */ }
func TestCoalesceSameContentAttaches(t *testing.T) { /* 一次 runner 调用，两个 run */ }
func TestDifferentContentQueues(t *testing.T) { /* 两个 run 串行 */ }
func TestReapOnlyHmacMarkedVMs(t *testing.T) { /* 无标记/坏 HMAC 不销毁 */ }
func TestEffectivePriorityAging(t *testing.T) { /* 等 1h 提升 1 级，最终被选中 */ }
```

- [ ] **Step 2: Run; expect failure** → `undefined: New`。

- [ ] **Step 3: Implement**（含 server 启动接线、启动时 Reconcile、SIGTERM 先 cancel 再等 StopGrace）

- [ ] **Step 4: Run** `go test ./internal/worker -v` → PASS。

- [ ] **Step 5: Commit**

```bash
git add internal/worker cmd/pve-ci && git commit -m "feat: add queue, worker, coalescing, reconcile and reap"
```

---

## Task 8: HTTP API 与客户端 CLI

**Files:**
- Create: `internal/server/server.go`, `handlers_runs.go`, `handlers_source.go`, `handlers_admin.go`, `server_test.go`
- Create: `internal/client/client.go`, `client_test.go`；`cmd/pve-ci/client_cmd.go`
- Modify: `cmd/pve-ci/main.go`

**Interfaces:**
- Produces 路由：`/healthz`、`/v1/login|logout`、`/v1/source-snapshots`、`/v1/runs`（提交）、`/v1/runs/{id}`、`/wait`、`/events`、`/logs/{step}`、`/artifacts/{name}`、`/cancel`、`/v1/projects`（POST/GET）、`/v1/projects/{id}/members`、`/v1/projects/{id}/ci-configs`、`/v1/clusters`（POST/GET）、`/v1/capacity`、`/v1/audit`。
- 客户端命令：`pve-ci login`、`project create`、`cluster add`、`config publish`、`snapshot upload`、`run submit|wait|logs|artifacts`、`token create|revoke|list`。

- [ ] **Step 1: Write the failing tests**

```go
func TestSubmitContract(t *testing.T) {
	// 缺 Idempotency-Key -> 400；同键同 body -> 同一 runId；同键不同 body -> 409；跨项目快照 -> 403
}
func TestReadEndpointsAreProjectScoped(t *testing.T) {
	// 项目 B runner 读 A 的 run/logs/members -> 403；本项目 viewer 读 -> 200
}
func TestArtifactsReportOriginalSHAAndRedactBody(t *testing.T) {
	// 响应头 X-Archive-SHA256 == 封存原文 sha；body 不含 token
}
func TestCancelOthersRunForbidden(t *testing.T) { /* 403 且状态不变 */ }
func TestLoginSetsSecureCookieAndCSRF(t *testing.T) {
	// Set-Cookie 含 HttpOnly/Secure/SameSite=Strict；无 CSRF 头的写请求 -> 403
}
func TestSourceQuotaExceeded(t *testing.T) { /* 507 且不落盘 */ }
```

- [ ] **Step 2: Run; expect failure** → `undefined: New`。

- [ ] **Step 3: Implement**（中间件：请求 ID → 限流（登录独立）→ 认证 → 项目成员/角色 → CSRF → handler；错误体闭集；所有写操作审计；出口统一脱敏）

- [ ] **Step 4: Client test**

```go
func TestClientPackExcludesBinAndSecrets(t *testing.T) { /* 打包排除 bin/、*local*.json、私钥 */ }
```

Run: `go test ./internal/server ./internal/client -v` → PASS。

- [ ] **Step 5: Commit**

```bash
git add internal/server internal/client cmd/pve-ci && git commit -m "feat: add http api and client cli with scoped auth and csrf"
```

---

## Task 9: 调度器、日志轮转与归档 GC

**Files:**
- Create: `internal/scheduler/scheduler.go`, `scheduler_test.go`, `internal/logging/rotate.go`, `rotate_test.go`, `internal/archive/gc.go`, `gc_test.go`

**Interfaces:**
- Produces:
  ```go
  type Schedule struct{ ID, Project, Cron, SourceTarSHA, ConfigSHA string; Mode string /* once|skip|catch_up */ }
  func New(st *store.Store, submit func(ctx, SubmitParams) (*store.Run, error), loc *time.Location) *Scheduler
  func (s *Scheduler) Add(Schedule) error
  func (s *Scheduler) Next(now time.Time) ([]RunPlan, error)
  func (s *Scheduler) Fire(ctx, RunPlan) (*store.Run, error)
  type SubmitParams struct{ Project, Actor, TarSHA, ConfigSHA, IdempotencyKey, RequestHash string; Priority int }
  type RunPlan struct{ ScheduleID string; FireUTC time.Time; Params SubmitParams }
  func Open(path string, maxBytes int64, maxFiles int) (*Writer, error)
  func Collect(dir string, retain time.Duration, now time.Time, referenced map[string]bool) ([]string, error)
  ```

- [ ] **Step 1: Write the failing tests**

```go
func TestScheduleModes(t *testing.T) { /* once 不补；skip 错过即丢；catch_up 只补 1 次 */ }
func TestFireIsIdempotent(t *testing.T) { /* 同 fireUTC -> 同一 run */ }
func TestFireUsesSubmitPath(t *testing.T) { /* 走 submit 回调（审计/配额），不直接调 worker */ }
func TestRotation(t *testing.T) { /* 超 maxBytes 轮转；maxFiles 外删除；压缩可读 */ }
func TestGCKeepsReferencedRunLogs(t *testing.T) { /* 超保留期的成功归档删除；被引用/失败现场保留 */ }
```

- [ ] **Step 2: Run; expect failure** → `undefined: New`。

- [ ] **Step 3: Implement**（`Fire` 复用提交函数；源固定为绑定的 `SourceTarSHA`；GC 按保留期 30 天 + 磁盘水位，最旧成功归档优先，引用中的 `steps/*.log` 不删）

- [ ] **Step 4: Run** → PASS。

- [ ] **Step 5: Commit**

```bash
git add internal/scheduler internal/logging internal/archive && git commit -m "feat: add scheduler, rotation and archive gc"
```

---

## Task 10: 内嵌只读 UI

**Files:**
- Create: `web/index.html`, `web/static/app.css`, `web/embed.go`, `internal/server/ui.go`, `internal/server/ui_test.go`

- [ ] **Step 1: Write the failing test**

```go
func TestIndexAndStaticRequireAuth(t *testing.T) {
	// 未登录 GET / -> 302；登录后 200 且含 run 行；未登录 GET /static/app.css -> 302
}
```

- [ ] **Step 2: Run; expect failure** → 路由未定义。

- [ ] **Step 3: Implement**（`//go:embed index.html static/*`；日志尾部与容量取 Task 8 接口）

- [ ] **Step 4: Commit**

```bash
git add web internal/server && git commit -m "feat: add embedded read-only ui behind login"
```

---

## Task 11: 配置 schema、LXC 部署、备份、升级

**Files:**
- Create: `deploy/lxc/pve-ci.service`, `pve-ci-backup.service`, `pve-ci-backup.timer`, `config.example.json`, `install.md`, `backup.sh`, `tls.sh`
- Modify: `internal/config/config.go`, `config_test.go`, `cmd/pve-ci/main.go`（`server migrate`）, `.gitignore`

**Interfaces:**
- Produces：新配置 schema（`addr/stateDir/tls/cluster.{id,host,port,user,identityFile,knownHosts,template,vmidStart,vmidEnd,storage,mirrorRoot,backupWindow,timezone}/windowsCI/auth/archiveRetentionDays/buildRetry`）；`pve-ci server migrate`；systemd unit + 备份 timer。

- [ ] **Step 1: Write the failing test**

```go
func TestConfigExampleMatchesSchema(t *testing.T) {
	cfg, err := config.Load("../../deploy/lxc/config.example.json")
	if err != nil { t.Fatal(err) }
	if cfg.StateDir == "" || cfg.Cluster.ID == "" { t.Fatal("required fields") }
	if _, err := config.Load("../../deploy/lxc/config.example.json.unknown"); err == nil { t.Fatal("unknown fields must fail") }
}
```

- [ ] **Step 2: Run; expect failure** → 文件不存在。

- [ ] **Step 3: Implement**

配置改嵌套 schema 并保留 v1 键的迁移读取（旧键一次性转换、写回新格式、有测试）。unit：`User=pve-ci`、`StateDirectory=pve-ci`、`StateDirectoryMode=0700`、`Environment=PVE_CI_STATE_DIR=/var/lib/pve-ci`、`TimeoutStopSec>=StopGrace+teardown`、`RestartSec=10`。HMAC key 放 `$PVE_CI_STATE_DIR/reap-hmac.key`（0600）。备份 timer 每天 `sqlite3 .backup` + 归档/账本/key rsync，保留 30 天，`OnFailure` 写告警。`install.md`：升级（停服→快照→换二进制→`migrate`→起服→健康检查）、回滚、key 恢复演练。`server` 启动校验 `schema_version`，不匹配拒绝启动。

- [ ] **Step 4: migrate + backup drill**

```go
func TestMigrateIsIdempotent(t *testing.T) { /* 两次 migrate 不报错、版本只前进 */ }
```

Run: `go test ./internal/config ./internal/store -run 'TestConfigExample|TestMigrate' -v` → PASS。

- [ ] **Step 5: Commit**

```bash
git add deploy/lxc internal/config internal/store cmd/pve-ci .gitignore \
  && git commit -m "feat: add v3 config schema, lxc units, backup and migrate"
```

---

## Task 12: hello-win 全链路验收

**Files:**
- Create: `deploy/lxc/acceptance-phase1.md`

**Interfaces:**
- Produces: 每条命令 + 原始 JSON + 退出码 + 归档 sha256。

- [ ] **Step 1: 配置与启动**
  CLI 建 project `hello-win`、注册集群、发布 `examples/hello-win/ci.json`（记 `config_sha`）；起 server；HTTP 只监听内网，TLS 内置证书。

- [ ] **Step 2: 正向（固定条件）**
  用 `--no-cache --no-spare` 提交（断言 events 含 clone），记录 `runId`。断言：`status=passed`、`evidence=this-run`、`cleanup.destroyed=true`、`cleanup.isoDeleted=true`、`artifacts` 响应头 `X-Archive-SHA256` == 本地 shasum、body 已脱敏。

- [ ] **Step 3: 负向（每条固定状态码/类别）**

| 场景 | 制造方式 | 期望 |
|---|---|---|
| 真实测试失败 | 配置版本 `-min-build 99999` | `failed`/`test_failed`/exit 10 |
| 构建守卫失败 | 配置版本 `-o bin/other.exe` | `failed`/`build_failed`/exit 10，无 clone 事件 |
| 构建机不可达 | 改错端口 | `build_infra_failed`，重试 2 次后终止 |
| 事件写失败 | 注入 store 写错误 | `internal`/40，无 destroy 调用（qm config 仍在） |
| 上传含 `../` 的 tar | 构造 tar | 400 `path_escape`，无 run、无 VM |
| 引用他项目快照 | 两个项目、两把 token | 403，无 run |
| 跨项目读取 | 同上 | 403 + 审计行 |
| 取消他人 run | runner token | 403，状态不变 |
| 无 CSRF 头的写请求 | 手动 curl | 403 |
| 测试 VM 出站 | guest 访问外网 | 网关拒绝 |
| candidate 后崩 | 测试钩子在 `verdict_candidate` 落盘后 `kill -9` | 重启后 `aborted`，无第二台 VM |
| 同内容并发 | 两个 agent 同 sha | 1 leader + 1 attached，一次 runner |
| 不同内容并发 | 两个 sha | 串行两个 run |

- [ ] **Step 4: 轮转/备份/升级**
  `>50 MiB` 由 `scripts/acceptance/gen-log.sh` 生成；断言轮转份数、压缩可读、保留数。写事务中备份→删状态→恢复→`integrity_check` ok、历史可读、key fingerprint 一致；演练一次升级与回滚。

- [ ] **Step 5: 提交**

```bash
git add deploy/lxc/acceptance-phase1.md && git commit -m "test: record phase-1 acceptance with evidence"
```

---

## Task 13: 通用化与开源收口

**Files:**
- Create: `SECURITY.md`, `CONTRIBUTING.md`, `examples/README.md`, `.github/workflows/ci.yml`, `scripts/audit-generic.sh`
- Modify: `.gitignore`, `CHANGELOG.md`

- [ ] **Step 1: Write the audit script**：扫描 `internal/`、`cmd/` 的内网网段、绝对 home、用户名、公司名、项目名；白名单：`C:\ci\`、`testdata/`、`examples/`、`docs/`、脱敏样本正则字面量。

- [ ] **Step 2: Run it; expect failure**：列出 `internal/ciproj/ciproj_test.go` 等夹具。

- [ ] **Step 3: Fix fixtures + docs**：夹具改占位值（`/tmp/example-project`、`build-host`、`demo`），脱敏样本移入 `testdata/`；SECURITY 写构建机防火墙默认关闭例外、`local` 构建与凭据同用户风险、wrapper 边界；CI 跑 `gofmt -l`、`go vet`、`go test`、audit、`gitleaks`（固定版本安装）。

- [ ] **Step 4: Dual-platform**：`go test ./...` Linux+macOS；`make build`；`dist/pve-ci --version`。

- [ ] **Step 5: Commit**

```bash
git add SECURITY.md CONTRIBUTING.md examples/README.md .github scripts .gitignore CHANGELOG.md \
  && git commit -m "chore: add release gate, security notes and generic audit script"
```