# pve-ci v3 一期实施计划（LXC 单机 · v3.5）

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 在 PVE 的 LXC 里跑 `pve-ci server` 单进程，用 SQLite + 本地目录提供 API/UI/内嵌 worker，只接 `examples/hello-win`，构建经 Windows CI 实例，跑通"提交 → 构建 → 克隆 VM → 测试 → verdict → 销毁 → 归档"并留下可核对证据。

**Architecture:** `server`（API/UI/本地账号）、`store`（SQLite）、`runner`（包装 v1 pipeline）、`worker`（进程内领取 run、VMID、合并、reconcile、reaper）、`buildbackend`（一期只做 `windows-ci`）、宿主访问经 root 侧白名单 `pve-ci-host`。

**Tech Stack:** Go 1.27；`net/http`；`modernc.org/sqlite`；现有 `internal/pipeline`、`internal/pvetransport`、`internal/staging`、`internal/guestassets`；SQLite WAL；systemd。

**Spec:** `docs/superpowers/specs/2026-12-15-pve-ci-v3-architecture-design.md`（§25 为一期硬契约；§25.8 列出本期范围外）。

## Global Constraints

- 模块 `github.com/MisonL/pve-ci`；Apache-2.0；无 CGO。
- 一期：一个项目（`examples/hello-win`）、一个集群、`maxParallel=1`；同内容合并/attach，不同内容排队。
- **一期不做**（spec §25.8）：进程内/HA 调度器、`local` 构建后端、PVE API token/transport、多集群、Postgres/对象存储/远程 worker。
- 部署：unprivileged LXC（管理口 `192.0.2.10`/`vmbr0`），测试 VM 走 NAT `vmbr-ci`/`198.51.100.0/24`（网关 CT `192.0.2.11`/`198.51.100.1`）。LXC 与网关 CT 的 VMID 必须在 900–999 之外。
- 宿主访问：`pve-ci` 用户 + 专用 key；`authorized_keys` 用 `command="sudo /usr/local/sbin/pve-ci-host"`；sudoers 只有 `pve-ci ALL=(root) NOPASSWD: /usr/local/sbin/pve-ci-host` 一条；动词走 `SSH_ORIGINAL_COMMAND`，参数走 stdin；wrapper 自己校验路径、VMID 段、volid 前缀，且不接受调用方传的镜像根。**不用 root 登录，也不把 PVE ACL 当作宿主命令的兜底。**
- 构建机：`lan`（默认）/`nat`，防火墙默认关闭（用户拍板，显式例外），专用非管理员账户、固定 host key、`C:\ci\runs\<runId>`、串行、20 分钟超时、无 PVE 凭据。
- 安全（spec §25）：快照上传即校验、解包再校验（含 Windows 安全名规则）；`tar_sha`（寻址）与 `content_sha`（身份）分开；标识符先过 schema 再拼路径；会话 12h + 空闲 2h + 撤销 + CSRF（仅 cookie 会话）；PAT 90 天 + 吊销；审计靠 trigger 禁改删；账本/事件写失败不得执行破坏性操作；归档落盘前脱敏（但**不脱敏证据摘要**）。
- 失败分类与退出码：`test_failed`/`build_failed`→10，`infra_failed`/`build_infra_failed`→20，`queue_refused`→22，`config_invalid`→30，`internal`→50；`cliexit.CodeForClass(string)` 表驱动。
- 重试预算：仅 `build_infra_failed`，最多 2 次，退避 30s/2m。
- 核心（`internal/`、`cmd/`）不出现内网 IP、绝对 home、用户名、公司名、项目名；白名单：`C:\ci\`、`testdata/`、`examples/`、`docs/`。
- 每任务先写失败测试、看它红、再实现；`go test ./...` 全绿；禁止改断言/跳步/改账本换绿。

## Review Focus

1. 畸形快照（`..`、绝对路径、symlink、Windows 保留名、炸弹、跨项目引用）→ Task 3。
2. 写不进去（SQLite/事件/账本失败）→ Task 1/6/7 断言不 clone/destroy。
3. 关键点死掉（candidate 后崩溃、kill -9、重启）→ Task 7。
4. 产物不可信（残缺/哈希不符/编译失败被当 infra）→ Task 4/7。
5. 越权（他人 run、日志、取消、成员、快照）→ Task 2/8。

---

## Task 0: 前置（LXC / 网络 / wrapper / 构建机 / 割接）

**Files:** `deploy/pve-host/pve-ci-host`, `deploy/lxc/README.md`

- [ ] **Step 1: 盘点**：PVE 必须 `pve-manager/9.3.x`；记录 900–999 存量、模板 899 保护位、thin 水位、ISO 存储、镜像挂载点、不可逆动作与回滚；LXC/CT VMID 取 900–999 之外。

- [ ] **Step 2: 网络**：LXC 2C/2G/30G + 路由 `198.51.100.0/24 via 192.0.2.11`；`vmbr-ci` 无上行；网关 CT 双网卡，dnsmasq 只bind 测试口，`ip_forward`+nftables 默认拒绝。验证：DHCP 可用、网关可达、出站被拒。

- [ ] **Step 3: wrapper 与受限账号**
  `deploy/pve-host/pve-ci-host`（root:root 0755）实现 spec §16.2 动词表；`SSH_ORIGINAL_COMMAND` 只允许表内动词；每个动词校验 `..`、绝对路径、VMID 900–999（含只读）、volid 前缀 `<iso-storage>:iso/ci-*.iso`、镜像根为常量。
  sudoers 只加一行；`authorized_keys` 加 `command="sudo /usr/local/sbin/pve-ci-host",no-pty,no-port-forwarding`。控制器专用 ed25519 key + 预置 `known_hosts`。
  负向自检（脚本化，可复跑）：未知动词、`qm-config 899`、`iso-delete 100:iso/x`、`sha256 /etc/shadow`、`exposure-probe 8.8.8.8` 全部拒绝。

- [ ] **Step 4: Windows CI**：`lan`（默认，`windows-build-host` `192.0.2.19:8165`）或 `nat`（写清拓扑，演练 `lan→nat→lan` 并记录判据）；防火墙默认关闭（显式例外）；专用非管理员账户 + `authorized_keys`；固定 host key；工具链 Go + Git Bash。验证交叉编译 `examples/hello-win` → PE32+ console → 三条 `buildGuards` 全过。实例未就绪则 Task 12 暂缓。

- [ ] **Step 5: 割接**：停 v1 launchd/cron/supervisor；v3 状态目录 `/var/lib/pve-ci`；独立 HMAC key（`<stateDir>/reap-hmac.key`）；确认 900–999 无 v1 遗留 VM；记录 v1/v3 key fingerprint 不同。

- [ ] **Step 6: 提交** `git add deploy && git commit -m "feat: add pve host wrapper and prerequisites"`

---

## Task 1: SQLite 状态库

**Files:** `internal/store/{store.go,schema.sql,store_test.go}`；`go.mod`

**Interfaces:**
```go
func Open(path string, opts Options) (*Store, error)
type Options struct{ Now func() time.Time }
func (s *Store) Migrate(ctx context.Context) error
type Event struct{ RunID string; Epoch int; Seq int64; Type string; At time.Time; Data []byte }
type Run struct{ ID, Project, Actor, State, Cluster string; Priority, EffectivePriority int
    PreKey, FullKey, EnvFingerprint, TarSHA, ContentSHA, ConfigSHA, FlagsJSON, IdempotencyKey, RequestHash string
    CreatedAt, StartedAt, FinishedAt, Deadline time.Time; Epoch int; VerdictJSON []byte }
