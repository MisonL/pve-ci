# pve-ci v3 一期实施计划（LXC 单机）

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 在 PVE 的 LXC 里跑一个 `pve-ci server` 单进程，用 SQLite + 本地目录提供 API/UI/调度/内嵌 worker，只接 demoapp 一个项目，构建走已搭建的 Windows CI 实例，跑通“提交 → 构建 → 克隆 VM → 测试 → verdict → 销毁 → 归档”全链路。

**Architecture:** 默认单进程：`server` 提供 HTTP API/UI 与本地账号；`store` 用 SQLite 保存 run/事件/租约/VMID/用户；`runner` 包装现有 v1 pipeline；`worker` 在进程内领取 run、分配 VMID、复用 `pvetransport` 与 guest 步骤；`buildbackend` 先实现 `local` 与 `windows-ci`；`scheduler` 进程内 cron；日志按大小/天数轮转。Postgres/对象存储/远程 worker/审批/通知/外部 IdP 不在本期。

**Tech Stack:** Go 1.27；`net/http`；`database/sql` + `modernc.org/sqlite`（纯 Go，无 CGO）；现有 `internal/pipeline`、`internal/pvetransport`、`internal/guestassets`；SQLite WAL；本地文件归档；systemd。

**Spec:** `docs/superpowers/specs/2026-12-15-pve-ci-v3-architecture-design.md`

## Global Constraints

- 一期只接 demoapp 一个项目、一个 PVE 集群；部署在 PVE LXC（unprivileged）；状态目录在 LXC 卷。
- 网络：LXC 管理口 `192.0.2.10` 接 `vmbr0`；CI 测试 VM 放隔离 NAT `vmbr-ci` + `198.51.100.0/24`（双网卡网关 CT `192.0.2.11`/`198.51.100.1`，默认无出站）。Windows CI 构建机支持两种模式：`lan`（默认，共享开发机/局域网可达，允许远程 SSH/RDP 登录，Windows 防火墙默认关闭，可切 allowlist）和 `nat`（专用 runner，独立网段；远程登录可经管理口/端口映射按需开放，Windows 防火墙仍默认关闭）；一期 demoapp 用 `lan` + 防火墙关闭、专用 SSH key、每轮独立目录、无 PVE 凭据、串行构建。
- 一期单集群 `maxParallel=1`（demoapp 实际 ci.json）；两个 agent 同源码合并/attach，不同源码排队；并发 2 留到二期容量验收。
- 一期补 TLS（内置自签证书 + CLI `--cacert`）、bootstrap 管理员/PAT、UI session；源码用客户端上传快照（demoapp 无远端）。
- 默认二进制 `pve-ci server`，SQLite + 本地目录；不引入 Postgres、对象存储、Redis、K8s、远程 worker、mTLS。
- 保留 v1 可信机制：两阶段 verdict、nonce/机器指纹、三段哈希、销毁证明、HMAC 所有权标记、写前账本、缓存单调序；测试失败永不自动重跑。
- PVE 凭据走专用 API token，最小权限（见 spec §16.2）；token 只放 0600 文件/systemd credential，不进 git/日志/聊天/Web。
- Windows CI 构建后端：不改 demoapp 的 `build.sh` 到 Linux；实例未就绪时 demoapp 全链路验收暂缓。
- 服务日志只记状态迁移/错误/关键决策/慢操作；单文件 50 MiB、保留 5 份、按天压缩、最长 14–30 天；`steps/*.log` 断言证据永不截断。
- 所有 HTTP 写操作要认证与角色校验；默认只监听内网/`127.0.0.1`；破坏性操作只允许 admin。
- 每个任务先写失败测试、看它失败、再实现；`go test ./...` 必须全绿。禁止为了让测试绿改断言/跳步/改账本。
- 提交信息用 `feat:`/`fix:`/`docs:`/`test:`/`chore:`；提交前看 `git status` 与 `git diff --cached`。
- 通用化/开源：核心（`internal/`、`cmd/`）不硬编码 demoapp、`windows-build-host`、内网 IP、绝对本地路径、用户名、盘符、凭据；这些都放配置/示例。模块路径一期改为 `github.com/MisonL/pve-ci`；示例用占位符，本地覆盖文件进 `.gitignore`；`go test ./...` 不依赖真实 PVE/Windows/网络。

## Review Focus

1. **server 重启/崩溃在 run 中间**：SQLite 里的 run 状态与 PVE 实况可能不一致；必须能判定 `unreachable/orphaned`，不重复建 VM、不把候选绿补成绿。测试放在 Task 4/Task 10。
2. **SQLite 并发写/磁盘满**：API 写与 worker 写同时发生、磁盘满时不能静默丢事件或继续破坏性操作。测试放在 Task 1/Task 4。
3. **Windows CI 返回缺失/错误产物**：必须哈希校验并拒绝进入 VM；构建超时/实例离线要分类。测试放在 Task 6。
4. **幂等重试**：agent 网络超时后同 `Idempotency-Key` 重试，必须返回同一 run；同键不同 body 409。测试放在 Task 3。
5. **角色边界**：runner 不能发布 ci 配置、不能取消他人 run；viewer 不能提交。测试放在 Task 2/Task 3。

---

## 文件结构

