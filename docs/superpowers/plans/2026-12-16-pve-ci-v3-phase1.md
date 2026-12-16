# pve-ci v3 一期实施计划（LXC 单机 · v3.3 评审修订）

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 在 PVE 的 LXC 里跑一个 `pve-ci server` 单进程，用 SQLite + 本地目录提供 API/UI/调度/内嵌 worker，只接 `examples/hello-win` 一个项目，构建经 Windows CI 实例，跑通"提交 → 构建 → 克隆 VM → 测试 → verdict → 销毁 → 归档"全链路，并留下可核对的证据。

**Architecture:** 默认单进程：`server` 提供 HTTP API/UI 与本地账号；`store` 用 SQLite 保存 run/事件/租约/VMID/用户/会话/令牌/审计；`runner` 包装 v1 pipeline；`worker` 在进程内领取 run、分配 VMID、复用 `pvetransport` 与 guest 步骤；`buildbackend` 实现 `local` 与 `windows-ci`；`scheduler` 进程内 cron；日志按大小/天数轮转；进程内 reconcile + reaper。

**Tech Stack:** Go 1.27；`net/http`；`database/sql` + `modernc.org/sqlite`（纯 Go）；现有 `internal/pipeline`、`internal/pvetransport`、`internal/staging`、`internal/guestassets`；SQLite WAL；本地文件归档；systemd。

**Spec:** `docs/superpowers/specs/2026-12-15-pve-ci-v3-architecture-design.md`（§25 为一期硬契约，本计划的测试直接对应其条款）。

## Global Constraints