type CreateRunParams struct{ ID, Project, Actor, Cluster, PreKey, FullKey, EnvFingerprint, TarSHA, ContentSHA,
    ConfigSHA, FlagsJSON, IdempotencyKey, RequestHash string; Priority int; Deadline time.Time }
func (s *Store) CreateRun(ctx, p CreateRunParams) (run *Run, created bool, err error) // ErrIdempotencyConflict, ErrDuplicateRun
func (s *Store) GetRun(ctx, id string) (*Run, error)                                  // ErrNotFound
func (s *Store) TransitionRun(ctx, id, from, to string, epoch int) (*Run, error)      // ErrStateConflict
func (s *Store) SetVerdict(ctx, id string, raw []byte) error
func (s *Store) NextQueued(ctx, cluster string, now time.Time) (*Run, error)          // ErrNoSlot
func (s *Store) AppendEvent(ctx, ev Event) (int64, error)                             // ErrDuplicateEvent
func (s *Store) Events(ctx, runID string, afterSeq int64) ([]Event, error)
func (s *Store) AllocateVMID(ctx, cluster, runID string, from, to int) (int, error)
func (s *Store) ReleaseVMID(ctx, cluster string, vmid int, runID string) error
func (s *Store) PutSnapshot(ctx, p SnapshotRow) error
func (s *Store) GetSnapshot(ctx, project, tarSHA string) (*SnapshotRow, error)
func (s *Store) PutCIConfig(ctx, p CIConfigRow) error
func (s *Store) GetCIConfig(ctx, project, sha string) (*CIConfigRow, error)
func (s *Store) RawExec(query string) error // 仅供不变性测试
type SnapshotRow struct{ Project, TarSHA, ContentSHA, Actor string; Size int64; CreatedAt time.Time }
type CIConfigRow struct{ Project, SHA string; Raw []byte; CreatedAt time.Time }
```
表：`schema_version`、`runs`、`events`、`leases`、`vmid_alloc`、`users`、`sessions`、`tokens`、`project_members`、`projects`、`clusters`、`ci_configs`、`source_snapshots`（`UNIQUE(project, tar_sha)`）、`audit_log`、`schedule_fire`。
`vmid_alloc` 用部分唯一索引 `WHERE state <> 'released'`；`audit_log` 加 `BEFORE UPDATE/DELETE ... RAISE(ABORT)`。

- [ ] **Step 1: 失败测试（真实断言）**
```go
func TestCreateRunIdempotencyAndVMIDReuse(t *testing.T) {
	s := openTemp(t)
	p := CreateRunParams{ID: "20261216T010203-demo-abcd", Project: "demo", Actor: "a", Cluster: "c1",
		PreKey: "pk", FullKey: "fk", EnvFingerprint: "env1", TarSHA: hex64("a"), ContentSHA: hex64("b"),
		ConfigSHA: hex64("c"), FlagsJSON: "{}", IdempotencyKey: "k1", RequestHash: "rh1", Priority: 1}
	r, created, err := s.CreateRun(ctx, p); if err != nil || !created { t.Fatalf("%v %v", created, err) }
	again, created2, err := s.CreateRun(ctx, p)
	if err != nil || created2 || again.ID != r.ID { t.Fatalf("replay must return same run") }
	p.RequestHash = "rh2"
	if _, _, err := s.CreateRun(ctx, p); !errors.Is(err, ErrIdempotencyConflict) { t.Fatalf("diff body: %v", err) }
	v, _ := s.AllocateVMID(ctx, "c1", r.ID, 900, 999)
	_ = s.ReleaseVMID(ctx, "c1", v, r.ID)
	if v2, err := s.AllocateVMID(ctx, "c1", r.ID, 900, 999); err != nil || v2 != v { t.Fatalf("reuse: %d %v", v2, err) }
}
func TestAuditRowsAreImmutable(t *testing.T) {
	s := openTemp(t)
	if err := s.RawExec(`INSERT INTO audit_log(at,actor,action,target,result) VALUES(1,'a','x','y','ok')`); err != nil { t.Fatal(err) }
	if err := s.RawExec(`UPDATE audit_log SET result='bad'`); err == nil { t.Fatal("update must abort") }
	if err := s.RawExec(`DELETE FROM audit_log`); err == nil { t.Fatal("delete must abort") }
}
```
- [ ] **Step 2: 运行**：`go test ./internal/store -run 'TestCreateRun|TestAuditRows' -v` → FAIL（`undefined: Open`）。
- [ ] **Step 3: 实现**（DSN 设 pragma；库文件 0600；`EffectivePriority = priority + int(wait/Hour)`；`TransitionRun` 带 epoch）。
- [ ] **Step 4: 覆盖清单（断言值写死）**：只读目录 `Open` 返回错误；`AppendEvent` 在只读 DB 返回错误；两个 `*Store` 并发写均成功且 seq 不重；`GetSnapshot` 按 `(project, tar_sha)` 命中、跨项目返回 `ErrNotFound`。
- [ ] **Step 5: 提交** `git add internal/store go.mod go.sum && git commit -m "feat: add sqlite store"`

---

## Task 2: 账号、角色、会话、令牌与审计

**Files:** `internal/auth/{auth.go,roles.go,auth_test.go,roles_test.go}`；Modify `internal/store/store.go`

**Interfaces:**
```go
type Subject struct{ ID, Name, OrgRole, ProjectID, ProjectRole string }
type Action string // read_run/read_logs/submit_run/cancel_own/cancel_other/publish_config/manage_members/manage_tokens/reap/destroy/read_audit
func Allowed(orgRole string, a Action) bool
func ProjectAllowed(projectRole string, a Action) bool
func HashPassword(pw string) (string, error) // PBKDF2-SHA256 ≥600k, 16B salt
func VerifyPassword(stored, pw string) error
func NewLocal(st *store.Store, now func() time.Time) *Authenticator
func (a *Authenticator) CreateUser(ctx, name, pw, orgRole string) (id string, err error)
func (a *Authenticator) DisableUser(ctx, id string) error
func (a *Authenticator) ChangePassword(ctx, id, pw string) error
func (a *Authenticator) Login(ctx, name, pw, ua, ip string) (token, csrf string, err error) // ErrLocked/ErrBadCredentials
func (a *Authenticator) Authenticate(ctx, token, bearer string) (*Subject, error)           // ErrUnauthenticated
func (a *Authenticator) Logout(ctx, token string) error
func (a *Authenticator) CreateToken(ctx, s *Subject, projectID, role string, ttl time.Duration) (id, plain string, err error)
func (a *Authenticator) RevokeToken(ctx, id string) error
func (a *Authenticator) Audit(ctx, actor, action, target, result string, detail map[string]any) error
```
会话行存 `sha256(token)`，另存 `csrf_hash`；12h 绝对 + 2h 空闲滑动；禁用/改密/角色变更删该用户全部会话。PAT 32B 随机、只存 hash、90 天。登录每 IP 限流 10/min，账号 5 次失败锁 5 分钟，失败写审计。

- [ ] **Step 1: 失败测试**
```go
func TestSessionExpiryDisableAndPasswordChange(t *testing.T) {
	a, clk := newAuth(t)
	tok, csrf, err := a.Login(ctx, "admin", "pw", "ua", "192.0.2.5"); if err != nil || csrf == "" { t.Fatalf("%v", err) }
	clk.Advance(13 * time.Hour)
	if _, err := a.Authenticate(ctx, tok, ""); !errors.Is(err, ErrUnauthenticated) { t.Fatal("absolute expiry") }
	// 重新登录 -> DisableUser -> 旧 session 401
	// 重新登录 -> ChangePassword -> 旧 session 401
}
func TestTokenExpiryRevokeAndRoleMatrix(t *testing.T) {
	// 过期 token 401；RevokeToken 后 401；明文只返回一次
	// org: viewer/runner/admin × 11 Action 表驱动；project: viewer/runner/maintainer/admin
	if Allowed("runner", "reap") { t.Fatal("runner must not reap") }
	if !ProjectAllowed("runner", "read_run") { t.Fatal("runner reads own project") }
}
```
- [ ] **Step 2: 运行** → FAIL（`undefined: NewLocal`）。
- [ ] **Step 3-4: 实现 + 覆盖清单**：5 次失败锁 + audit ≥5 行；空闲 3h 失效、1h 内有请求仍有效；角色变更撤销会话；`Authenticate` 不按明文 id 查表。
- [ ] **Step 5: 提交** `git add internal/auth internal/store && git commit -m "feat: add local auth"`

---

## Task 3: 源码快照（上传即校验 + 安全解包）

**Files:** `internal/source/{source.go,unpack.go,source_test.go,unpack_test.go}`

**Interfaces:**
```go
func NewStore(root string, st *store.Store) *Store
func (s *Store) Save(ctx, project, actor string, r io.Reader, maxBytes int64) (*store.SnapshotRow, error) // ErrTooLarge
func (s *Store) Open(ctx, tarSHA string) (*os.File, error)
type Limits struct{ MaxEntryBytes, MaxTotalBytes int64; MaxEntries int }
func DefaultLimits() Limits // 64MiB / 512MiB / 20000
type Manifest struct{ Files map[string]string; TotalBytes int64 }
func Validate(archivePath string, lim Limits) (*Manifest, error)
func Unpack(archivePath, dst, wantTarSHA string, lim Limits) (*Manifest, error) // 内部重跑 Validate
func ContentSHA(m *Manifest) (string, error)                                     // 规范化序列化后 sha256
var ErrPathEscape, ErrUnsupportedEntry, ErrArchiveTooLarge, ErrTarSHAMismatch error
```
- [ ] **Step 1: 失败测试**
```go
func TestValidateMatrix(t *testing.T) {
	for _, c := range []struct{ name string; typ byte; want error }{
		{"../evil", tar.TypeReg, ErrPathEscape}, {"/abs", tar.TypeReg, ErrPathEscape},
		{"a\\..\\..\\x", tar.TypeReg, ErrPathEscape}, {"CON", tar.TypeReg, ErrUnsupportedEntry},
		{"link", tar.TypeSymlink, ErrUnsupportedEntry}, {"dev", tar.TypeChar, ErrUnsupportedEntry},
	} { if _, err := Validate(mkTar(t, c.name, c.typ), DefaultLimits()); !errors.Is(err, c.want) { t.Fatalf("%s: %v", c.name, err) } }
}
func TestValidateLimitsAndPax(t *testing.T) {
	// 条目数 3 > 2 -> ErrArchiveTooLarge；单条目 65MiB -> ErrArchiveTooLarge
	// PAX 长名扩展示例通过（合法）
}
func TestUnpackRevalidatesAndCleans(t *testing.T) {
	// 绕过 Validate 构造坏 tar -> Unpack 仍拒绝；wantTarSHA 不符 -> ErrTarSHAMismatch；dst 无残留
}
func TestSaveValidatesBeforeCommit(t *testing.T) {
	// 含 ../ 的 tar -> ErrPathEscape，sources/ 不落盘，DB 无行
}
```
- [ ] **Step 2: 运行** → FAIL（`undefined: Validate`）。
- [ ] **Step 3: 实现**（Windows 名称规则见 spec §25.1；`Save` 流式 + 先 Validate 再落盘；`ContentSHA` 用排序后的 `path\0sha\n` 序列化）。
- [ ] **Step 4: 覆盖清单**：上传 >256MiB → `ErrTooLarge`（HTTP 413 在 Task 8）；解包总量 >512MiB；hardlink/FIFO；大小写碰撞 `A.txt`/`a.txt`。
- [ ] **Step 5: 提交** `git add internal/source && git commit -m "feat: add validated source snapshots"`

---

## Task 4: 构建后端（一期只做 windows-ci）

**Files:** `internal/buildbackend/{backend.go,windows.go,windows_test.go}`

**Interfaces:**
```go
type Request struct{ RunID, Project, SourceDir, CIJSON string; Env map[string]string; Timeout time.Duration }
type Result struct{ ProductsDir, ManifestPath, LogPath, EnvFingerprint string }
type Backend interface{ Name() string; Build(ctx, Request) (Result, error); EnvFingerprint(ctx) (string, error) }
var ErrBuildFailed, ErrBuildInfra error
type ExecFn func(ctx context.Context, argv []string, stdin string) (stdout, stderr []byte, err error)
type WindowsCIConfig struct{ Host string; Port int; User, RemoteRoot, IdentityFile, KnownHosts string
    NetworkMode, FirewallMode string; AllowRemoteLogin bool; BuildTimeout time.Duration }