```
cmd/pve-ci/main.go                   # 增加 server/login 子命令；run 改为调用 internal/runner
internal/store/                      # SQLite schema + run/event/lease/vmid/user 查询
internal/auth/                       # 本地账号、角色、权限矩阵
internal/server/                     # HTTP API、认证中间件、UI 路由
internal/worker/                     # 进程内 worker、队列领取、VMID 分配
internal/runner/                     # 从 cmd/run_cmd.go 抽出的可复用运行入口
internal/buildbackend/               # BuildBackend 接口 + local + windows-ci
internal/scheduler/                  # 进程内 cron、错过策略
internal/logging/                    # 轮转 writer
internal/config/                     # 增加 server/cluster/roles 配置字段
web/                                 # 内嵌只读 UI（index.html + static）
deploy/lxc/                          # systemd unit、安装/备份脚本、配置样例
```

---

## Task 0: 一期前置（LXC / PVE token / Windows CI）

**Files:**
- Create: `deploy/lxc/README.md`（记录落点、资源、网络、备份）
- No Go code.

**Interfaces:**
- Produces: 可用的 LXC 主机、`~/.config/pve-ci/api-token`（0600）、Windows CI 实例地址/账号/工具链清单。

- [ ] **Step 0: 固定公开模块路径**
  `go.mod` 已改为 `module github.com/MisonL/pve-ci`，所有 Go import 已同步；运行 `go test ./...` 与 `go vet ./...` 应全绿。后续新增代码只用这个模块路径，不再出现 `example.local`。

- [ ] **Step 1: 确认 LXC 管理网络落点**
  记录：PVE `192.0.2.251`、LXC VMID（待选）、2 vCPU/2 GiB/30 GiB、管理地址 `192.0.2.10/23`、到 PVE 8006 与受限 SSH 的连通。LXC 加持久化静态路由 `198.51.100.0/24 via 192.0.2.11`（测试内网网关 CT）。

- [ ] **Step 2: 建隔离测试 NAT 网络**
  在 PVE 建一座无上行网桥 `vmbr-ci`（`198.51.100.0/24`）。部署双网卡网关 CT：管理口 `192.0.2.11` 接 `vmbr0`，测试口 `198.51.100.1` 接 `vmbr-ci`；配 DHCP/DNS 和默认拒绝的转发规则。PVE 不会因为新建网桥就自动 NAT；必须显式配 `ip_forward`/nftables。一期 demoapp 测试 VM **默认无出站**：只允许到网关的 DNS/DHCP，拒绝到办公网和互联网；需要 CP/依赖源的项目再按目的地址 allowlist 放行。验证测试 VM 能拿 DHCP、网关可达、访问办公网被拒。

- [ ] **Step 3: 确认 Windows CI 实例、模式与工具链**
  支持两种构建机模式：`lan`（默认，共享开发机 `windows-build-host` `192.0.2.19:8165`，局域网可达，允许远程 SSH/RDP 登录）和 `nat`（专用 build runner，独立网段；远程登录可经管理口/端口映射按需开放）。两种模式的防火墙**默认都关闭**；需要收紧时切 allowlist，先加规则再启用。一期 demoapp 用 `lan` + 防火墙关闭。控制器在 LXC 生成专用 ed25519 key，公钥加到 Windows `C:\ProgramData\ssh\administrators_authorized_keys` 并收紧 ACL；不复用 Mac 的私钥。工具链实测：Go 1.27.5、Git Bash、Python 3.13、Git Bash `shasum`、`go-winres`（`D:\dev\go\bin`）；另建 `C:\ci\bin\python3` wrapper 指向真实 `Python313\python.exe`（商店 stub 不可用）。构建后端 PATH 必须含 `/usr/bin/core_perl`、`C:\ci\bin`、`Python313`、`D:\dev\go\bin`、Go bin。用 `C:\ci\runs\<runId>` 每轮独立目录，串行构建；冷构建约 7 分钟、热构建约 1 分钟，超时 20 分钟。验证一次完整 `bash scripts/build.sh` 产出 5 个 exe + bat + 非空 `SHA-256SUMS.txt`；未就绪则 Task 10 暂缓。

- [ ] **Step 4: 创建 PVE API 对象**
  按 spec §16.2 的对象/权限清单：只读盘点现有 user/pool/token/ACL → 创建 `pve-ci@pve`、池 `pve-ci`、角色 `PVECI`、token `pve-ci@pve!ci` → 验证只读 API → 在 900–999 做一次性 clone/start/stop/destroy → 记录 fingerprint。secret 只写 LXC 上 0600 文件；不打印。

- [ ] **Step 5: 准备 LXC 运行环境**
  安装 Go 1.27、git、xorriso/genisoimage；建 `/var/lib/pve-ci`、`/etc/pve-ci`；确认 systemd。

- [ ] **Step 6: Commit 文档**
  `git add deploy/lxc/README.md && git commit -m "docs: record phase-1 LXC and Windows CI prerequisites"`

---

## Task 1: SQLite 状态库

**Files:**
- Create: `internal/store/store.go`, `internal/store/schema.sql`, `internal/store/store_test.go`
- Modify: `go.mod`, `go.sum`（加入 `modernc.org/sqlite`）