- 模块路径 `github.com/MisonL/pve-ci`；许可证 Apache-2.0；不引入 CGO。
- 一期只接一个项目（`examples/hello-win`）、一个 PVE 集群、`maxParallel=1`；两个 agent 同源码提交要合并/attach，不同源码排队。
- 不引入 Postgres、对象存储、Redis、K8s、远程 worker、mTLS。
- 部署落点：PVE LXC（unprivileged），管理口 `192.0.2.10` 接 `vmbr0`；测试 VM 走隔离 NAT `vmbr-ci` + `198.51.100.0/24`（网关 CT `192.0.2.11`/`198.51.100.1`，默认无出站）。
- PVE 访问：受限 SSH 用户 + sudo 白名单 + 池内 ACL（spec §16），一期不建 API token。
- Windows CI 构建机：`lan` 模式（默认）、防火墙默认关闭（用户拍板，作为显式例外）、允许远程 SSH/RDP、专用 ed25519 key、每轮独立目录 `C:\ci\runs\<runId>`、串行构建、超时 20 分钟、无 PVE 凭据。
- 安全硬约束（spec §25）：快照解包拒绝 `..`/绝对路径/symlink、有体积与条目上限、解包后重算哈希；标识符先过 schema 再拼路径；会话 12h 绝对过期 + 2h 空闲 + 撤销；PAT 90 天过期 + 可吊销；审计只插入；账本/事件写失败不得执行破坏性操作。
- 核心（`internal/`、`cmd/`）不得出现具体项目名、主机名、内网 IP、绝对本地路径、用户名、盘符、凭据；`C:\ci\` 属 guest 协议常量，白名单例外。
- 每个任务先写失败测试、看它失败、再实现；`go test ./...` 必须全绿；禁止为了让测试绿改断言、跳步或改账本。
- 提交信息用 `feat:`/`fix:`/`docs:`/`test:`/`chore:`；提交前看 `git status` 与 `git diff --cached`。

## Review Focus

五类最容易被忽略、一旦出错就伤到使用者的输入/条件，均已在指定任务的测试里钉住：

1. **恶意或畸形的源码快照**（`..`、绝对路径、symlink、解压炸弹、清单与内容不符、跨项目引用）→ Task 3 的负向测试断言"拒绝且不建 VM"。
2. **存储写不进去**（SQLite 只读/磁盘满、事件写失败、账本木栅栏）→ Task 1 / Task 6 / Task 7 断言"不执行 clone/destroy，判 internal"。
3. **进程在关键点死掉**（candidate 绿后崩溃、已 clone 未写事件、worker 被 kill、server 重启）→ Task 7 断言"不重复建 VM、到期收敛、不把候选绿补成绿"。
4. **构建产物不可信**（构建机返回残缺产物、哈希不符、编译失败被当成 infra 重试）→ Task 4 / Task 6 断言 `build_failed` 与 `build_infra_failed` 不互相冒充，且前者不重试。
5. **跨项目/跨角色越权**（他人 run 的读取、日志、取消、成员列表、快照复用）→ Task 2 / Task 8 断言 403 且状态不变。

---

## Task 0: 一期前置（LXC / 网络 / 受限 SSH / 构建机 / 割接）

**Files:**
- Create: `deploy/lxc/README.md`（人工步骤记录，含版本前提与回滚）

**Interfaces:**
- Produces: 一台可运行的 LXC；`vmbr-ci` 与网关 CT；PVE 受限账号；Windows CI 账号与专用 key；已停用的 v1 调度。

- [ ] **Step 1: 记录版本前提与存量盘点**
  PVE 版本必须是 `pve-manager/9.3.x`（preflight 硬门禁）。盘点 900–999 段现有 VM、模板 899 保护位、thin 水位、ISO 存储名、宿主机日志镜像挂载点（v1 默认 `/mnt/pve-data`，v3 改为配置项）。把盘点结果和不可逆动作清单写进 `deploy/lxc/README.md`。

- [ ] **Step 2: 建 LXC 与网络**
  unprivileged LXC，2 vCPU / 2 GiB / 30 GiB；管理口静态 `192.0.2.10` 接 `vmbr0`，加静态路由 `198.51.100.0/24 via 192.0.2.11`。建无上行网桥 `vmbr-ci`（`198.51.100.0/24`），部署双网卡网关 CT（`192.0.2.11` + `198.51.100.1`），配 DHCP/DNS 与默认拒绝转发（`ip_forward` + nftables 显式配置，PVE 不会自动 NAT）。网关 CT 用最小 capability，dnsmasq 只监听测试口，管理口不开服务。验证：测试 VM 能拿 DHCP、能到网关、访问办公网与互联网被拒。

- [ ] **Step 3: 建 PVE 受限账号（spec §16）**
  专用用户 `pve-ci`，只允许控制器 LXC 来源地址；sudo 白名单只含 transport 实际用到的命令（`qm`、`pvesm`、`lvs`、`journalctl -u pvedaemon`），ISO 清理用 `pvesm free` 而非 `rm`；池 `pve-ci` 收模板 899 与 900–999；角色 `PVECI` 只含 VM.*、`Datastore.Audit/AllocateSpace`、`Sys.Audit`；ACL 作用域 `/pool/pve-ci` 与模板/ISO 存储。验证一次性 VM 的 clone/start/stop/destroy，并显式验证不能改 100/899、不能改 datacenter。控制器生成专用 ed25519 key（不复用个人私钥），预置 `known_hosts`，`BatchMode=yes` + `StrictHostKeyChecking=yes`。

- [ ] **Step 4: 确认 Windows CI 实例**
  两种模式 `lan`（默认，共享开发机 `windows-build-host` `192.0.2.19:8165`）与 `nat`（专用 runner，独立网段；远程登录经管理口/端口映射按需开放）；两种模式防火墙默认关闭（用户拍板，记为显式例外）；需要收紧时切 allowlist，先加规则再启用。用专用非管理员构建账户（只对 `C:\ci` 有写权限），公钥入该账户的 `authorized_keys`；控制器侧固定 host key。工具链至少 Go + Git Bash（`core_perl`/`shasum`），其他工具由项目自备。验证一次完整构建：交叉编译 `examples/hello-win`，产物是 PE32+ console，通过 `ci.json` 的三条 `buildGuards`。写清 `lan → nat` 的切换与回退步骤并演练一次。**实例未就绪则 Task 12 暂缓，其余任务照常做。**

- [ ] **Step 5: 割接准备（spec §25.7）**
  停用 v1 的 launchd/cron 任务与 supervisor；为 v3 准备独立状态目录 `/var/lib/pve-ci` 与独立 HMAC key；确认 900–999 无 v1 遗留 VM。**v1 与 v3 不得共享状态目录或同一把 key**——旧 reap 会把 v3 正在跑的 VM 当孤儿销毁。

- [ ] **Step 6: 提交**

```bash
git add deploy/lxc/README.md && git commit -m "docs: record phase-1 prerequisites and cutover checklist"
```

---

## Task 1: SQLite 状态库

**Files:**
- Create: `internal/store/store.go`, `internal/store/schema.sql`, `internal/store/store_test.go`
- Modify: `go.mod`（加 `modernc.org/sqlite`）

**Interfaces:**
- Produces:
  ```go
  type Options struct{ Now func() time.Time }
  func Open(path string, opts Options) (*Store, error)
  func (s *Store) Close() error
  func (s *Store) Migrate(ctx context.Context) error   // schema_version 表

  type Run struct {
      ID, Project, Actor, State string
      Priority                  int
      PreKey, FullKey, EnvFingerprint string
      SourceSHA, ConfigSHA, IdempotencyKey, RequestHash string
      CreatedAt, StartedAt, FinishedAt, Deadline time.Time
      Epoch                                    int
      VerdictJSON                              []byte
  }
  type CreateRunParams struct{ ID, Project, Actor, PreKey, FullKey, EnvFingerprint, SourceSHA, ConfigSHA, IdempotencyKey, RequestHash string; Priority int; Deadline time.Time }
  func (s *Store) CreateRun(ctx context.Context, p CreateRunParams) (*Run, error)   // ErrIdempotencyConflict
  func (s *Store) GetRun(ctx context.Context, id string) (*Run, error)              // ErrNotFound
  func (s *Store) TransitionRun(ctx context.Context, id string, from, to string, epoch int) (*Run, error) // ErrStateConflict
  func (s *Store) SetVerdict(ctx context.Context, id string, raw []byte) error
  func (s *Store) NextQueued(ctx context.Context, cluster string, now time.Time) (*Run, error) // ErrNoSlot
  func (s *Store) AppendEvent(ctx context.Context, ev Event) (int64, error)          // ErrDuplicateEvent
  func (s *Store) Events(ctx context.Context, runID string, afterSeq int64) ([]Event, error)
  ```
- 表：`schema_version`、`runs`、`events`、`leases`、`vmid_alloc(cluster_id, vmid, run_id, state, epoch, UNIQUE(cluster_id,vmid))`、`users`、`sessions`、`tokens`、`project_members`、`projects`、`clusters`、`ci_configs`、`source_snapshots`、`audit_log`、`schedule_fire`。

- [ ] **Step 1: Write the failing test**

```go
func TestRunRoundTripAndConstraints(t *testing.T) {
	s := openTemp(t)
	p := CreateRunParams{ID: "20261216T010203-hello-abcd", Project: "hello-win", Actor: "agent-a",
		PreKey: "pk", FullKey: "fk", EnvFingerprint: "env1", SourceSHA: strings.Repeat("a", 64),
		ConfigSHA: strings.Repeat("b", 64), IdempotencyKey: "k1", RequestHash: "rh1", Priority: 1}
	r, err := s.CreateRun(context.Background(), p)
	if err != nil { t.Fatal(err) }
	got, err := s.GetRun(context.Background(), r.ID)
	if err != nil { t.Fatal(err) }
	if got.Priority != 1 || got.EnvFingerprint != "env1" || got.ConfigSHA != p.ConfigSHA || got.Epoch != 1 {
		t.Fatalf("roundtrip lost fields: %+v", got)
	}
	if _, err := s.CreateRun(context.Background(), p); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("dup idempotency key: %v", err)
	}
	if _, err := s.TransitionRun(context.Background(), r.ID, "running", "passed", 1); !errors.Is(err, ErrStateConflict) {
		t.Fatalf("wrong from-state must conflict: %v", err)
	}
	ev := Event{RunID: r.ID, Epoch: 1, Seq: 1, Type: "run_created"}
	if _, err := s.AppendEvent(context.Background(), ev); err != nil { t.Fatal(err) }
	if _, err := s.AppendEvent(context.Background(), ev); !errors.Is(err, ErrDuplicateEvent) {
		t.Fatalf("dup event must fail: %v", err)
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/store -run TestRunRoundTripAndConstraints -v`
Expected: FAIL —— `undefined: Open`（编译失败即视为红）。

- [ ] **Step 3: Implement schema + Open/Migrate + the methods above**

`Open` 用 DSN 设 `_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)`（只在 DSN 设，避免只作用于单连接）。建库后把 db 与 `-wal`/`-shm` 设为 0600。`TransitionRun` 用 `UPDATE runs SET state=?, epoch=epoch+1 WHERE id=? AND state=? AND epoch=?`，`RowsAffected=0` 返回 `ErrStateConflict`。`NextQueued` 按 `priority DESC, created_at ASC` 选 `queued` 且租约未占用的行。

- [ ] **Step 4: Add durability tests**

```go
func TestWriteFailuresAreVisible(t *testing.T) {
	// 只读/不可写路径打开 -> Open 返回错误，不静默降级
	// AppendEvent 在只读 DB 上返回错误，不得吞掉
}
func TestConcurrentAppendUsesBusyTimeout(t *testing.T) {
	// 两个 *Store 同时写，均成功；事件 seq 不重复
}
```

Run: `go test ./internal/store -v` → PASS。

- [ ] **Step 5: Commit**

```bash
git add internal/store go.mod go.sum && git commit -m "feat: add sqlite store with runs, events, leases and vmid allocation"
```

---

## Task 2: 账号、角色、会话、令牌与审计

**Files:**
- Create: `internal/auth/auth.go`, `internal/auth/auth_test.go`, `internal/auth/roles.go`, `internal/auth/roles_test.go`
- Modify: `internal/store/store.go`（users/sessions/tokens/project_members/audit_log 的读写）

**Interfaces:**
- Consumes: `store.Open`。
- Produces:
  ```go
  type Subject struct{ ID, Name, OrgRole, ProjectID, ProjectRole string }
  type Action string
  const ( ActReadRun Action = "read_run"; ActReadLogs Action = "read_logs"; ActSubmit Action = "submit_run"
          ActCancelOwn Action = "cancel_own"; ActCancelOther Action = "cancel_other"; ActPublishConfig Action = "publish_config"
          ActManageMembers Action = "manage_members"; ActManageTokens Action = "manage_tokens"
          ActReap Action = "reap"; ActDestroy Action = "destroy"; ActReadAudit Action = "read_audit" )
  func Allowed(orgRole string, a Action) bool
  func ProjectAllowed(projectRole string, a Action) bool
  func HashPassword(pw string) (string, error)      // PBKDF2-SHA256, ≥600k 迭代, 16B salt
  func VerifyPassword(stored, pw string) error      // 常量时间比较
  func NewLocal(st *store.Store, now func() time.Time) *Authenticator
  func (a *Authenticator) CreateUser(ctx context.Context, name, pw, orgRole string) (string, error)
  func (a *Authenticator) Login(ctx context.Context, name, pw, ua, ip string) (*Session, error) // ErrLocked, ErrBadCredentials
  func (a *Authenticator) Authenticate(ctx context.Context, sessionID, bearer string) (*Subject, error) // ErrUnauthenticated
  func (a *Authenticator) Logout(ctx context.Context, sessionID string) error
  func (a *Authenticator) CreateToken(ctx context.Context, subject *Subject, projectID, role string, ttl time.Duration) (plain string, err error)
  func (a *Authenticator) RevokeToken(ctx context.Context, id string) error
  func (a *Authenticator) Audit(ctx context.Context, actor, action, target, result string, detail map[string]any) error
  ```
- 会话 12h 绝对过期、2h 空闲过期、每次请求滑动 `last_seen`；改密/禁用/角色变更删除该用户全部会话。
- 令牌 32 字节 `crypto/rand`，只存 SHA-256；默认 90 天过期；`revoked_at` 立即生效。
- 登录失败 5 次锁 5 分钟（按账号），每次失败写审计；锁定判定不看密码是否正确（避免时序泄漏）。

- [ ] **Step 1: Write the failing tests**

```go
func TestSessionExpiryAndRevocation(t *testing.T) {
	a, clk := newAuth(t)
	sess, err := a.Login(ctx, "admin", "pw", "ua", "192.0.2.5")
	if err != nil { t.Fatal(err) }
	clk.Advance(13 * time.Hour) // 绝对过期
	if _, err := a.Authenticate(ctx, sess.ID, ""); !errors.Is(err, ErrUnauthenticated) {
		t.Fatal("expired session must be rejected")
	}
}