func NewWindowsCI(cfg WindowsCIConfig) Backend
func newWindowsCI(cfg WindowsCIConfig, exec ExecFn) Backend
```
- [ ] **Step 1: 失败测试**
```go
func TestWindowsBuildSuccessAndCleanup(t *testing.T) {
	ex := &fakeExec{steps: []fakeStep{{stdout: "go1.27.5 darwin/amd64"}, {stdout: "built"}, {stdout: hex64("c") + "  hello-win.exe\n"}}}
	b := newWindowsCI(WindowsCIConfig{Host: "h", Port: 22, RemoteRoot: `C:\ci\runs`, BuildTimeout: time.Minute}, ex.fn)
	res, err := b.Build(ctx, Request{RunID: "20261216T010203-demo-abcd", Project: "demo", SourceDir: t.TempDir(), CIJSON: `{"build":[]}`})
	if err != nil { t.Fatal(err) }
	if res.EnvFingerprint == "" { t.Fatal("fingerprint from remote") }
	if !ex.cleaned() { t.Fatal("remote dir must be removed") }
}
func TestWindowsBuildClassification(t *testing.T) {
	// exit 1 -> errors.Is(err, ErrBuildFailed) 且 !errors.Is(err, ErrBuildInfra)（双向断言）
	// ssh timeout -> ErrBuildInfra 且 !ErrBuildFailed
	// 产物缺失 / sha 不符 -> ErrBuildFailed
}
func TestWindowsBuildRejectsInjectionAndSerializes(t *testing.T) {
	// RunID "a;b"/"a&&b"/"a`b" -> 错误且 fake 未执行；两个并发 Build 不重叠
}
```
- [ ] **Step 2: 运行** → FAIL（`undefined: newWindowsCI`）。
- [ ] **Step 3: 实现**（命令白名单、变量 stdin、`-i`/`IdentitiesOnly`/`StrictHostKeyChecking`/`UserKnownHostsFile`；超时后远端 `taskkill /T` 并清目录；`EnvFingerprint` = `go version` + Git Bash 版本）。
- [ ] **Step 4: 覆盖清单**：清理在失败路径也执行；`RemoteRoot` 下目录名只允许 runID 正则。
- [ ] **Step 5: 提交** `git add internal/buildbackend && git commit -m "feat: add windows ci build backend"`

---

## Task 5: 宿主 wrapper 接入、平台化 ISO、preflight 与配置字段

**Files:** `internal/pvetransport/{ssh.go,wrapper.go,wrapper_test.go}`、`internal/staging/{iso.go,linux.go,builder_test.go}`、`internal/preflight/preflight.go`、`internal/config/config.go`

**Interfaces:**
```go
func (t *SSHTransport) HostVerb(ctx, verb string, args map[string]string, stdin []byte) ([]byte, error)
func LinuxBuilder() ISOBuilder           // xorriso
func DefaultBuilder() ISOBuilder         // runtime.GOOS
func CheckBuildChain(lookup func(string)(string,error), goos string) Item
// config 新增扁平字段：IdentityFile, KnownHosts, MirrorRoot, BackupWindow, StateDir, Addr, TLSCert, TLSKey
```
- [ ] **Step 1: 失败测试**
```go
func TestHostVerbProtocol(t *testing.T) {
	// 未知动词 -> ErrTokenInvalid
	// 参数含 ".." / 绝对路径 -> ErrTokenInvalid
	// 成功调用的 argv 必须恰好是 sudo pve-ci-host <verb>，且带 -i/-o IdentitiesOnly=yes/-o StrictHostKeyChecking=yes
}
func TestDefaultBuilderPerPlatform(t *testing.T) {
	// linux 非 nil 且命令为 xorriso；darwin 走 HdiutilBuilder（用 lookup 注入断言可执行名）
}
func TestCheckBuildChainPerPlatform(t *testing.T) {
	// linux：go/bash/xorriso 即可 ok，不要求 hdiutil/go-winres/python3/shasum
}
```
- [ ] **Step 2: 运行** → FAIL（`undefined: HostVerb`）。
- [ ] **Step 3: 实现**：`scriptDefs` 全部改为 wrapper 动词；镜像根用 `cfg.MirrorRoot` 常量传入 wrapper（wrapper 侧仍是固定前缀校验）；`mirrorRoot` 从 `internal/pipeline/run.go` 的常量改为 `Deps.Cfg.MirrorRoot`；preflight 的 `CheckLogMirror`/`CheckBackupWindow` 读配置；`CheckBuildChain` 签名加 `goos` 并同步调用点与现有测试。
- [ ] **Step 4: 覆盖清单**：`iso-put` 走 `pvesm alloc` + 流式写；`exposure-probe` 的 IP 来自 guest 时必须在 CI 网段内（负向测试）。
- [ ] **Step 5: 提交** `git add internal/pvetransport internal/staging internal/preflight internal/config internal/pipeline && git commit -m "feat: route host ops through pve-ci-host"`

---

## Task 6: verdict/cliexit、脱敏与 runner 抽取

**Files:** `internal/verdict/verdict.go`、`internal/cliexit/cliexit.go`、`internal/archive/redact.go`、`internal/runner/{runner.go,runner_test.go}`；Move `cmd/pve-ci/products.go` + `products_test.go` → `internal/pipeline`；Modify `cmd/pve-ci/run_cmd.go`、`internal/pipeline/run.go`

**Interfaces:**
```go
// verdict 新增：BuildFailed/BuildInfraFailed/QueueRefused/ConfigInvalid/Internal
func CodeForClass(class string) int // 10/20/22/30/50
type Request struct{ RunID, Project, SourceDir, CIJSONPath string; VMID int; Flags pipeline.RunOptions }
type Deps struct{ T pvetransport.Transport; L *ledger.Ledger; Cache *pipeline.Cache; StateDir string
    Cfg *config.Config; Backend buildbackend.Backend; Now func() time.Time; Loc *time.Location; Emit io.Writer }