**Interfaces:**
- Produces:
  - `type Store struct{ db *sql.DB }`
  - `func Open(path string) (*Store, error)`：打开 SQLite，设置 `PRAGMA journal_mode=WAL; busy_timeout=5000; foreign_keys=ON`，执行 schema。
  - `func (s *Store) Close() error`
  - `type Run struct { ID, Project, Actor, State, PreKey, FullKey, EnvFingerprint, IdempotencyKey, RequestHash string; CreatedAt, UpdatedAt time.Time; Deadline time.Time }`
  - `func (s *Store) CreateRun(ctx context.Context, r Run) error`
  - `func (s *Store) GetRun(ctx context.Context, id string) (Run, error)`
  - `func (s *Store) TransitionRun(ctx context.Context, id, from, to string) error`：CAS，状态不符返回 `ErrStateConflict`。
  - `type Event struct { RunID string; Epoch uint64; Seq uint64; TS time.Time; Type string; Payload json.RawMessage }`
  - `func (s *Store) AppendEvent(ctx context.Context, e Event) error`：`(run_id,epoch,seq)` 重复返回 `ErrDuplicateEvent`。
  - `func (s *Store) ListRuns(ctx context.Context, project string, limit int) ([]Run, error)`

**Step 1: Write the failing test**

```go
func TestStoreCreateGetAndCAS(t *testing.T) {
    st, err := Open(filepath.Join(t.TempDir(), "state.db"))
    if err != nil { t.Fatal(err) }
    defer st.Close()
    r := Run{ID: "r1", Project: "demoapp-uninstaller", Actor: "agent-a", State: "queued"}
    if err := st.CreateRun(context.Background(), r); err != nil { t.Fatal(err) }
    got, err := st.GetRun(context.Background(), "r1")
    if err != nil || got.State != "queued" { t.Fatalf("got=%+v err=%v", got, err) }
    if err := st.TransitionRun(context.Background(), "r1", "queued", "building"); err != nil { t.Fatal(err) }
    if err := st.TransitionRun(context.Background(), "r1", "queued", "building"); !errors.Is(err, ErrStateConflict) {
        t.Fatalf("second transition err=%v, want state conflict", err)
    }
}
```

**Step 2: Run test to verify it fails**

Run: `go test ./internal/store -run TestStoreCreateGetAndCAS -v`
Expected: FAIL，`undefined: Open`。

**Step 3: Implement schema + `Open/CreateRun/GetRun/TransitionRun`**

Schema 最小表：`runs`（id 主键；`source_sha`；`UNIQUE(actor, project, idempotency_key)`）、`events`（`PRIMARY KEY(run_id, epoch, seq)`）、`leases`、`vmid_alloc`（`UNIQUE(cluster_id, vmid)`）、`users`、`sessions`、`tokens`、`source_snapshots`、`projects`、`ci_configs`。`TransitionRun` 用 `UPDATE ... WHERE id=? AND state=?`，`RowsAffected=0` 返回 `ErrStateConflict`。

- [ ] **Step 4: Add idempotency and event tests**

```go
func TestIdempotencyUniqueAndEventSequence(t *testing.T) {
    // 同 (actor, project, key) 第二次 CreateRun 返回 ErrIdempotencyConflict；
    // 同 (run,epoch,seq) 第二次 AppendEvent 返回 ErrDuplicateEvent。
}
```

Run: `go test ./internal/store -run 'TestIdempotency|TestEvent' -v`
Expected: PASS。

- [ ] **Step 5: Run package tests and commit**

Run: `go test ./internal/store -v`
Expected: PASS。
`git add internal/store go.mod go.sum && git commit -m "feat: add SQLite state store for v3 server"`

---

## Task 2: 本地账号、角色与权限矩阵

**Files:**
- Create: `internal/auth/auth.go`, `internal/auth/local.go`, `internal/auth/roles.go`, `internal/auth/auth_test.go`

**Interfaces:**
- Produces:
  - `type Role string`：`viewer/runner/maintainer/project_admin/org_admin/auditor`
  - `type Action string`：`submit_run/cancel_own/cancel_other/publish_config/manage_members/reap/destroy/read_audit`
  - `type Subject struct { ID, Name string; Role Role }`
  - `func Allowed(role Role, action Action) bool`
  - `type Provider interface { Authenticate(ctx context.Context, username, password string) (Subject, error) }`
  - `func NewLocal(path string) (*LocalProvider, error)`；密码用 `crypto/pbkdf2`（SHA-256，210000 次，16 字节 salt），存 `users` 表；失败 5 次锁定 5 分钟。
  - `func (l *LocalProvider) CreateUser(ctx context.Context, username, password string, role Role) (Subject, error)`：bootstrap/管理员建号，密码只从参数/终端读，不落日志。

**Step 1: Write the failing tests**

```go
func TestRoleMatrix(t *testing.T) {
    cases := []struct{ role Role; action Action; want bool }{
        {RoleViewer, ActionSubmitRun, false},
        {RoleRunner, ActionSubmitRun, true},
        {RoleRunner, ActionPublishConfig, false},
        {RoleMaintainer, ActionPublishConfig, true},
        {RoleProjectAdmin, ActionReap, false},
        {RoleOrgAdmin, ActionReap, true},
    }
    for _, c := range cases {
        if got := Allowed(c.role, c.action); got != c.want {
            t.Errorf("Allowed(%s,%s)=%v want %v", c.role, c.action, got, c.want)
        }
    }
}
```

**Step 2: Run to verify it fails**

Run: `go test ./internal/auth -run TestRoleMatrix -v`
Expected: FAIL，`undefined: Allowed`。