func TestPasswordChangeRevokesSessions(t *testing.T) {
	// 改密后旧 session Authenticate -> ErrUnauthenticated
}

func TestTokenExpiryAndRevoke(t *testing.T) {
	// 过期令牌 401；revoke 后 401；明文只返回一次且不入库
}

func TestProjectRoleGatesCrossProjectRead(t *testing.T) {
	if ProjectAllowed("runner", ActReadRun) { t.Fatal("runner must not read others' runs") }
	if !ProjectAllowed("viewer", ActReadRun) { t.Fatal("viewer must read own project") }
	if Allowed("runner", ActReap) { t.Fatal("runner must not reap") }
}
```

- [ ] **Step 2: Run to verify they fail**

Run: `go test ./internal/auth -v`
Expected: FAIL —— `undefined: NewLocal` / `undefined: ErrUnauthenticated`。

- [ ] **Step 3: Implement auth + store methods**

审计写入点：登录成功/失败、401、403、令牌签发/吊销、改密、成员变更、配置发布、集群注册、取消、reap/destroy。

- [ ] **Step 4: Role matrix test (table-driven)**

```go
func TestRoleMatrix(t *testing.T) {
	// org viewer|runner|admin × 12 个 Action 表驱动
	// 项目级 viewer|runner|maintainer|admin 各自能做什么
}
```

Run: `go test ./internal/auth -v` → PASS。

- [ ] **Step 5: Commit**

```bash
git add internal/auth internal/store && git commit -m "feat: add local auth with sessions, scoped tokens, roles and audit"
```

---

## Task 3: 源码快照上传与安全解包

**Files:**
- Create: `internal/source/source.go`, `internal/source/unpack.go`, `internal/source/unpack_test.go`, `internal/source/source_test.go`

**Interfaces:**
- Consumes: `store.Store`（`source_snapshots`）。
- Produces:
  ```go
  func NewStore(root string, st *store.Store) *Store
  func (s *Store) Save(ctx context.Context, project, actor string, r io.Reader, maxBytes int64) (sha string, size int64, err error) // ErrTooLarge
  func (s *Store) Open(ctx context.Context, sha string) (io.ReadCloser, error)                                                    // ErrNotFound
  func (s *Store) Owner(ctx context.Context, sha string) (project string, err error)

  type Limits struct{ MaxEntryBytes, MaxTotalBytes int64; MaxEntries int }
  type Manifest struct{ Files map[string]string; TotalBytes int64 } // rel path -> sha256
  func Unpack(archivePath, dst string, wantSHA string, lim Limits) (*Manifest, error)
  var ErrPathEscape, ErrUnsupportedEntry, ErrArchiveTooLarge, ErrManifestMismatch error
  ```

- [ ] **Step 1: Write the failing tests**

```go
func TestUnpackRejectsEscapes(t *testing.T) {
	for _, name := range []string{"../evil", "/abs/evil", "a/../../evil"} {
		if _, err := Unpack(mkTgz(t, name, "x"), t.TempDir(), "sha", Limits{}); !errors.Is(err, ErrPathEscape) {
			t.Fatalf("%q must be rejected, got %v", name, err)
		}
	}
}