func New(d Deps) *Runner
func (r *Runner) Run(ctx, Request) (Result, error)
```
- [ ] **Step 1: 失败测试**
```go
func TestFailureClassExitCodes(t *testing.T) {
	for _, c := range []struct{ c string; code int }{{verdict.BuildFailed,10},{verdict.BuildInfraFailed,20},
		{verdict.QueueRefused,22},{verdict.ConfigInvalid,30},{verdict.Internal,50}} {
		if CodeForClass(c.c) != c.code { t.Fatalf("%s", c.c) }
	}
}
func TestRedactTokensNotEvidence(t *testing.T) {
	in := "PVEAPIToken=root@pam!ci=secret Authorization: Bearer abc -----BEGIN OPENSSH PRIVATE KEY-----\npreChecksSha=" + hex64("d")
	out := string(archive.Redact([]byte(in)))
	if strings.Contains(out, "secret") || strings.Contains(out, "abc") { t.Fatalf("leak: %q", out) }
	if !strings.Contains(out, hex64("d")) { t.Fatal("evidence digests must survive redaction") }
}
func TestRunnerOverridesRepoDirAndVMID(t *testing.T) { /* SourceDir 覆盖；clone VMID == 注入值 */ }
func TestLedgerFailureStopsDestroy(t *testing.T) { /* Append 错误 -> QmDestroy 未被调用，verdict != passed */ }
func TestTeardownDestroysBeforeISODelete(t *testing.T) { /* ISO 删除失败仍 destroy；两段都有事件 */ }
func TestArchiveWrittenRedacted(t *testing.T) { /* 落盘内容不含 token */ }
```
- [ ] **Step 2: 运行** → FAIL（`undefined: verdict.BuildFailed`）。
- [ ] **Step 3: 实现**：`Code(v)` 保留但内部走 `CodeForClass`（`internal` 用 50，避免与 40 冲突；更新 `skill/references/errors.md`）；redact 扩规则但**移除 64 hex**（保护证据摘要），并加 `archive.Redact` 落盘调用；`Deps.Backend`；`AllocateVMID` 注入；破坏性阶段 ledger 错误上浮；teardown 顺序；`FileReadAll` 上限 64MiB/文件、512MiB/run；无 `.git` 时用文件清单算 `source_digest`。
  旧破坏性路径（`supervisor.go`、`spare.go`、`reap.go`）一并改：先写意图再执行，Append 失败即中止。
- [ ] **Step 4: 运行**：`go test ./internal/runner ./internal/pipeline ./internal/verdict ./internal/cliexit ./cmd/pve-ci -v` → PASS（`TestBuildFailureCarriesReason` 期望更新为新类，属语义修订）。
- [ ] **Step 5: 提交** `git add internal cmd && git commit -m "feat: extend failure classes, redact at write, extract runner"`

---

## Task 7: 队列、worker、VMID、合并、reconcile、reaper、重试预算

**Files:** `internal/worker/{worker.go,queue.go,vmid.go,coalesce.go,reconcile.go,reap.go,worker_test.go}`；`cmd/pve-ci/main.go`

**Interfaces:**
```go
type Config struct{ Cluster string; Interval, ReconcileInterval, RunDeadline, StopGrace time.Duration }
type Outcome struct{ RunID, State string; Verdict []byte }
type Report struct{ Aborted, Reaped, OrphanISOs []string }
type Action struct{ VMID int; Kind, Reason string }
type SubmitParams struct{ Project, Actor, TarSHA, ConfigSHA, FlagsJSON, IdempotencyKey, RequestHash string; Priority int }
func New(st *store.Store, r *runner.Runner, t pvetransport.Transport, cfg Config) *Worker
func (w *Worker) Run(ctx) error
func (w *Worker) RunOnce(ctx) (Outcome, error)
func (w *Worker) Reconcile(ctx) (Report, error)
func (w *Worker) Reap(ctx, dryRun bool) ([]Action, error)
```
- [ ] **Step 1: 失败测试**
```go
func TestVMIDReleaseOnCloneFailure(t *testing.T) { /* 下次 Allocate 复用同号 */ }
func TestRestartAbortsBuildingWithoutDuplicateVM(t *testing.T) { /* 不 clone、终态 aborted、无新 VM */ }
func TestCoalesceRequiresSameFlags(t *testing.T) { /* 同 content+config 但 flags 不同 -> 两个 run */ }
func TestReapOnlyHmacMarked(t *testing.T) { /* 无标记/坏 HMAC 不销毁，只告警 */ }
```
- [ ] **Step 2: 运行** → FAIL（`undefined: New`）。
- [ ] **Step 3: 实现**：合并键 = `project + content_sha + config_sha + flags_json`；`attached` 用 `runs.state='attached'` **不新增状态值**，改用 `attached_to` 字段记录 leader（状态仍是 queued/attached）；重启判据 = lease `instance_id` 非本代；`Reconcile` 三类；`Reap` 三级证据；`build_infra_failed` 重试在这里（最多 2 次，退避 30s/2m，复用同一 VMID）；server 启动接线 + 启动 Reconcile + SIGTERM 先置 cancel 再等 `StopGrace`。
- [ ] **Step 4: 覆盖清单**：`TestCandidateCrash`（钩子在 `verdict_candidate` 落盘后 `kill -9`，重启后 aborted）；aging（等 1h 提升 1 级）；`Release` 后号可复用；`Reconcile` 的 ISO 残留。
- [ ] **Step 5: 提交** `git add internal/worker cmd && git commit -m "feat: add worker, coalescing and reconcile"`

---

## Task 8: HTTP API 与客户端 CLI

**Files:** `internal/server/{server.go,handlers_runs.go,handlers_source.go,handlers_admin.go,server_test.go}`、`internal/client/{client.go,client_test.go}`、`cmd/pve-ci/{client_cmd.go,main.go}`

**Interfaces:** 路由 `/healthz`、`/readyz`、`/v1/login|logout`、`/v1/source-snapshots`、`/v1/runs`、`/v1/runs/{id}`、`/wait`、`/events`、`/logs/{step}`、`/artifacts/{n}`、`/cancel`、`/v1/projects`(POST/GET)、`/v1/projects/{id}/members`、`/v1/projects/{id}/ci-configs`、`/v1/admin/clusters`、`/v1/admin/tokens`、`/v1/admin/reap`、`/v1/capacity`、`/v1/audit`。
客户端：`login`、`project create`、`cluster add`、`config publish`、`snapshot upload`、`run submit|wait|logs|artifacts`、`token create|revoke|list`、`user add`；旗标 `--no-cache`、`--no-spare`、`--force`、`--cacert`、`--server`。

- [ ] **Step 1: 失败测试**
```go
func TestSubmitContract(t *testing.T) {
	// 缺 Idempotency-Key -> 422；同键同 body -> 同一 runId；同键不同 body -> 409
	// 快照超 256MiB -> 413；跨项目快照 -> 403
}
func TestCSRFOnlyForCookieSessions(t *testing.T) {
	// cookie 会话写请求无 X-CSRF-Token -> 403；Bearer PAT 写请求无 CSRF -> 通过
}
func TestReadEndpointsProjectScoped(t *testing.T) { /* B 项目 token 读 A -> 403；本项目 viewer -> 200 */ }
func TestArtifactsHeaderAndRedaction(t *testing.T) { /* X-Archive-SHA256 == 原文 sha；body 不含 token */ }
func TestAuditEndpointGate(t *testing.T) { /* admin 200；runner 403 */ }
func TestSnapshotCINotExecuted(t *testing.T) {
	// 快照里放 {"steps":[]} 弱化配置；注册表 config_sha 才是执行配置（runner 读注册表，测试断言）
}
```
- [ ] **Step 2: 运行** → FAIL（`undefined: New`）。
- [ ] **Step 3: 实现**（中间件：限流（登录单独）→ 认证 → 项目成员/角色 → CSRF（仅 cookie）→ handler；错误闭集；写操作审计；出口统一脱敏；归档响应头带原文 sha）。
- [ ] **Step 4: 覆盖清单**：`/v1/projects/{id}/members` 仅 project admin；`/v1/admin/*` 仅 org admin；`410/404` 语义；`--no-cache/--no-spare` 映射到 run Flags。
- [ ] **Step 5: 提交** `git add internal/server internal/client cmd && git commit -m "feat: add http api and client cli"`

---

## Task 9: 日志轮转与归档 GC

**Files:** `internal/logging/{rotate.go,rotate_test.go}`、`internal/archive/gc.go`、`gc_test.go`

**Interfaces:** `func Open(path string, maxBytes int64, maxFiles int) (*Writer, error)`；`func Collect(dir string, retain time.Duration, now time.Time, referenced map[string]bool) ([]string, error)`

- [ ] **Step 1: 失败测试**：超 `maxBytes` 轮转；`maxFiles` 外删除；压缩文件可读；GC 删超期成功归档、保留失败现场与 `steps/*.log`。
- [ ] **Step 2: 运行** → FAIL（`undefined: Open`）。
- [ ] **Step 3: 实现**（按天压缩；GC 保留期 30 天 + 磁盘水位，最旧成功归档优先）。
- [ ] **Step 4: 提交** `git add internal/logging internal/archive && git commit -m "feat: add rotation and archive gc"`

---

## Task 10: 内嵌只读 UI

**Files:** `web/{index.html,static/app.css,embed.go}`、`internal/server/{ui.go,ui_test.go}`

- [ ] **Step 1: 失败测试**：未登录 `GET /` → 302；登录后 200 且含 run 行；未登录 `GET /static/app.css` → 302。
- [ ] **Step 2-3: 实现**（`//go:embed index.html static/*`；日志尾部与容量取 Task 8 接口）。
- [ ] **Step 4: 提交** `git add web internal/server && git commit -m "feat: add embedded ui"`

---

## Task 11: 配置字段、LXC 部署、备份与升级

**Files:** `deploy/lxc/{pve-ci.service,pve-ci-backup.service,pve-ci-backup.timer,config.example.json,install.md,backup.sh,tls.sh}`；Modify `internal/config/config.go`、`config_test.go`、`internal/secrets/secrets.go`、`cmd/pve-ci/main.go`、`.gitignore`

- [ ] **Step 1: 失败测试**
```go
func TestConfigExampleAndUnknownFields(t *testing.T) {
	if _, err := config.Load("deploy/lxc/config.example.json"); err != nil { t.Fatal(err) }
	// 临时文件写一个未知字段 -> Load 必须报错（用 t.TempDir 造，不写仓库）
}
func TestSecretsCreateIsExclusiveAndChecksMode(t *testing.T) {
	// 并发两次 LoadOrCreate -> 同一把 key；已有 0644 文件 -> 错误
}
```
- [ ] **Step 2: 运行** → FAIL（文件不存在）。
- [ ] **Step 3: 实现**
  配置**保持扁平**，只新增 `IdentityFile/KnownHosts/MirrorRoot/BackupWindow/StateDir/Addr/TLSCert/TLSKey/ArchiveRetentionDays`；`--state-dir` > `PVE_CI_STATE_DIR` > 配置，优先级写进 `install.md`。unit：`User=pve-ci`、`StateDirectory=pve-ci`、`StateDirectoryMode=0700`、`Environment=PVE_CI_STATE_DIR=/var/lib/pve-ci`、`TimeoutStopSec=600`、`RestartSec=10`、备份 timer `Persistent=true` + `OnFailure`。HMAC key 落 `<stateDir>/reap-hmac.key`，`LoadOrCreate` 改 `O_CREAT|O_EXCL` 并校验 0600/属主；4 个调用点同步。`server migrate` + 启动校验 `schema_version`（不匹配拒绝启动）。备份含 DB、归档、账本、HMAC key、PVE key、known_hosts、TLS。`deploy/scheduler/*` 与 `deploy/launchd/*` 标注 v1/macOS-only，不得在 LXC 安装。
- [ ] **Step 4: 覆盖清单**：`migrate` 两次幂等；备份恢复后 `PRAGMA integrity_check` ok 且 key fingerprint 一致；LXC 前置含 `sqlite3`、`xorriso`。
- [ ] **Step 5: 提交** `git add deploy/lxc internal cmd .gitignore && git commit -m "feat: add config, lxc units, backup and migrate"`

---

## Task 12: hello-win 全链路验收

**Files:** `deploy/lxc/acceptance-phase1.md`、`scripts/acceptance/gen-log.sh`

- [ ] **Step 1**：CLI 建 project `hello-win`、注册集群、发布 `examples/hello-win/ci.json`（记 `config_sha`）；起 server（内网监听 + TLS）。
- [ ] **Step 2 正向**：`run submit --no-cache --no-spare`，断言 `status=passed`、`evidence=this-run`、`cleanup.destroyed/isoDeleted=true`、events 含 `clone`、artifacts `X-Archive-SHA256` == 本地 shasum、body 已脱敏。
- [ ] **Step 3 负向（固定期望）**
```text
测试失败      -min-build 99999        -> failed/test_failed/10
构建守卫失败  -o bin/other.exe        -> failed/build_failed/10，无 clone 事件
构建机不可达  错端口                  -> build_infra_failed/20，重试 2 次后终止
事件写失败    注入 store 错误         -> internal/50，未调用 destroy
快照 ../      构造 tar                -> 413? 400 path_escape（上传即拒绝，无 run）
跨项目快照/读取 两个项目两把 token    -> 403 + 审计行
取消他人 run  runner token            -> 403，状态不变
无 CSRF       cookie 会话直连         -> 403
VM 出站       guest 访问外网          -> 网关拒绝
candidate 崩  钩子 kill -9            -> aborted，无第二台 VM
同内容并发    两 agent 同 sha         -> 1 leader + 1 attached
不同内容并发  两个 sha                -> 串行两个 run
```
- [ ] **Step 4**：`gen-log.sh` 造 >50MiB 日志验证轮转/压缩/保留；写事务中备份→删状态→恢复→`integrity_check`→历史可读→key fingerprint 一致；演练升级与回滚；复核构建机防火墙残余风险。
- [ ] **Step 5: 提交** `git add deploy/lxc/acceptance-phase1.md scripts/acceptance && git commit -m "test: record phase-1 acceptance"`

---

## Task 13: 通用化与开源收口

**Files:** `SECURITY.md`、`CONTRIBUTING.md`、`examples/README.md`、`.github/workflows/ci.yml`、`scripts/audit-generic.sh`、`.gitignore`、`CHANGELOG.md`

- [ ] **Step 1**：审计脚本扫描 `internal/`、`cmd/` 的内网网段、绝对 home、用户名、公司名、项目名；白名单 `C:\ci\`、`testdata/`、`examples/`、`docs/`、脱敏样本正则字面量；`/mnt/` 与 `pve-manager/9.3` 也在扫描项。
- [ ] **Step 2**：运行，预期非 0，列出夹具（`internal/ciproj/ciproj_test.go` 等）。
- [ ] **Step 3**：夹具改占位值（`/tmp/example-project`、`build-host`、`demo`），脱敏样本移 `testdata/`；SECURITY 写构建机防火墙例外、wrapper 边界、`local` 后端二期与凭据同用户风险、审计哈希链未做；CI 跑 `gofmt -l`、`go vet`、`go test`、audit、`gitleaks`（固定版本）。
- [ ] **Step 4**：Linux 与 macOS 各跑 `go test ./...`、`make build`、`dist/pve-ci --version`。
- [ ] **Step 5: 提交** `git add -A && git commit -m "chore: release gate and security notes"`