**Step 3: Implement `Role/Action/Allowed` 和本地密码校验**

`LocalProvider` 从 store 的 `users` 表读取 `password_hash/salt/iterations`；`Authenticate` 用常量时间比较；失败计数与锁定窗口写内存/DB。

- [ ] **Step 4: Add password and lockout tests**

```go
func TestLocalProviderPasswordAndBootstrap(t *testing.T) {
    // CreateUser("admin","...",RoleOrgAdmin) 后可 Authenticate；
    // 错 5 次后第 6 次返回 ErrLocked；管理员 Reset 后可登录；
    // 重复用户名返回 ErrUserExists。
}
```

Run: `go test ./internal/auth -v`
Expected: PASS。

- [ ] **Step 5: Commit**

`git add internal/auth && git commit -m "feat: add local auth provider and role matrix"`

---

## Task 3: HTTP API、认证中间件、幂等提交

**Files:**
- Create: `internal/server/server.go`, `internal/server/routes.go`, `internal/server/auth_mw.go`, `internal/server/handlers_runs.go`, `internal/server/handlers_sources.go`, `internal/server/handlers_auth.go`, `internal/server/server_test.go`
- Modify: `cmd/pve-ci/main.go`（增加 `server`、`user add`、`token create` 子命令）

**Interfaces:**
- Consumes: `store.Store`, `auth.Provider`, `auth.Allowed`。
- Produces:
  - `type Config struct { Addr, TLSAddr, TLSCert, TLSKey, StateDir string; Store *store.Store; Auth auth.Provider; Version string; MaxSourceBytes int64 }`
  - `func New(cfg Config) (*Server, error)`
  - `func (s *Server) Handler() http.Handler`
  - 路由：`GET /healthz`、`POST /v1/source-snapshots`、`POST /v1/login`、`POST /v1/logout`、`POST /v1/runs`、`GET /v1/runs/{id}`、`POST /v1/runs/{id}/cancel`、`GET /v1/runs`、`GET /v1/projects/{id}/members`、`POST /v1/projects/{id}/ci-configs`（maintainer 发布原始 ci.json，返回 config_sha）、`POST /v1/admin/clusters`（admin 注册集群）、`GET /v1/audit`。
  - 认证：API 用 `Authorization: Bearer <token>`；token 存 `tokens` 表（SHA-256 哈希 + 项目 + scope）。UI 登录用 `pve_ci_session`（HttpOnly/Secure/SameSite=Strict），session 存 `sessions` 表。
  - 源码上传：`POST /v1/source-snapshots` 收 tar（`application/x-tar`，上限 `MaxSourceBytes`），流式计算 sha256，原子落到 `sources/<sha>/source.tar`，返回 `{"sha256":...,"size":...}`。
  - 提交 body：`{"project":"demoapp-uninstaller","source":{"mode":"snapshot","sha256":"..."},"ciConfigVersion":"...","flags":{"coalesce":true}}`；幂等键从 `Idempotency-Key` 读取。
  - CLI：`pve-ci user add --username --role`（密码从终端读）、`pve-ci token create --project --scope`（token 只打印一次）、`pve-ci config publish --project --file`、`pve-ci project create`、`pve-ci cluster add`。

**Step 1: Write failing handler tests**

```go
func TestSourceSnapshotDigestAndSubmit(t *testing.T) {
    srv := newTestServer(t)
    // 上传 tar -> 200 + sha256；同内容再传 -> 同一 sha；
    // 提交 source.sha256 -> 202；不存在的 sha -> 422。
}

func TestSubmitRunAuthIdempotencyAndConflict(t *testing.T) {
    srv := newTestServer(t)
    // 无 token -> 401
    // viewer token -> 403
    // runner token + Idempotency-Key k1 -> 202, run id r1
    // 同 key 同 body -> 200, 同一 r1
    // 同 key 不同 body -> 409
}

func TestLoginSetsSecureSession(t *testing.T) {
    srv := newTestServerTLS(t)
    // POST /v1/login 正确密码 -> Set-Cookie 含 HttpOnly/Secure/SameSite=Strict；
    // 错误密码 -> 401；GET / 带 cookie -> 200。
}
```

**Step 2: Run to verify it fails**

Run: `go test ./internal/server -run TestSubmitRun -v`
Expected: FAIL，路由/`New` 未定义。

**Step 3: Implement server + middleware + sources + login + submit**

`POST /v1/source-snapshots`：认证/角色 → 限制大小 → 流式写临时文件 + sha256 → 原子 rename 到 `sources/<sha>/source.tar`。`POST /v1/login`：校验密码 → 生成 32 字节随机 session → 存 hash → Set-Cookie；`POST /v1/logout` 删除。`POST /v1/runs`：认证 → 角色/配额 → 校验项目/配置摘要/源码快照存在 → 用 `request_hash` + idempotency key 查/建 run；返回 `202` + `{"runId":...}`。`cancel` 只置 `cancel_requested`，终态返回 200 no-op。

- [ ] **Step 4: Add role/audit/source tests and run all server tests**

Run: `go test ./internal/server -v`
Expected: PASS。

- [ ] **Step 5: Wire CLI and TLS**