func TestUnpackRejectsSymlinkAndLinks(t *testing.T) {
	// TypeSymlink / TypeLink -> ErrUnsupportedEntry
}

func TestUnpackEnforcesLimits(t *testing.T) {
	if _, err := Unpack(mkBigTgz(t, 2<<20), t.TempDir(), "sha", Limits{MaxTotalBytes: 1 << 20, MaxEntries: 10}); !errors.Is(err, ErrArchiveTooLarge) {
		t.Fatal("oversized archive must be rejected")
	}
}

func TestUnpackRecomputesManifest(t *testing.T) {
	// 清单 sha 与 wantSHA 不一致 -> ErrManifestMismatch，且目标目录不残留文件
}
```

- [ ] **Step 2: Run to verify they fail**

Run: `go test ./internal/source -run TestUnpack -v`
Expected: FAIL —— `undefined: Unpack`。

- [ ] **Step 3: Implement Save/Open/Unpack**

`Unpack` 先写到临时目录，全部校验通过后才 `rename` 到 `dst`（失败不残留）。条目类型只允许 `TypeReg`/`TypeDir`；`filepath.Clean` + `filepath.Rel` 判前缀；超限立即返回。`Save` 流式写入并在结尾比对 sha，超 `maxBytes` 删临时文件返回 `ErrTooLarge`。

- [ ] **Step 4: Ownership test**

```go
func TestSnapshotOwnership(t *testing.T) {
	// 项目 A 的快照被项目 B 引用时，Owner 返回 A，handler 拒绝（handler 断言在 Task 8）
}
```

Run: `go test ./internal/source -v` → PASS。

- [ ] **Step 5: Commit**

```bash
git add internal/source && git commit -m "feat: add content-addressed source snapshots with safe unpack"
```

---

## Task 4: 构建后端（local / windows-ci）

**Files:**
- Create: `internal/buildbackend/backend.go`, `internal/buildbackend/local.go`, `internal/buildbackend/windows.go`, `internal/buildbackend/windows_test.go`, `internal/buildbackend/local_test.go`

**Interfaces:**
- Produces:
  ```go
  type Request struct{ RunID, Project, SourceDir, CIJSON string; Env map[string]string; Timeout time.Duration }
  type Result struct{ ProductsDir, ManifestPath, LogPath, EnvFingerprint string }
  type Backend interface {
      Name() string
      Build(ctx context.Context, req Request) (Result, error)
      EnvFingerprint(ctx context.Context) (string, error)
  }
  var ErrBuildFailed, ErrBuildInfra error
  type WindowsCIConfig struct{ Host string; Port int; User, RemoteRoot, IdentityFile, KnownHosts string
      NetworkMode string /* lan|nat */; FirewallMode string /* off|allowlist */; AllowRemoteLogin bool; BuildTimeout time.Duration }
  func NewLocal(workRoot string) Backend
  func NewWindowsCI(cfg WindowsCIConfig) Backend
  func newWindowsCI(cfg WindowsCIConfig, exec ExecFn) Backend // 测试注入缝
  type ExecFn func(ctx context.Context, argv []string, stdin string) (stdout, stderr []byte, err error)
  ```

- [ ] **Step 1: Write the failing tests**

```go
func TestWindowsBuildSuccess(t *testing.T) {
	ex := &fakeExec{steps: []fakeStep{
		{stdout: "built"},
		{stdout: strings.Repeat("c", 64) + "  hello-win.exe\n"}, // 远端 sha256 回传
	}}
	b := newWindowsCI(WindowsCIConfig{Host: "h", Port: 22, RemoteRoot: `C:\ci\runs`, BuildTimeout: time.Minute}, ex.fn(t))
	res, err := b.Build(context.Background(), Request{RunID: "20261216T010203-hello-abcd", Project: "hello-win",
		SourceDir: t.TempDir(), CIJSON: `{"build":[{"id":"b","cmd":"true","timeout":"1m"}]}`})
	if err != nil { t.Fatal(err) }
	if res.EnvFingerprint == "" { t.Fatal("build env fingerprint must come from the remote host") }
	assertRemoteCleaned(t, ex)
}

func TestWindowsBuildClassifies(t *testing.T) {
	if _, err := failingBackend(t).Build(ctx, req); !errors.Is(err, ErrBuildFailed) { t.Fatal("exit!=0 is build failure") }
	if _, err := offlineBackend(t).Build(ctx, req); !errors.Is(err, ErrBuildInfra) { t.Fatal("ssh timeout is infra") }
}