`pve-ci server`：`--addr`、`--tls-addr`、`--tls-cert`、`--tls-key`、`--state-dir`、`--config`；启动 HTTPS，`127.0.0.1` 才允许 HTTP；`signal.NotifyContext` 优雅退出。
`pve-ci user add` / `pve-ci token create` / `pve-ci project create` / `pve-ci cluster add` / `pve-ci config publish`：读写同一 state dir；密码/token 不进 argv、不打印日志。

Run: `go build ./cmd/pve-ci && go test ./internal/server ./internal/auth -v`
Expected: build OK；PASS。

- [ ] **Step 6: Commit**

`git add internal/server cmd/pve-ci/main.go && git commit -m "feat: add authenticated run API with idempotency"`

---

## Task 4: 队列、worker 循环、VMID 分配

**Files:**
- Create: `internal/worker/worker.go`, `internal/worker/vmid.go`, `internal/worker/worker_test.go`
- Modify: `internal/store/store.go`（queue/vmid 查询）

**Interfaces:**
- Consumes: `store.Store`, `runner.Runner`（Task 5）、`pvetransport.Transport`。
- Produces:
  - `type Worker struct { Store *store.Store; Runner *runner.Runner; Cluster string; Interval time.Duration }`
  - `func (w *Worker) Run(ctx context.Context) error`：循环领取 `queued` run，CAS 到 `building`，执行，写终态。
  - `func (w *Worker) RunOnce(ctx context.Context) (bool, error)`
  - `type Allocator struct { Store *store.Store; Cluster string; Start, End int }`
  - `func (a *Allocator) Allocate(ctx context.Context, runID string) (int, error)`：事务内挑空闲 VMID，插 `vmid_alloc`，唯一冲突重试。
  - `func (a *Allocator) Release(ctx context.Context, vmid int, runID string) error`：仅当 `run_id` 匹配且状态非 retained。

**Step 1: Write failing tests**

```go
func TestQueuePriorityAndSingleActiveRun(t *testing.T) {
    // 插入 batch 与 interactive 两个 queued run，Next 先返回 interactive；
    // 同一 cluster 第二次 Next 在第一个未终结时返回 ErrNoSlot。
}
```

```go
func TestVMIDAllocateUniqueAndRelease(t *testing.T) {
    // 并发 Allocate 两次得到不同 vmid；Release 后号码可复用；
    // 错误 runID 的 Release 返回 ErrNotOwner。
}
```

**Step 2: Run to verify they fail**

Run: `go test ./internal/worker -run 'TestQueue|TestVMID' -v`
Expected: FAIL，类型未定义。

**Step 3: Implement queue/vmid/worker loop**

队列按 `priority` + `created_at` 排序；单集群 active run 用 `runs` 的部分唯一索引或 `leases` 表约束。`RunOnce` 领到 run 后先写 `run_started` 事件，按 `source_sha` 把 `sources/<sha>/source.tar` 解包到 `runs/<id>/source/`，再调用 `Runner.Run`；终态写 `verdict_final`，释放 VMID（保现场除外）。

- [ ] **Step 4: Add restart-orphan test**

```go
func TestWorkerRestartDoesNotDuplicateVM(t *testing.T) {
    // 模拟 run 在 building 且 lease 过期、无 VM 记录 -> 标 unreachable；
    // 再次 RunOnce 不重新建 VM，只进入 reconcile/terminal。
}
```

Run: `go test ./internal/worker -v`
Expected: PASS。

- [ ] **Step 5: Commit**

`git add internal/worker internal/store && git commit -m "feat: add in-process worker queue and VMID allocator"`

---

## Task 5: 抽出可复用 runner

**Files:**
- Create: `internal/runner/runner.go`, `internal/runner/identity.go`, `internal/runner/runner_test.go`
- Modify: `cmd/pve-ci/run_cmd.go`（改为调用 `runner`，保留 flags/输出）

**Interfaces:**
- Consumes: `pipeline.Deps`、`config.Config`、`ciproj.Project`、`pvetransport.Transport`。
- Produces:
  - `type Request struct { Project, SourceDir, CIFile, RunID string; Flags RunOptions }`：`SourceDir` 是服务端 `sources/<sha>/source.tar` 解包后的工作树；`CIFile` 是注册表物化的配置，不是快照里的 ci.json。
  - `type Runner struct { ... }`
  - `func New(deps Deps) (*Runner, error)`
  - `func (r *Runner) Run(ctx context.Context, req Request) (*verdict.Verdict, int)`
  - 把 `runMain`、`computeIdentityInputs`、`runBuild`、`runGuestStep`、`loadHMACKey` 从 `cmd/pve-ci` 移入 `internal/runner`；`cmd` 只做 flag 解析；runner 接受注入的 `BuildBackend`，不再硬编码 Mac 本机构建。
  - `pve-ci run --server <url> --cacert <pem>`：客户端把工作树打成 tar（含 `.git`/`testdata`，排除 `bin`/大二进制/已知密钥），上传 `/v1/source-snapshots`，再用返回 sha 提交 `/v1/runs`；本地 `--local` 行为不变。

**Step 1: Write failing test**

```go
func TestRunnerComputesIdentityAndReturnsVerdict(t *testing.T) {
    // 用 fake transport + temp state dir + 最小 ci.json；
    // 断言 PreKey/FullKey 非空、verdict.RunID 与请求一致、退出码与 verdict 一致。
}
```

**Step 2: Run to verify it fails**