func TestWindowsBuildRejectsInjection(t *testing.T) {
	// RunID 含 ";" / "&&" / "`" -> 错误且不执行任何命令
}
```

- [ ] **Step 2: Run to verify they fail**

Run: `go test ./internal/buildbackend -run TestWindows -v`
Expected: FAIL —— `undefined: newWindowsCI`。

- [ ] **Step 3: Implement local + windows-ci**

`local`：在独立 `WorkDir` 用 `bash -c` 跑 build 步骤，环境用白名单（`PATH`、`GO*`、项目声明的 `env`），不继承 `os.Environ()` 全量。`windows-ci`：`scp` 源码 tar 到 `RemoteRoot/<runId>` → 固定 Git Bash 入口跑 build 步骤 → 逐文件 sha256 对账 → `scp` 产物回 → 清理远端目录；命令与路径都经白名单，变量走 stdin，无 shell 拼接。退出码非 0 或产物缺失/哈希不符 = `ErrBuildFailed`；SSH/传输/超时 = `ErrBuildInfra`。`EnvFingerprint` 采集远端 `go version` 与 Git Bash 版本。

- [ ] **Step 4: Serialization test**

```go
func TestWindowsBuildSerializes(t *testing.T) {
	// 两个并发 Build 必须串行（fakeExec 记录区间不重叠）
}
```

Run: `go test ./internal/buildbackend -v` → PASS。

- [ ] **Step 5: Commit**

```bash
git add internal/buildbackend && git commit -m "feat: add build backends with env fingerprint and failure classification"
```

---

## Task 5: 平台化 ISO 组装与 preflight 适配

**Files:**
- Create: `internal/staging/linux.go`, `internal/staging/builder_test.go`
- Modify: `internal/staging/iso.go`（`DefaultBuilder`）、`internal/preflight/preflight.go`（`CheckBuildChain` 平台化）

**Interfaces:**
- Consumes: 现有 `staging.Builder`。
- Produces:
  ```go
  func LinuxBuilder() Builder            // xorriso -udf -joliet
  func HdiutilBuilder() Builder          // macOS
  func DefaultBuilder() Builder          // runtime.GOOS 选择
  func CheckBuildChain(lookup func(string) (string, error), goos string) Item
  ```

- [ ] **Step 1: Write the failing test**

```go
func TestDefaultBuilderByPlatform(t *testing.T) {
	if runtime.GOOS == "linux" { if _, ok := DefaultBuilder().(linuxBuilder); !ok { t.Fatal("linux must use xorriso") } }
	if runtime.GOOS == "darwin" { if _, ok := DefaultBuilder().(hdiutilBuilder); !ok { t.Fatal("macOS must use hdiutil") } }
}
func TestCheckBuildChainPerPlatform(t *testing.T) {
	// linux: 有 go/bash/xorriso 即可 ok（不要求 hdiutil/go-winres/python3）
	// darwin: 缺 hdiutil 时 fail
}
```

- [ ] **Step 2: Run to verify it fails**

Run: `go test ./internal/staging ./internal/preflight -run 'TestDefaultBuilder|TestCheckBuildChain' -v`
Expected: FAIL —— `undefined: DefaultBuilder`。

- [ ] **Step 3: Implement builders + platform lookup**

ISO 组装共用同一套 manifest/文件集/nonce 校验；`xorriso` 与 `hdiutil` 只换打盘方式。`CheckBuildChain` 的必查项按平台与构建后端决定，去掉 `go-winres`/`python3`/`shasum` 的硬性要求（这些属于项目/构建机，不属于控制器）。

- [ ] **Step 4: Commit**

```bash
git add internal/staging internal/preflight && git commit -m "feat: platform-aware iso builder and preflight toolchain check"
```

---

## Task 6: 抽出可复用 runner 并修 v1 缺陷

**Files:**
- Create: `internal/runner/runner.go`, `internal/runner/runner_test.go`
- Move: `cmd/pve-ci/products.go` → `internal/pipeline/products.go`（导出 `StoreProducts/ProductsExist/ProductsDir`）；`slugFromProject/makeRunID` 及对应测试一起搬入 `internal/runner`
- Modify: `cmd/pve-ci/run_cmd.go`（只留 flag 解析 + `Runner.Run`）、`internal/pipeline/run.go`（`Deps.AllocateVMID`、ledger 失败即止、teardown 顺序、日志读回上限）

**Interfaces:**
- Consumes: `buildbackend.Backend`、`pvetransport.Transport`、`ledger.Ledger`、`pipeline.Cache`、`config.Config`。
- Produces:
  ```go
  type Request struct{ RunID, Project, SourceDir, CIJSONPath string; VMID int; Backend buildbackend.Backend; Flags pipeline.RunOptions }
  type Result struct{ Verdict verdict.Verdict; ExitCode int; ArchiveDir string }
  type Deps struct{ T pvetransport.Transport; L *ledger.Ledger; Cache *pipeline.Cache; StateDir string
      Cfg *config.Config; Now func() time.Time; Loc *time.Location; Emit io.Writer }
  func New(d Deps) *Runner
  func (r *Runner) Run(ctx context.Context, req Request) (Result, error)
  ```
- 语义：`req.SourceDir` 覆盖 `ci.RepoDir`；`req.VMID` 由 worker 分配并注入 `pipeline.Deps.AllocateVMID`；`buildEnv` 用 `req.Backend.EnvFingerprint`；`test_failed` 永不重试；无 `.git` 时 `source_digest` 用文件清单。

- [ ] **Step 1: Write the failing tests**

```go
func TestRunnerOverridesRepoDirWithSourceDir(t *testing.T) {
	// ci.json 的 repoDir 指向不存在路径；req.SourceDir 有文件 -> 构建在 SourceDir 里执行
}
func TestRunnerUsesInjectedVMID(t *testing.T) {
	// worker 给 907 -> pipeline 不再自行扫描，clone 的 VMID 就是 907
}
func TestLedgerAppendFailureStopsDestructiveOps(t *testing.T) {
	// fake ledger Append 返回错误 -> QmDestroy 从未被调用，verdict 非绿（internal）
}
func TestRunnerWorksWithoutGit(t *testing.T) {
	// SourceDir 无 .git：identity 用文件清单算 source_digest，不调用 git
}
func TestTeardownDestroysBeforeISODelete(t *testing.T) {
	// ISO 删除失败时 VM 仍被 shutdown+destroy，两段都留事件
}
```

- [ ] **Step 2: Run to verify they fail**

Run: `go test ./internal/runner -v`
Expected: FAIL —— `undefined: New`。

- [ ] **Step 3: Move + implement**

搬移 `products.go`；`computeIdentityInputs` 无 `.git` 时用排序后的文件清单逐文件 sha256；`ev()` 错误在破坏性阶段必须上浮；`teardown` 改为 destroy → 证明 → ISO 删除，两段各自记事件；`FileReadAll` 加 `MaxFileBytes`（64 MiB）与 `MaxRunBytes`（512 MiB），超限 `evidence_overflow`。

- [ ] **Step 4: Run all affected tests**

Run: `go test ./internal/runner ./internal/pipeline ./cmd/pve-ci -v`
Expected: PASS。`TestBuildFailureCarriesReason` 的期望按 §25.5 升级为 `build_failed`——这是语义修订，显式记录，不是为变绿改断言。

- [ ] **Step 5: Commit**

```bash
git add internal/runner internal/pipeline cmd/pve-ci && git commit -m "refactor: extract reusable runner with vmid injection and fail-closed ledger"
```

---

## Task 7: 队列、worker、VMID、合并/attach、reconcile 与 reaper

**Files:**
- Create: `internal/worker/worker.go`, `internal/worker/queue.go`, `internal/worker/vmid.go`, `internal/worker/coalesce.go`, `internal/worker/reconcile.go`, `internal/worker/reap.go`, `internal/worker/worker_test.go`
- Modify: `cmd/pve-ci/main.go`（`server` 启动时拉起 worker 循环与 scheduler）

**Interfaces:**
- Consumes: `store.Store`、`runner.Runner`、`pvetransport.Transport`、`buildbackend.Backend`。
- Produces:
  ```go
  type Config struct{ Cluster string; Interval, ReconcileInterval, RunDeadline time.Duration }
  func New(st *store.Store, r *runner.Runner, t pvetransport.Transport, cfg Config) *Worker
  func (w *Worker) Run(ctx context.Context) error
  func (w *Worker) RunOnce(ctx context.Context) (Outcome, error)
  func (w *Worker) Reconcile(ctx context.Context) (Report, error)
  func (w *Worker) Reap(ctx context.Context, dryRun bool) ([]Action, error)
  func (w *Worker) Allocate(ctx context.Context, cluster, runID string) (int, error) // ErrNoSlot
  func (w *Worker) Release(ctx context.Context, cluster string, vmid int, runID, state string) error
  ```
- 合并：同 `project+source_sha+config_sha` 且已有 leader 在跑 → 新 run 记 `attached`，拿 leader 的 verdict；不同源码各自排队。

- [ ] **Step 1: Write the failing tests**

```go
func TestVMIDAllocatedBeforeCloneAndReleasedOnFailure(t *testing.T) {
	// clone 失败 -> 分配被释放，下一次 Allocate 仍能拿到同一个号
}
func TestVMIDChecksPVEBeforeAllocate(t *testing.T) {
	// PVE 上已有 907 但 DB 空 -> 不得分配 907
}
func TestRestartDoesNotDuplicateVM(t *testing.T) {
	// seed: run building + PVE 已有带 HMAC 标记的 VM -> RunOnce 不 clone、不新分配，终态 aborted
}
func TestCandidateGreenCrashIsAborted(t *testing.T) {
	// seed: verdict_candidate -> 重启后不得补成 passed，只能 aborted/lost
}
func TestCoalesceSameSourceAttaches(t *testing.T) {
	// 同 source_sha -> 一个 leader、一个 attached，只跑一次 runner
}
func TestDifferentSourceQueues(t *testing.T) {
	// 不同 source_sha -> 两个独立 run，第二个排队
}
func TestReapOnlyOwnCMarkedVMs(t *testing.T) {
	// 无标记 / 标记 HMAC 不符 -> 不销毁，只告警
}
func TestPriorityAging(t *testing.T) {
	// 低优先级排队超阈值后被提升，避免饿死
}
```

- [ ] **Step 2: Run to verify they fail**

Run: `go test ./internal/worker -v`
Expected: FAIL —— `undefined: New`。

- [ ] **Step 3: Implement queue + worker + vmid + coalesce**

worker 循环：`NextQueued` → 加锁租约 → 分配 VMID → 调 runner → 写事件与 verdict → 释放 VMID（保现场除外）。`Reconcile` 每 60 秒：DB 有 run/PVE 无 VM → `aborted`；PVE 有 VM/DB 无 run → 仅当 HMAC 有效且超期才回收；ISO 残留按 runID 正则清理。

- [ ] **Step 4: Server wiring**

`pve-ci server` 启动：持单写者锁 → 起 HTTP → 起 worker 循环 → 起 scheduler（Task 9）→ 启动时先 `Reconcile`。`SIGTERM` 优雅停机：停止领取新 run，等在跑的 run 到安全点。

- [ ] **Step 5: Commit**

```bash
git add internal/worker cmd/pve-ci && git commit -m "feat: add queue, worker, vmid allocator, coalescing and reconcile loop"
```

---

## Task 8: HTTP API、认证中间件、幂等提交、日志与归档

**Files:**
- Create: `internal/server/server.go`, `internal/server/handlers_runs.go`, `internal/server/handlers_source.go`, `internal/server/handlers_admin.go`, `internal/server/server_test.go`
- Modify: `cmd/pve-ci/main.go`（`login`/`user add`/`token create|revoke|list` 子命令）

**Interfaces:**
- Consumes: Task 1–7。
- Produces 路由：`GET /healthz`、`POST /v1/login`、`POST /v1/logout`、`POST /v1/source-snapshots`、`POST /v1/runs`（`Idempotency-Key` 必填）、`GET /v1/runs`、`GET /v1/runs/{id}`（含最终 verdict 与 cleanup）、`POST /v1/runs/{id}/cancel`、`GET /v1/runs/{id}/wait`、`GET /v1/runs/{id}/events`（SSE）、`GET /v1/runs/{id}/logs/{step}`（脱敏）、`GET /v1/runs/{id}/artifacts`（归档，带 sha256）、`GET /v1/projects/{id}/members`、`POST /v1/projects/{id}/ci-configs`、`GET /v1/audit`、`POST /v1/admin/clusters`。

- [ ] **Step 1: Write the failing tests**

```go
func TestSubmitRequiresIdempotencyKeyAndReturnsRun(t *testing.T) {
	// 缺 Idempotency-Key -> 400；同键同 body 两次 -> 同一个 runId；同键不同 body -> 409
}
func TestCrossProjectReadForbidden(t *testing.T) {
	// 项目 B 的 runner token 读项目 A 的 run/logs/members -> 403，审计落一行
}
func TestSnapshotMustBelongToProject(t *testing.T) {
	// 引用别项目上传的 sha -> 403，不建 run
}
func TestArtifactsAndLogsAreServedRedacted(t *testing.T) {
	// 归档里放 "PVEAPIToken=secret" 与 "Bearer abc" -> 下载响应被脱敏
}
func TestCancelOthersRunForbidden(t *testing.T) {
	// runner 取消他人 run -> 403 且 run 状态不变
}
func TestSSECarriesStateTransitions(t *testing.T) {
	// 事件流按 seq 递增，终态后关闭
}
```

- [ ] **Step 2: Run to verify they fail**

Run: `go test ./internal/server -v`
Expected: FAIL —— `undefined: New`。

- [ ] **Step 3: Implement server + middleware**

中间件顺序：请求 ID → 认证（session cookie 或 Bearer）→ 项目成员/角色检查 → 限流 → handler。所有写操作写审计。错误体统一 `{"error":{"code","message"}}`。归档下载先校验 checksums 再流式返回，全程过 `archive.Redact`。TLS 用内置自签证书，CLI 用 `--cacert`。

- [ ] **Step 4: Quota + limits tests**

```go
func TestSourceQuotaPerProject(t *testing.T) {
	// 项目存储超上限 -> 507/429，不落盘
}
```

Run: `go test ./internal/server -v` → PASS。

- [ ] **Step 5: Commit**

```bash
git add internal/server cmd/pve-ci && git commit -m "feat: add http api with idempotent submit, scoped auth and redacted artifacts"
```

---

## Task 9: 调度器与日志轮转

**Files:**
- Create: `internal/scheduler/scheduler.go`, `internal/scheduler/scheduler_test.go`, `internal/logging/rotate.go`, `internal/logging/rotate_test.go`

**Interfaces:**
- Produces:
  ```go
  type Schedule struct{ ID, Project, Cron, SourceSHA, ConfigSHA string; Mode string /* skip|catch_up */ }
  func New(st *store.Store, submit func(ctx context.Context, p SubmitParams) (*store.Run, error), loc *time.Location) *Scheduler
  func (s *Scheduler) Add(sch Schedule) error
  func (s *Scheduler) Next(now time.Time) ([]RunPlan, error)
  func (s *Scheduler) Fire(ctx context.Context, plan RunPlan) (*store.Run, error) // 幂等键 schedule:<id>:<fireUTC>
  func Open(path string, maxBytes int64, maxFiles int) (*Writer, error)
  ```

- [ ] **Step 1: Write the failing tests**

```go
func TestCronParseAndNext(t *testing.T) { /* 范围/步长/DST 各一条 */ }
func TestMissedFireCatchesUpOnce(t *testing.T) { /* 错过 3 次只补 1 次 */ }
func TestFireUsesIdempotencyKey(t *testing.T) { /* 同 fire_time 重复 -> 同一 run */ }
func TestFireGoesThroughSubmitPath(t *testing.T) { /* Fire 复用提交入口（幂等/配额/审计），不直接调 worker */ }
func TestRotationKeepsFilesAndCompresses(t *testing.T) { /* 超 maxBytes 轮转；maxFiles 外删除；压缩文件可读 */ }
```

- [ ] **Step 2: Run to verify they fail**

Run: `go test ./internal/scheduler ./internal/logging -v`
Expected: FAIL —— `undefined: New`。

- [ ] **Step 3: Implement**

`Fire` 与 API 共用提交函数；源码来源本期固定为"该调度绑定的一次快照 sha"；不允许直接调用 worker。轮转按大小 + 按天压缩，`steps/*.log` 断言证据永不截断。

- [ ] **Step 4: Commit**

```bash
git add internal/scheduler internal/logging && git commit -m "feat: add in-process scheduler and size-based log rotation"
```

---

## Task 10: 内嵌只读 UI

**Files:**
- Create: `web/index.html`, `web/static/app.css`, `web/embed.go`, `internal/server/ui.go`, `internal/server/ui_test.go`

**Interfaces:**
- Produces: `GET /` 返回 HTML（需登录）；`GET /static/app.css` 返回样式（同样需登录）；UI 只读：run 列表、状态、verdict 链接、日志尾部、容量。

- [ ] **Step 1: Write the failing test**

```go
func TestIndexRequiresAuthAndShowsRuns(t *testing.T) {
	// 未登录 GET / -> 302/401；登录后 200 且 HTML 含 fixture 的 run 行与状态
	// 未登录 GET /static/app.css -> 401/302
}
```

- [ ] **Step 2: Run to verify it fails**

Run: `go test ./internal/server -run TestIndex -v`
Expected: FAIL —— 路由未定义。

- [ ] **Step 3: Implement**

`web/index.html` 外链 `static/app.css`；`web/embed.go` 用 `//go:embed index.html static/*`；`ui.go` 注册 `/` 与 `/static/` 且都过认证中间件；日志尾部与容量从 Task 8 的接口取。

- [ ] **Step 4: Commit**

```bash
git add web internal/server && git commit -m "feat: add embedded read-only ui behind login"
```

---

## Task 11: LXC 部署资产、备份、升级与割接

**Files:**
- Create: `deploy/lxc/pve-ci.service`, `deploy/lxc/pve-ci-backup.service`, `deploy/lxc/pve-ci-backup.timer`, `deploy/lxc/config.example.json`, `deploy/lxc/install.md`, `deploy/lxc/backup.sh`, `deploy/lxc/tls.sh`
- Modify: `.gitignore`

**Interfaces:**
- Produces: 可复制粘贴的安装/升级/回滚/备份步骤；`pve-ci server migrate`。

- [ ] **Step 1: Write the failing test**

```go
func TestConfigExampleMatchesSchema(t *testing.T) {
	// 用 config.Load 解析 deploy/lxc/config.example.json，必须成功（未知字段/缺字段都红）
}
```

- [ ] **Step 2: Run to verify it fails**

Run: `go test ./internal/config -run TestConfigExampleMatchesSchema -v`
Expected: FAIL —— 文件不存在。

- [ ] **Step 3: Implement config schema + example + units**

配置项：`addr`、`stateDir`、`tls.{cert,key}`、`cluster.{id,sshHost,sshUser,sshPort,identityFile,knownHosts,template,vmidStart,vmidEnd,storage,vmirrorRoot,backupWindow}`、`windowsCI.*`、`auth.bootstrap*`、`archiveRetentionDays`。unit 设 `User=pve-ci`、`StateDirectoryMode=0700`、`Environment=PVE_CI_STATE_DIR=/var/lib/pve-ci`、`RestartSec`、`TimeoutStopSec`；密钥走 0600 文件（不用 `EnvironmentFile` 装敏感值）。备份 timer 每天跑 `sqlite3 .backup` + 归档/账本 rsync，保留 30 天，权限 0700/0600。`install.md` 写升级（停服 → 快照 → 换二进制 → `migrate` → 起服 → 健康检查）与回滚。

- [ ] **Step 4: Backup/restore drill**

```bash
# 写事务进行中备份，恢复后 PRAGMA integrity_check 必须 ok
```

- [ ] **Step 5: Commit**

```bash
git add deploy/lxc .gitignore && git commit -m "feat: add lxc deployment units, backup timer and upgrade runbook"
```

---

## Task 12: hello-win 全链路验收

**Files:**
- Create: `deploy/lxc/acceptance-phase1.md`
- Modify: `internal/config`（只加通用字段；示例值放 `deploy/lxc/config.example.json`）

**Interfaces:**
- Consumes: 全部前置任务。
- Produces: 一份可复现的验收记录：每条命令、原始 JSON、退出码、归档 sha256。

- [ ] **Step 1: 配置与启动**
  用 CLI 建 project `hello-win`、注册集群、发布 `examples/hello-win/ci.json`（记录 `config_sha`）；LXC 上起 `pve-ci server`；HTTP 只监听内网地址，TLS 用内置证书。

- [ ] **Step 2: 正向上传与提交**
  CLI 打包示例源码目录上传 `/v1/source-snapshots`，用返回 sha 提交 run；记录 `runId`。验收断言（全部记原始 JSON）：`status=passed`、`evidence=this-run`、`cleanup.destroyed=true`、`cleanup.isoDeleted=true`、`GET /v1/runs/{id}/artifacts` 可下载且 sha256 与归档一致。重复提交前显式说明 `resultCache`/`warmSpare` 的影响（必要时 `--force` 或清状态）。

- [ ] **Step 3: 负向（每条固定期望，不接受"任意非绿"）**

| 场景 | 制造方式 | 期望 |
|---|---|---|
| 真实测试失败 | 临时配置版本把 `-min-build` 改成 99999 | `failed` / `test_failed` / exit 10，不重试 |
| 构建守卫失败 | 发布把产物改名（`-o bin/other.exe`）的配置版本 | `failed` / `build_failed` / exit 10，未 clone VM |
| 构建机不可达 | 停构建机或改错端口 | `build_infra_failed`，可重试且有预算上限 |
| 事件写失败 | 把 SQLite 置只读 | 非绿 / `internal`，且未执行 destroy |
| 快照路径穿越 | 上传含 `../` 的 tar | 400/422，无 run、无 VM |
| 快照不属于项目 | 用别项目 sha 提交 | 403，无 run |
| 跨项目读取 | 项目 B token 读 A 的 run/logs | 403，审计有记录 |
| 取消他人 run | runner 取消他人 | 403，状态不变 |
| 测试 VM 出站 | guest 访问办公网/互联网 | 网关拒绝 |
| worker 被 kill | 跑中 `kill -9` server | 重启后 reconcile 收敛，不重复建 VM、不补成绿 |
| 同源码并发 | 两个 agent 同时提交同一 sha | 一个 leader + 一个 attached，只跑一次 |

- [ ] **Step 4: 日志、备份、升级演练**
  制造 >50 MiB 服务日志确认轮转/压缩/保留；确认 `steps/*.log` 未截断；写事务中备份 → 删状态 → 恢复 → `integrity_check` 通过、`GET /v1/runs` 历史可读；演练一次升级与回滚。

- [ ] **Step 5: 记录并提交**

```bash
git add deploy/lxc/acceptance-phase1.md internal/config deploy/lxc/config.example.json \
  && git commit -m "test: record phase-1 end-to-end acceptance with evidence"
```

---

## Task 13: 通用化与开源收口

**Files:**
- Create: `SECURITY.md`, `CONTRIBUTING.md`, `examples/README.md`, `.github/workflows/ci.yml`, `scripts/audit-generic.sh`
- Modify: `.gitignore`、`CHANGELOG.md`

**Interfaces:**
- Produces: 可核对的白名单审计脚本（不是"命中数必须为 0"）；公开仓库可构建、可测试、可发布。

- [ ] **Step 1: Write the audit script**

```bash
# scripts/audit-generic.sh 退出码 0 当且仅当：
#  - internal/ 与 cmd/ 不出现内网网段、绝对 home 路径、用户名、公司名、项目名（除白名单）
#  - 白名单：C:\ci\（guest 协议常量）、testdata、examples、docs
```

- [ ] **Step 2: Run it; expect failure on current fixtures**

Run: `bash scripts/audit-generic.sh`
Expected: 非 0，并列出夹具里的本地路径/主机名。

- [ ] **Step 3: Fix fixtures + write docs**

把夹具改成占位值（如 `/tmp/example-project`、`build-host`），不删测试；补 SECURITY（含构建机防火墙默认关闭的显式例外与收紧条件、`local` 后端与凭据同用户的已知风险）、CONTRIBUTING、examples/README；CI 跑 `gofmt -l`、`go vet`、`go test`、`bash scripts/audit-generic.sh`、`gitleaks`。

- [ ] **Step 4: Dual-platform check**

Run: `go test ./...` 在 Linux 与 macOS 各一次；`make build`；`dist/pve-ci --version`。

- [ ] **Step 5: Commit**

```bash
git add SECURITY.md CONTRIBUTING.md examples/README.md .github scripts .gitignore CHANGELOG.md \
  && git commit -m "chore: add release gate, security notes and generic audit script"
```