Run: `go test ./internal/runner -run TestRunnerComputes -v`
Expected: FAIL，`undefined: New`。

**Step 3: Move code, keep behavior**

只搬移，不改 pipeline/verdict 语义；`cmd/pve-ci run` 的 stdout/stderr/退出码不变。现有 `run_cmd_test.go` 全部保留并继续绿。

- [ ] **Step 4: Run package + full suite**

Run: `go test ./internal/runner ./cmd/pve-ci ./internal/pipeline -v`
Expected: PASS。

- [ ] **Step 5: Commit**

`git add internal/runner cmd/pve-ci/run_cmd.go && git commit -m "refactor: extract reusable runner from run command"`

---

## Task 6: Windows CI 构建后端

**Files:**
- Create: `internal/buildbackend/backend.go`, `internal/buildbackend/local.go`, `internal/buildbackend/windowsci.go`, `internal/buildbackend/backend_test.go`

**Interfaces:**
- Produces:
  - `type Request struct { RunID, Project, SourceDir, CIJSONPath, WorkDir string; Env map[string]string; Timeout time.Duration }`
  - `type Result struct { ProductsDir, ProductsSHA, ManifestPath, LogPath string }`
  - `type Backend interface { Build(ctx context.Context, req Request) (Result, error) }`
  - `func NewLocal(workRoot string) Backend`
  - `type WindowsCIConfig struct { Host string; Port int; User, RemoteRoot, IdentityFile string; NetworkMode string; FirewallMode string; AllowRemoteLogin bool; BuildTimeout time.Duration }`：`NetworkMode=lan|nat`，`FirewallMode=off|allowlist`，默认 `lan/off/true`（局域网远程 SSH/RDP 可用）；`nat` 模式接独立网段。
  - `func NewWindowsCI(cfg WindowsCIConfig) Backend`：通过 Windows OpenSSH（`windows-build-host:8165`）执行固定 Git Bash 入口；源码/产物用 `scp` 传输到 `C:\ci\runs\<runId>`；跑 ci.json 的全部 build 步骤（`build.sh` + hang.exe），返回前在 bin 内校验 `SHA-256SUMS.txt`。固定 PATH：`/usr/bin/core_perl:/usr/bin:/c/ci/bin:/c/Users/demo/AppData/Local/Programs/Python/Python313:/d/dev/go/bin:/c/Program Files/Go/bin:$PATH`；Git Bash 用 `C:\Program Files\Git\bin\bash.exe`。实例无 PVE 凭据；`BuildTimeout` 默认 20 分钟。
  - 错误分类：`ErrBuildFailed`（编译/守卫失败，不重试）、`ErrBuildInfra`（实例离线/超时/传输失败，可重试）。

**Step 1: Write failing tests**

```go
func TestWindowsBackendRejectsMissingProducts(t *testing.T) {
    // 注入 fake SSH/SCP runner，模拟构建成功但 bin/ 为空；
    // Build 必须返回 ErrBuildFailed，不得返回空 Result。
}
```

```go
func TestWindowsBackendVerifiesProductSHA(t *testing.T) {
    // fake runner 返回的 SHA-256SUMS.txt 与文件不符，或清单为空 -> ErrBuildFailed；
    // 传输中断/SSH 超时 -> ErrBuildInfra。
}
```

**Step 2: Run to verify they fail**

Run: `go test ./internal/buildbackend -run 'TestWindows' -v`
Expected: FAIL，类型未定义。

**Step 3: Implement `local` 与 `windows-ci`**

`local`：在 `WorkDir` 执行 ci.json build 命令，收集产物；`windows-ci`：`scp` 源码 tar → SSH 用 Git Bash 跑全部 build 步骤 → `scp` 产物回 → 在 bin 内执行 `shasum -a 256 -c SHA-256SUMS.txt`。命令参数固定、路径白名单、无 shell 拼接；同一实例串行构建。

- [ ] **Step 4: Add timeout/offline test**

```go
func TestWindowsBackendTimeoutIsInfra(t *testing.T) {
    // fake runner 不返回；Build 在 deadline 返回 ErrBuildInfra。
}
```

Run: `go test ./internal/buildbackend -v`
Expected: PASS。

- [ ] **Step 5: Commit**

`git add internal/buildbackend && git commit -m "feat: add build backend interface with Windows CI support"`

---

## Task 7: 调度器与日志轮转

**Files:**
- Create: `internal/scheduler/scheduler.go`, `internal/scheduler/scheduler_test.go`, `internal/logging/rotate.go`, `internal/logging/rotate_test.go`

**Interfaces:**
- Produces:
  - `type Schedule struct { ID, Project, Cron, Timezone string; MissedPolicy string }`
  - `func (s *Scheduler) Next(now time.Time, sched Schedule) (time.Time, error)`
  - `func (s *Scheduler) Fire(ctx context.Context, sched Schedule, fire time.Time) error`：幂等键 `schedule:<id>:<fire UTC>`；重复触发返回已有 run。
  - `func NewRotatingWriter(path string, maxBytes int64, maxFiles int) io.WriteCloser`：单文件 50 MiB、保留 5 份、按天压缩/后缀；写入失败返回错误，不吞。

**Step 1: Write failing tests**

```go
func TestSchedulerMissedRunOnce(t *testing.T) {
    // 模拟停机跨过两次触发；恢复后只补一次，且同 fire 重复调用不产生第二个 run。
}
```

```go
func TestRotatingWriterMaxSizeAndFiles(t *testing.T) {
    // 写入超过 maxBytes 后生成新文件；文件数不超过 maxFiles；
    // 关闭后原文件可读、内容不丢。
}
```

**Step 2: Run to verify they fail**

Run: `go test ./internal/scheduler ./internal/logging -v`
Expected: FAIL，类型未定义。

**Step 3: Implement scheduler + rotating writer**

`Next` 用标准 5 段 cron（不引入第三方库）；时区用 `time.LoadLocation`；`Fire` 将触发写入 `schedule_fire` 唯一键后调用 worker。轮转 writer 用 `sync.Mutex` + 文件大小检查，压缩用 `compress/gzip`。

- [ ] **Step 4: Run tests**

Run: `go test ./internal/scheduler ./internal/logging -v`
Expected: PASS。

- [ ] **Step 5: Commit**

`git add internal/scheduler internal/logging && git commit -m "feat: add in-process scheduler and rotating logs"`

---

## Task 8: 内嵌只读 UI

**Files:**
- Create: `web/index.html`, `web/embed.go`, `internal/server/ui.go`, `internal/server/ui_test.go`

**Interfaces:**
- Produces:
  - `//go:embed index.html` 的 `web.Assets`；`GET /` 返回 HTML；`GET /static/*` 返回静态文件。
  - UI 只读：运行列表、状态、verdict 链接、日志尾部、容量；不提供 PVE 凭据/写操作。

**Step 1: Write failing test**

```go
func TestIndexRequiresAuthAndShowsRuns(t *testing.T) {
    // 无 session -> 302/401；登录后 200，HTML 含 "Runs"；
    // /static/app.css 返回 200 且 Content-Type 正确。
}
```

**Step 2: Run to verify it fails**

Run: `go test ./internal/server -run TestIndex -v`
Expected: FAIL，路由未定义。

**Step 3: Implement embed + route**

最小 HTML（无外部 CDN）：运行表格、状态徽标、刷新；CSS 内联；默认只读。

- [ ] **Step 4: Run tests**

Run: `go test ./internal/server -v`
Expected: PASS。

- [ ] **Step 5: Commit**

`git add web internal/server/ui.go internal/server/ui_test.go && git commit -m "feat: add embedded read-only run UI"`

---

## Task 9: LXC 部署资产

**Files:**
- Create: `deploy/lxc/pve-ci.service`, `deploy/lxc/config.example.json`, `deploy/lxc/backup.sh`, `deploy/lxc/install.md`
- Modify: `Makefile`（增加 `build-server`）

**Interfaces:**
- Produces: systemd unit（`ExecStart=/usr/local/bin/pve-ci server --config /etc/pve-ci/config.json --state-dir /var/lib/pve-ci --tls-cert /etc/pve-ci/tls.crt --tls-key /etc/pve-ci/tls.key`）、配置样例（cluster、addr、stateDir、windowsCI `networkMode=lan|nat`/`firewallMode=off|allowlist`、log、archiveRetentionDays=30）、TLS 证书生成脚本（自签，SAN=`192.0.2.10`）、备份脚本（SQLite 热备 + 归档 rsync，保留 30 天）。

- [ ] **Step 1: 写 systemd unit 与配置样例**
  `Restart=on-failure`、`User=pve-ci`、`StateDirectory=pve-ci`、`EnvironmentFile=-/etc/pve-ci/env`；配置不含 secret；TLS 证书/私钥 0600。

- [ ] **Step 2: 写证书与备份脚本**
  `openssl req -x509` 生成自签证书（SAN IP），`pve-ci` 用 `--tls-cert/--tls-key` 加载；备份 `sqlite3 .backup` + 归档 `rsync`；服务日志 14 天，归档 30 天；磁盘到 thin 水位先清最旧成功归档。

- [ ] **Step 3: 在 LXC 空跑**
  `go build -o /usr/local/bin/pve-ci ./cmd/pve-ci`；systemd start；`curl --cacert /etc/pve-ci/tls.crt https://192.0.2.10:8443/healthz` 200；`journalctl` 无错误。

- [ ] **Step 4: 快照/恢复演练**
  打 LXC 快照 → 删状态目录 → 从备份恢复 → 起服务 → `GET /v1/runs`（带 `--cacert` + PAT）能读到历史。

- [ ] **Step 5: Commit**

`git add deploy/lxc Makefile && git commit -m "feat: add LXC systemd and backup assets"`

---

## Task 10: demoapp 全链路验收

**Files:**
- Create: `deploy/lxc/acceptance-phase1.md`
- Modify: `internal/config`（demoapp 项目/集群/Windows CI 配置）

**Interfaces:**
- Consumes: 所有前面的组件。
- Produces: 真实一轮 `passed` verdict + 归档 + 日志轮转证据；负向测试清单。

- [ ] **Step 1: 配置 demoapp 项目**
  用 CLI 建 project `demoapp-uninstaller`、注册集群、发布 `examples/demoapp-uninstaller/ci.json`（记录 config_sha）；集群/模板 899、Windows CI `192.0.2.19:8165`（`lan`、防火墙 `off`、`AllowRemoteLogin=true`、`C:\ci\runs`、20 分钟超时）、测试 VM 网桥 `vmbr-ci`/地址池 `198.51.100.0/24`、构建机地址 `192.0.2.19`、`maxParallel=1`、`keepOnFailure=false`。

- [ ] **Step 2: 提交一轮**
  `pve-ci server` 起在 LXC；CLI 先打包 demoapp 工作树（含 `.git`/`testdata`，排除 `bin`/大二进制）上传 `/v1/source-snapshots`，再用返回 sha 提交 run；等待终态；断言 `status=passed`、`evidence=this-run`、teardown/ISO 删除、归档可下载。

- [ ] **Step 3: 负向测试**
  至少覆盖：日志 success 但 exit 非 0 → 不绿；nonce 不匹配 → 不绿；产物哈希篡改（含空 `SHA-256SUMS.txt`）→ build 拒绝；同幂等键重试 → 同一 run；runner 取消他人 run → 403；SQLite 磁盘满 → 拒绝新写、不执行破坏性操作；测试 VM 探测办公网/互联网 → 被网关拒绝；`lan` 模式构建机局域网 SSH/RDP 可用、防火墙默认 `off`；切 `allowlist` 后控制器/管理员可入站、其他被拒；源码快照缺失 → 422 且不建 VM。

- [ ] **Step 4: 日志轮转/备份验证**
  制造 >50 MiB 服务日志，确认轮转/压缩/保留数；确认 `steps/*.log` 未被截断；从备份恢复后历史可读。

- [ ] **Step 5: 记录验收结果并提交**

`git add deploy/lxc/acceptance-phase1.md internal/config && git commit -m "test: record demoapp phase-1 end-to-end acceptance"`

---

## Task 11: 通用化与开源收口

**Files:**
- Create: `README.md`, `LICENSE`, `SECURITY.md`, `CONTRIBUTING.md`, `.github/workflows/ci.yml`, `examples/README.md`
- Modify: `examples/demoapp-uninstaller/ci.json`（`repoDir` 改相对路径），`.gitignore`

**Interfaces:**
- Produces: 核心无本地环境硬编码；示例可替换；公开仓库可构建、可测试、可发布。

- [ ] **Step 1: 审计核心硬编码**
  运行 `rg -n "example\.local|/Volumes/Work|172\.16\.|windows-build-host|demoapp|C:\\\\ci|D:\\\\dev" --glob '!docs/**' --glob '!examples/**' internal cmd`；命中数必须为 0。命中只允许出现在 `docs/`、`examples/`、部署样例；核心改成配置/接口注入。

- [ ] **Step 2: 示例去本地化**
  `examples/demoapp-uninstaller/ci.json` 的 `repoDir` 改为相对路径 `../demoapp-uninstaller`；新增 `examples/README.md` 说明占位符与本地覆盖方式；本地 `ci.local.json`/`config.local.json` 加入 `.gitignore`。

- [ ] **Step 3: 补开源仓库文件**
  README（是什么/给谁/快速开始/架构图/安全边界）、LICENSE（Apache-2.0 或 MIT，发布前定）、SECURITY（漏洞报告渠道、不要公开贴 token）、CONTRIBUTING（分支/提交/测试）、GitHub Actions（`gofmt -l`、`go vet ./...`、`go test ./...`，无 secret）。

- [ ] **Step 4: 双平台验证**
  在 LXC（Linux）和 macOS 各跑 `go test ./...`、`go vet ./...`、`go build ./cmd/pve-ci`；`gofmt -l` 为空；示例配置能解析。Windows 只验证 build backend/guest，不要求控制器跑 Windows。

- [ ] **Step 5: 发布门槛**
  `git grep` 扫内网 IP/绝对本地路径/公司名/项目名/凭据；secret scan；确认 `go test ./...` 绿后先推私有仓库；公开前再跑一次并脱敏历史/文档。未过门槛不转 public。

---

## 自检（写计划时已过）

- **Spec coverage**：LXC/单二进制（Task 0/9）、SQLite（Task 1）、本地账号/角色（Task 2）、TLS/登录/源码快照/幂等 API（Task 3）、队列/VMID/worker（Task 4）、v1 pipeline 复用（Task 5）、Windows CI 构建（Task 6）、调度/日志轮转（Task 7）、只读 UI（Task 8）、demoapp 全链路（Task 10）、通用化/开源收口（Task 11）。Postgres/S3/远程 worker/审批/通知/外部 IdP/矩阵/多集群真机不在本期，符合 spec 分期。
- **Step scan**：每个任务先写失败测试、运行、实现、再运行、提交；Task 0/9 是环境/部署动作，用可检查的健康检查/快照恢复/构建冒烟代替单元测试。
- **Type consistency**：`store.Run/Event`、`auth.Subject/Role/Action`、`buildbackend.Request/Result`、`runner.Request.SourceDir` 在后续任务中复用同一命名；`WindowsCIConfig` 只在 Task 6/10 使用。
- **Review Focus**：5 个高风险点分别由 Task 4、Task 1/4、Task 6、Task 3、Task 2/3 的测试钉住。
- **Proportion**：本计划只定义接口、测试断言和文件，不写实现体；实现细节留给执行者按现有代码风格决定。

## 执行交接

计划保存后，按仓库惯例选择执行方式：native（本会话按任务执行）或 subagent-driven。开工前先完成 Task 0；Windows CI 实例未就绪时，Task 10 暂缓，Task 1–9 仍可完成并用 fake transport 验证。