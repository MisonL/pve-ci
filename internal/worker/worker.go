// Package worker 是服务端唯一执行层：队列、vmid 预留、合并、运行预算、
// 崩溃恢复（Reconcile）与宿主回收（Reap）。一期单实例、单构建环境、maxParallel=1。
package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MisonL/pve-ci/internal/config"
	"github.com/MisonL/pve-ci/internal/pipeline"
	"github.com/MisonL/pve-ci/internal/pvetransport"
	"github.com/MisonL/pve-ci/internal/runner"
	"github.com/MisonL/pve-ci/internal/schema"
	"github.com/MisonL/pve-ci/internal/secrets"
	"github.com/MisonL/pve-ci/internal/source"
	"github.com/MisonL/pve-ci/internal/store"
	"github.com/MisonL/pve-ci/internal/verdict"
)

// Config 是 worker 的节奏与预算。
type Config struct {
	Cluster           string
	InstanceID        string
	Interval          time.Duration
	ReconcileInterval time.Duration
	RunDeadline       time.Duration
	QueueDeadline     time.Duration
}

// Runner 是执行缝：生产注入 *runner.Runner，测试注入桩。
type Runner interface {
	Run(ctx context.Context, req runner.Request) (runner.Result, error)
}

// Hooks 是测试/演练用的注入点（生产默认为空）。
type Hooks struct {
	AfterCandidate func(runID string)
	// CancelRead / RecordAttempt / SealRun 是执行路径上的存储接缝（nil 时用 store）。
	// 需要能单独切断某一处记账，才能验证「瞬时存储错误只降级、不吃掉已拿到的判定」：
	// 关掉整个 DB 会把 finalize 一起打挂，测不出这个区分。
	CancelRead    func(ctx context.Context, runID string) (bool, error)
	RecordAttempt func(ctx context.Context, runID, state, errText string) (int, error)
	SealRun       func(ctx context.Context, runID string, epoch int, preKey, fullKey, envFP, buildEnv string) (bool, error)
}

type Deps struct {
	Store     *store.Store
	Source    *source.Store
	Runner    Runner
	Transport pvetransport.Transport
	Key       *secrets.Key
	Cfg       *config.Config
	StateDir  string
	Now       func() time.Time
	Sleep     func(ctx context.Context, d time.Duration) error
	// RandHex 生成 run id 的随机后缀（默认 crypto/rand）；测试注入固定序列构造撞号场景。
	// 放在 Deps 而不是包级变量：包级变量被测试改写时，并发跑的其它用例会撞上。
	RandHex func(n int) string
	Hooks   Hooks
	// Log 是 worker 的运行日志出口（server 模式传脱敏后的 server.log）；nil 时静默。
	Log io.Writer
}

type Outcome struct {
	RunID   string
	State   string
	Verdict []byte
}

type Worker struct {
	d   Deps
	cfg Config
	// nextReconcile 是下一次收敛的时间点（RunOnce 内部节流）。
	nextReconcile time.Time
	// opMu 串行化 Reconcile 与 Reap（含管理员手动 Reap），避免并发销毁同一 VM。
	opMu sync.Mutex
	// degraded 表示最近一轮 Reconcile 因基础设施错误失败（宿主不可达 / 存储读失败）：
	// 期间跳过队列认领与收敛，等下一轮 Reconcile 成功再恢复；server 保持在线。
	// 用 atomic：HTTP 出口（/healthz、/readyz）会在另一个 goroutine 读它。
	degraded atomic.Bool
	// degradedReason 是最近一次让收敛失败的错误文本（未脱敏；脱敏在 HTTP 出口做）。
	// 只报 bool 等于说「坏了」不说「坏在哪」——运维还得自己去翻审计。
	degradedReason atomic.Value // string
	// reconcileFailedAudited：本次降级是否已成功写下 reconcile_failed 审计。
	// 写失败时不置位，下一轮继续补写——降级事实不能因为一次 DB 抖动永久消失。
	reconcileFailedAudited atomic.Bool
	// auditMu 保护 pendingReconcileErr：故障审计写失败时把当轮错误文本留在内存里，
	// 恢复路径先把它补写出来（故障→立即恢复时，失败事件不能只剩一条恢复）。
	auditMu             sync.Mutex
	pendingReconcileErr string
	// vmCache 是本轮收敛看到的 PVE VM 列表：分配 vmid 时复用，避免同一 tick 重复 QmList。
	vmCacheMu sync.Mutex
	vmCache   []pvetransport.VMRow
	vmCacheAt time.Time
}

// Degraded 报告最近一轮收敛是否处于降级态（宿主实况未知，期间不认领新 run）。
// 供 HTTP 出口暴露——降级此前只活在进程内，运维看不到。
func (w *Worker) Degraded() bool { return w.degraded.Load() }

// DegradedReason 报告导致当前降级的那次收敛失败（未脱敏，健康时为空）。
// 供 /healthz、/readyz 出口使用——降级必须能远程看出「坏在哪」。
func (w *Worker) DegradedReason() string {
	s, _ := w.degradedReason.Load().(string)
	return s
}

func New(d Deps, cfg Config) *Worker {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Sleep == nil {
		d.Sleep = sleepCtx
	}
	if d.RandHex == nil {
		d.RandHex = randHex
	}
	return &Worker{d: d, cfg: cfg}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// loopFatal 报告一次 RunOnce 的错误是否该终止常驻循环。
// ctx 取消是关停；被接管（ErrTakenOver）是并发下的正常结果，两者都不算故障 ——
// 为此退出会让整条队列停摆，比少收一单严重得多。
func loopFatal(err error) bool {
	return err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, ErrTakenOver)
}

// Run 是常驻循环：处理队列 + 周期收敛；ctx 取消即返回。
func (w *Worker) Run(ctx context.Context) error {
	if w.cfg.Interval <= 0 {
		w.cfg.Interval = 5 * time.Second
	}
	if w.cfg.ReconcileInterval <= 0 {
		w.cfg.ReconcileInterval = time.Minute
	}
	for {
		// 收敛由 RunOnce 负责（内部按 ReconcileInterval 节流），这里不再重复调用。
		if _, err := w.RunOnce(ctx); loopFatal(err) {
			return err
		}
		if err := w.d.Sleep(ctx, w.cfg.Interval); err != nil {
			return nil
		}
	}
}

// RunOnce 处理一个排队 run（含每次 tick 的收敛）。没有可跑的 run 时返回空 Outcome。
//
// 收敛的基础设施错误（QmList 失败、存储读失败）不得终止 worker/server：
// 降级为「本轮跳过 + 暂停认领 + 审计/日志」，按收敛周期重试，成功后自动恢复。
// 只有 ctx 取消（关停路径）才把错误上抛。见 P1-3。
func (w *Worker) RunOnce(ctx context.Context) (Outcome, error) {
	// Reconcile 可能很慢（销毁 VM、SSH 超时），所以下面每一处时间判断都重新取时钟：
	// 用收敛开始前的旧 now 去比队列截止，会把已经过期的 run 认领下来执行（P2 复评）。
	if !w.d.Now().Before(w.nextReconcile) {
		_, err := w.Reconcile(ctx)
		now := w.d.Now()
		if err != nil {
			if cerr := ctx.Err(); cerr != nil {
				return Outcome{}, cerr // 关停中：交给 Run 的 ctx 分支处理
			}
			w.noteReconcileFailure(ctx, err)
			w.nextReconcile = now.Add(w.reconcileEvery())
			// 本轮收敛失败：仍要把只依赖存储的收口做完，别让 queue_refused 空转失效。
			return w.settleQueueOnly(ctx, now)
		}
		w.noteReconcileRecovered(ctx)
		w.nextReconcile = now.Add(w.reconcileEvery())
	}
	if w.degraded.Load() {
		// 宿主实况未知（上一轮收敛失败）：不认领新 run，等下一次 Reconcile 成功；
		// 队列截止与 follower 结算不需要宿主实况，照常执行。
		return w.settleQueueOnly(ctx, w.d.Now())
	}
	now := w.d.Now()
	run, err := w.d.Store.NextQueued(ctx, w.cfg.Cluster, now)
	if errors.Is(err, store.ErrNoSlot) {
		return Outcome{}, nil
	}
	if err != nil {
		return Outcome{}, err
	}
	if !run.Deadline.IsZero() && !now.Before(run.Deadline) {
		return w.finalizeQueued(ctx, run, classVerdict(verdict.FCQueueRefused, "queue deadline passed before start"))
	}
	if _, err := w.d.Store.ClaimLease(ctx, "run", run.ID, w.cfg.InstanceID, w.leaseTTL(), now); err != nil {
		if errors.Is(err, store.ErrLeaseBusy) {
			return Outcome{}, nil
		}
		return Outcome{}, err
	}
	defer func() {
		_ = w.d.Store.ReleaseLease(context.WithoutCancel(ctx), "run", run.ID, w.cfg.InstanceID)
	}()
	running, err := w.d.Store.TransitionRun(ctx, run.ID, "queued", "running", run.Epoch)
	if errors.Is(err, store.ErrStateConflict) {
		return Outcome{}, nil
	}
	if err != nil {
		return Outcome{}, err
	}
	// 执行期由心跳续租；租约丢失 → 取消执行（defer 顺序：先停心跳，再取消，最后释放租约）。
	rctx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	stopRenew := w.watchLease(rctx, run.ID, cancelRun)
	defer stopRenew()
	return w.execute(rctx, running)
}

// reconcileEvery 归一化收敛间隔（未配置时一分钟）。
func (w *Worker) reconcileEvery() time.Duration {
	if w.cfg.ReconcileInterval <= 0 {
		return time.Minute
	}
	return w.cfg.ReconcileInterval
}

// leaseTTL：租约只覆盖「到下一次续租」的窗口——运行期由心跳（watchLease）续租。
// owner 崩溃后最多一个 TTL 过期，Reconcile 在下一个收敛周期即可接管（默认约 2 分钟），
// 而不是等满整个运行预算（默认 2 小时，P2-2）。
func (w *Worker) leaseTTL() time.Duration {
	ttl := 2 * w.reconcileEvery()
	if ttl < 2*time.Second {
		ttl = 2 * time.Second
	}
	return ttl
}

// leaseRenewEvery：续租间隔取 TTL 的 1/3，连续两次续租失败仍有机会续上。
func (w *Worker) leaseRenewEvery() time.Duration {
	every := w.leaseTTL() / 3
	if every < time.Second {
		every = time.Second
	}
	return every
}

// watchLease：运行期周期续租。租约已不属于本实例（被接管或回收）时取消执行上下文，
// 失败关闭——否则失联期间可能与接管者同时操作同一台 VM。
// 返回停止函数（可重复调用）。
func (w *Worker) watchLease(ctx context.Context, runID string, cancel context.CancelFunc) func() {
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(w.leaseRenewEvery())
		defer t.Stop()
		// lastRenewed 是最近一次续租成功的时间（起点是刚 ClaimLease 的时刻）。
		// 租约的到期时间就是 lastRenewed+TTL：超过它还没续上，租约在库里已经过期，
		// Reconcile 可以接管并 teardown 同一台 VM——必须失败关闭。
		lastRenewed := w.d.Now()
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case <-t.C:
				now := w.d.Now()
				err := w.d.Store.RenewLease(context.WithoutCancel(ctx), "run", runID,
					w.cfg.InstanceID, w.leaseTTL(), now)
				if err == nil {
					lastRenewed = now
					continue
				}
				if ctx.Err() != nil {
					return // 关停中：续租失败不算异常
				}
				w.logf("lease renew failed for %s: %v", runID, err)
				if errors.Is(err, store.ErrNotFound) {
					// 租约已不属于本实例：立即停止执行，交给持有者或收敛路径。
					cancel()
					return
				}
				// 非 ErrNotFound 的错误（DB 抖动等）可以再试，但不能无限重试：
				// 距上次成功续租满一个 TTL，租约已过期、可被接管，取消执行。
				if now.Sub(lastRenewed) >= w.leaseTTL() {
					w.logf("lease for %s expired after sustained renew failures; cancelling run", runID)
					cancel()
					return
				}
			}
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { close(done) }) }
}

func (w *Worker) execute(ctx context.Context, run *store.Run) (Outcome, error) {
	req, err := w.cancelRequested(ctx, run.ID)
	if err != nil {
		// 取消状态读不到：不启动构建（失败关闭）。run 留在 running，由租约到期后的收敛路径收口。
		return Outcome{}, fmt.Errorf("cancel check: %w", err)
	}
	if !req {
		return w.runAttempts(ctx, run)
	}
	// 构建前安全点：已经要求取消 → 直接终态，不占 VM。
	return w.finalizeRunning(ctx, run, classVerdict(verdict.FCCancelled, "cancel requested before start"))
}

func (w *Worker) runAttempts(ctx context.Context, run *store.Run) (Outcome, error) {
	vmid, err := w.allocVMID(ctx, run.ID)
	if err != nil {
		return w.finalizeRunning(ctx, run, classVerdict(verdict.FCInfraFailed, "alloc vmid: "+err.Error()))
	}
	released := false
	keepAllocation := false
	defer func() {
		if !released && !keepAllocation {
			_ = w.d.Store.ReleaseVMID(context.WithoutCancel(ctx), w.cfg.Cluster, vmid, run.ID)
		}
	}()
	srcTar, srcDir, err := w.prepareSource(ctx, run)
	if err != nil {
		return w.finalizeRunning(ctx, run, classVerdict(verdict.FCInfraFailed, "source: "+err.Error()))
	}
	if srcDir != "" {
		// 解包的工作区是临时物：归档/证据另存，run 结束即清理。
		defer os.RemoveAll(srcDir)
	}
	cfgRow, err := w.d.Store.GetCIConfig(ctx, run.Project, run.ConfigSHA)
	if err != nil {
		return w.finalizeRunning(ctx, run, classVerdict(verdict.FCConfigInvalid, "config: "+err.Error()))
	}
	flags := decodeFlags(run.FlagsJSON)
	// runDeadline 是单 run 总预算：所有 attempt 与重试退避共用同一个截止时刻。
	// 此前每次 attempt 各自 WithTimeout(runDeadline)，3 次 attempt 最坏放大到 3×预算 + 退避。
	budgetEnd := w.d.Now().Add(w.runDeadline())

	var (
		outcomeRaw []byte
		class      string
		fullKey    string
		envFP      string
		buildEnv   string
	)
	const maxAttempts = 3
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		remaining := budgetEnd.Sub(w.d.Now())
		if remaining <= 0 {
			// 总预算耗尽：不再发起新一轮（它只会立刻超时）。
			if outcomeRaw == nil {
				class = verdict.FCInfraTimeout
				outcomeRaw = classVerdict(class, "run deadline exhausted before attempt")
			}
			break
		}
		res, runErr := w.attempt(ctx, run, vmid, srcDir, srcTar, cfgRow.Raw, flags, remaining)
		if runErr != nil {
			class = verdict.FCInfraFailed
			outcomeRaw = classVerdict(class, runErr.Error())
		} else if res.Verdict == nil {
			class = verdict.FCInternal
			outcomeRaw = classVerdict(class, "runner returned no verdict")
		} else {
			class = classOf(res.Verdict)
			outcomeRaw, _ = json.Marshal(res.Verdict)
			fullKey, envFP, buildEnv = res.FullKey, res.EnvFingerprint, res.BuildEnv
		}
		errText := ""
		if class != "" {
			errText = class
		}
		// WRK-P2-2 的几处降级遵循同一判断：这一轮已经拿到判定，记账写失败只是少一条记录；
		// 上抛会终止 worker 循环（Run 直接 return），run 停在 running、租约还挂着、VM 可能
		// 还在 —— 拿一次 DB 抖动换一个丢失的判定是净损失。与 Reconcile 的既有契约一致
		// （见 RunOnce 上方注释：基础设施错误降级，只有 ctx 取消才上抛）。
		if _, rerr := w.recordAttempt(context.WithoutCancel(ctx), run.ID, stateOfClass(class), errText); rerr != nil {
			w.logf("record attempt %s: %v", run.ID, rerr)
		}
		// 只有构建基础设施失败里可重试的子类（SSH/传输/超时）按预算重试（复用同一 vmid）。
		retryable := class == verdict.FCBuildInfraFailed && res.Verdict != nil && res.Verdict.Retryable
		if !retryable || attempt == maxAttempts {
			break
		}
		// 用户取消优先于重试：sleep 前后都重查，避免取消后还跑一轮构建。
		creq, cerr := w.cancelRequested(ctx, run.ID)
		if cerr != nil && ctx.Err() == nil {
			// 读不到取消状态就不再起下一轮（保持失败关闭，不给一个可能已被取消的 run 再烧一次
			// 构建），但这一轮的判定必须留下：上抛会终止 worker 循环，run 停在 running，
			// vmid 又被 defer 释放而 VM 可能还在。与 Reconcile 同口径降级。
			w.logf("cancel check during retry for %s: %v; finalizing without another attempt", run.ID, cerr)
			break
		}
		if ctx.Err() != nil || creq {
			class = verdict.FCCancelled
			outcomeRaw = classVerdict(class, "cancel requested during build retry")
			break
		}
		if budgetEnd.Sub(w.d.Now()) <= 0 {
			// 总预算已耗尽：不再退避重试，以上一轮结果收口。
			break
		}
		if serr := w.d.Sleep(ctx, buildRetryBackoff(attempt)); serr != nil {
			// 运行中被取消：按取消收口，不再重试。
			class = verdict.FCCancelled
			outcomeRaw = classVerdict(class, "cancel during build retry backoff")
			break
		}
		creq, cerr = w.cancelRequested(ctx, run.ID)
		if cerr != nil && ctx.Err() == nil {
			w.logf("cancel check during retry backoff for %s: %v; finalizing without another attempt", run.ID, cerr)
			break
		}
		if creq || ctx.Err() != nil {
			class = verdict.FCCancelled
			outcomeRaw = classVerdict(class, "cancel requested during build retry")
			break
		}
	}
	if fullKey == "" {
		fullKey = run.PreKey
	}
	sealed, err := w.sealRun(context.WithoutCancel(ctx), run, fullKey, envFP, buildEnv)
	if err != nil {
		// 身份没写进库只是少一次缓存命中；终态照收（同上：不为一次写抖动丢掉判定）。
		// 写失败不等于被接管，不能走下面的接管分支。
		w.logf("seal run %s: %v", run.ID, err)
	} else if !sealed {
		// run 已终态或已被接管：身份字段不写（写了就是一次从未发生的构建），
		// 终态由接管方落。这不是本实例的失败，不能终止 worker 循环；但 vmid 预留必须
		// 留着 —— 接管方可能正在用它，释放会让第三个 run 拿到同一个号。
		keepAllocation = true
		return Outcome{}, fmt.Errorf("%w: seal run %s: state or epoch changed", ErrTakenOver, run.ID)
	}
	out, err := w.finalizeRunning(context.WithoutCancel(ctx), run, outcomeRaw)
	if err != nil {
		// 终态写失败：VM 可能还在（保留现场 / teardown 失败）→ vmid 预留必须一起留着。
		// 此前只有 finalize 成功才检查 vmLeftBehind，失败分支早退 → defer 把 vmid 释放了，
		// 下一个 run 会拿到同一个号段：两边都以为独占，clone 直接撞车。
		if vmLeftBehind(outcomeRaw) {
			keepAllocation = true
		}
		return out, err
	}
	// VM 还在（保留现场或 teardown 失败）：vmid 预留必须一起保留，直到 Reap 真正销毁。
	if vmLeftBehind(outcomeRaw) {
		keepAllocation = true
		return out, nil
	}
	released = w.releaseVMID(ctx, run.ID, vmid) || released
	return out, nil
}

func (w *Worker) attempt(ctx context.Context, run *store.Run, vmid int, srcDir, srcTar string, cfgRaw []byte, flags pipeline.RunOptions, budget time.Duration) (res runner.Result, err error) {
	rctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	stop := w.watchCancel(rctx, run.ID, cancel)
	defer stop()
	return w.d.Runner.Run(rctx, runner.Request{
		RunID: run.ID, Project: run.Project, SourceDir: srcDir, SourceTar: srcTar,
		ContentSHA: run.ContentSHA, CIConfig: cfgRaw, VMID: vmid, Epoch: run.Epoch, Flags: flags,
	})
}

// buildRetryBackoff：重试预算退避（spec §25.5：30s / 2m）。
func buildRetryBackoff(attempt int) time.Duration {
	if attempt <= 1 {
		return 30 * time.Second
	}
	return 2 * time.Minute
}

func (w *Worker) runDeadline() time.Duration {
	if w.cfg.RunDeadline <= 0 {
		return 2 * time.Hour
	}
	return w.cfg.RunDeadline
}

// watchCancel：把 store 的 RequestCancel 桥接成 ctx 取消，pipeline 已保证取消后仍完成 teardown。
func (w *Worker) watchCancel(ctx context.Context, runID string, cancel context.CancelFunc) func() {
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(300 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case <-t.C:
				req, err := w.cancelRequested(ctx, runID)
				if err != nil {
					// 轮询出错不取消（瞬时存储抖动不该砍掉健康的构建），但必须留痕；
					// 持续读不到时由 watchLease 的租约过期路径兜底取消。
					if ctx.Err() == nil {
						w.logf("cancel check failed for %s: %v", runID, err)
					}
					continue
				}
				if req {
					cancel()
					return
				}
			}
		}
	}()
	return func() { close(done) }
}

// cancelRequested 查询取消标志。err != nil 表示无法确认取消状态——
// 调用方必须按失败关闭处置，不能把读失败当成「未取消」。
func (w *Worker) cancelRequested(ctx context.Context, runID string) (bool, error) {
	if w.d.Hooks.CancelRead != nil {
		return w.d.Hooks.CancelRead(ctx, runID)
	}
	req, err := w.d.Store.CancelRequested(ctx, runID)
	if err != nil {
		return false, err
	}
	return req, nil
}

func (w *Worker) recordAttempt(ctx context.Context, runID, state, errText string) (int, error) {
	if w.d.Hooks.RecordAttempt != nil {
		return w.d.Hooks.RecordAttempt(ctx, runID, state, errText)
	}
	return w.d.Store.RecordAttempt(ctx, runID, state, errText)
}

func (w *Worker) sealRun(ctx context.Context, run *store.Run, fullKey, envFP, buildEnv string) (bool, error) {
	if w.d.Hooks.SealRun != nil {
		return w.d.Hooks.SealRun(ctx, run.ID, run.Epoch, run.PreKey, fullKey, envFP, buildEnv)
	}
	return w.d.Store.SealRun(ctx, run.ID, run.Epoch, run.PreKey, fullKey, envFP, buildEnv)
}

// prepareSource 返回构建用 tar 路径与解包目录（无 source store 时为空，便于纯 worker 单测）。
func (w *Worker) prepareSource(ctx context.Context, run *store.Run) (tarPath, dir string, err error) {
	if w.d.Source == nil || run.TarSHA == "" {
		return "", "", nil
	}
	tarPath, err = w.d.Source.Path(run.TarSHA)
	if err != nil {
		return "", "", err
	}
	if w.d.StateDir == "" {
		return "", "", fmt.Errorf("state dir unset")
	}
	if !schema.ValidRunID(run.ID) {
		return "", "", fmt.Errorf("invalid run id %q", run.ID)
	}
	dir = filepath.Join(w.d.StateDir, "work", run.ID)
	// 崩溃遗留：同一 run 的 work 目录可能已存在（上个进程解包中途退出），
	// Unpack 用 O_EXCL 防覆盖，残片会让重跑直接 EEXIST。目录是本 run 私有临时物，先清再解包。
	if rerr := os.RemoveAll(dir); rerr != nil {
		return "", "", rerr
	}
	if _, uerr := source.Unpack(tarPath, dir, run.TarSHA, source.DefaultLimits()); uerr != nil {
		return "", "", uerr
	}
	return tarPath, dir, nil
}

// finalizeRunning/finalizeQueued 用 store.FinalizeRun 收口：状态迁移与 verdict 写入在同一条
// 按 epoch CAS 的 UPDATE 里。被接管（epoch 已变）或别处已收口时拒绝写入并把真实状态返回，
// 绝不覆盖接管者的 verdict。
func (w *Worker) finalizeRunning(ctx context.Context, run *store.Run, raw []byte) (Outcome, error) {
	return w.finalize(ctx, run, "running", raw)
}

func (w *Worker) finalizeQueued(ctx context.Context, run *store.Run, raw []byte) (Outcome, error) {
	return w.finalize(ctx, run, "queued", raw)
}

func (w *Worker) finalize(ctx context.Context, run *store.Run, fromState string, raw []byte) (Outcome, error) {
	cur, ok, err := w.d.Store.FinalizeRun(ctx, run.ID, fromState, run.Epoch, raw)
	if err != nil {
		return Outcome{}, err
	}
	if !ok {
		// 已被接管或已收口：不写 verdict、不复制给 follower，把真实状态交回调用方。
		return Outcome{RunID: run.ID, State: cur.State, Verdict: cur.VerdictJSON}, nil
	}
	w.copyToFollowers(ctx, run.ID, raw)
	return Outcome{RunID: run.ID, State: "done", Verdict: raw}, nil
}

// copyToFollowers：leader 终态复制给挂靠的 follower（state=done，不再执行）。
func (w *Worker) copyToFollowers(ctx context.Context, leaderID string, raw []byte) {
	followers, err := w.d.Store.FollowersOf(ctx, leaderID)
	if err != nil {
		return
	}
	for _, f := range followers {
		if f.State != "queued" {
			continue // 已由取消/等待上限等路径收口
		}
		out := raw
		if f.CancelRequested {
			// follower 的取消必须赢过 leader 的 verdict，否则取消接口返回 200 却不生效。
			out = classVerdict(verdict.FCCancelled, "cancel requested while attached")
		}
		// 同样按 epoch CAS 收口：follower 若已被别处收口，绝不覆盖它的 verdict。
		_, _, _ = w.d.Store.FinalizeRun(ctx, f.ID, "queued", f.Epoch, out)
	}
}

// settleQueueOnly 做只依赖存储、不依赖宿主实况的收口：按队列截止拒绝过期 queued run、
// 结算 follower。降级期间（收敛失败、宿主实况未知）不认领新 run，但这些收口必须照常生效。
func (w *Worker) settleQueueOnly(ctx context.Context, now time.Time) (Outcome, error) {
	overdue, err := w.d.Store.OverdueQueued(ctx, w.cfg.Cluster, now)
	if err != nil {
		return Outcome{}, err
	}
	var last Outcome
	for _, run := range overdue {
		out, ferr := w.finalizeQueued(ctx, run, classVerdict(verdict.FCQueueRefused, "queue deadline passed before start"))
		if ferr != nil {
			return out, ferr
		}
		last = out
	}
	if serr := w.settleQueuedFollowers(ctx, now); serr != nil {
		return last, serr
	}
	return last, nil
}

// settleQueuedFollowers 收敛挂靠遗留：attach 与 leader 终态的竞态、leader 崩溃走 reconcile
// 时错过 copyToFollowers，以及 attach 等待上限（spec §13.3）。每轮 Reconcile 调一次。
func (w *Worker) settleQueuedFollowers(ctx context.Context, now time.Time) error {
	fs, err := w.d.Store.QueuedFollowers(ctx)
	if err != nil {
		return err
	}
	for _, f := range fs {
		leader, lerr := w.d.Store.GetRun(ctx, f.AttachedTo)
		var raw []byte
		switch {
		case f.CancelRequested:
			raw = classVerdict(verdict.FCCancelled, "cancel requested while attached")
		case errors.Is(lerr, store.ErrNotFound):
			raw = classVerdict(verdict.FCAborted, "leader run missing")
		case lerr != nil:
			return lerr
		case leader.State == "done" && len(leader.VerdictJSON) > 0:
			raw = leader.VerdictJSON
		case !f.Deadline.IsZero() && !now.Before(f.Deadline):
			// attach 等待上限（spec §13.3）：leader 还在推进就继续等——它的运行截止、
			// 取消与收敛会把它收口，结论再由 copyToFollowers 带给 follower。
			// 此前 follower 拿自己提交时算的队列截止卡自己：leader 明明在正常跑，
			// follower 先被判 queue_refused（同一份构建在进行，follower 却报失败）。
			if leader.State == "queued" || leader.State == "unreachable" || w.leaseAlive(ctx, leader.ID, now) {
				continue
			}
			// 超时：结论里带 leader id，agent 可自行轮询（spec §13.3）。
			raw = classVerdict(verdict.FCQueueRefused, "attach wait deadline passed; leader "+leader.ID)
		default:
			continue
		}
		if _, _, serr := w.d.Store.FinalizeRun(ctx, f.ID, "queued", f.Epoch, raw); serr != nil {
			return serr
		}
	}
	return nil
}

// vmLeftBehind 判断 verdict 是否表明 VM 仍存在：分配过 vmid 且未证实销毁。
// 覆盖保留现场（retainUntil）和 teardown 失败（destroyed=false）两种情况。
func vmLeftBehind(raw []byte) bool {
	var v struct {
		VM struct {
			VMID int `json:"vmid"`
		} `json:"vm"`
		Cleanup struct {
			Destroyed bool `json:"destroyed"`
		} `json:"cleanup"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		// 解析不了就无法证明 VM 已销毁：保守保留分配（宁可晚释放，也不让号段提前复用）。
		return true
	}
	return v.VM.VMID != 0 && !v.Cleanup.Destroyed
}

// retainedUntil 读取 verdict.cleanup.retainUntil；返回是否仍在保留期内。
func retainedUntil(raw []byte) (time.Time, bool) {
	var v struct {
		Cleanup struct {
			RetainUntil *time.Time `json:"retainUntil"`
		} `json:"cleanup"`
	}
	if err := json.Unmarshal(raw, &v); err != nil || v.Cleanup.RetainUntil == nil {
		return time.Time{}, false
	}
	return *v.Cleanup.RetainUntil, true
}

func classOf(v *verdict.Verdict) string {
	if v == nil || v.FailureClass == nil {
		return ""
	}
	return *v.FailureClass
}

func stateOfClass(class string) string {
	if class == "" {
		return "passed"
	}
	return class
}

// lostVerdict 与 classVerdict 同构，但把已发生的清理写实：
// 接管/回收路径的 VM 已销毁，verdict 里报 false 会让「清理可证明」变成不可证。
func lostVerdict(class, msg string, cu verdict.Cleanup) []byte {
	v := verdict.Verdict{Status: verdict.StatusFailed, FailureClass: &class, Cleanup: cu}
	if msg != "" {
		v.ErrorKind = &msg
	}
	raw, _ := json.Marshal(v)
	return raw
}

func classVerdict(class, msg string) []byte {
	v := verdict.Verdict{Status: verdict.StatusFailed, FailureClass: &class}
	if msg != "" {
		v.ErrorKind = &msg
	}
	raw, _ := json.Marshal(v)
	return raw
}

type flagsJSON struct {
	KeepOnFailure bool `json:"keepOnFailure"`
	NoDestroy     bool `json:"noDestroy"`
	Force         bool `json:"force"`
}

func decodeFlags(raw string) pipeline.RunOptions {
	var f flagsJSON
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &f)
	}
	return pipeline.RunOptions{KeepOnFailure: f.KeepOnFailure, NoDestroy: f.NoDestroy, Force: f.Force}
}

// coalesceWanted：flags.coalesce 默认 true；显式 false 时请求独立排队（spec §13.3）。
func coalesceWanted(raw string) bool {
	var f struct {
		Coalesce *bool `json:"coalesce"`
	}
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &f); err != nil {
			return true // flags 合法性由提交入口校验；这里保守按默认合并
		}
	}
	return f.Coalesce == nil || *f.Coalesce
}

// ErrTakenOver：本实例在封存身份时发现 run 的 state/epoch 已变（被别的 worker 接管）。
// 这不是本实例的错误：Run 循环必须继续收下一单，而不是整体退出（那会让队列停摆）；
// 也不能把自己那份 vmid 预留释放掉——接管方可能正在用它。
var ErrTakenOver = errors.New("worker: run taken over by another epoch")

// ErrSnapshotForbidden：提交者既不是快照所有者也不是组织管理员。
var ErrSnapshotForbidden = errors.New("worker: snapshot owned by another actor")

// logf 写 worker 运行日志（Deps.Log 未配置时静默）。
func (w *Worker) logf(format string, args ...any) {
	if w.d.Log == nil {
		return
	}
	fmt.Fprintf(w.d.Log, "worker: "+format+"\n", args...)
}

// reconcileIncidentOpen 报告审计里是否还留着一场没关闭的降级事故。
// 判重靠审计表而不是内存标记：进程重启后内存标记没了，审计才是事实。
func (w *Worker) reconcileIncidentOpen(ctx context.Context) bool {
	last, ok, err := w.d.Store.LastAuditAction(ctx, w.cfg.Cluster, "reconcile_failed", "reconcile_recovered")
	if err != nil || !ok {
		return false
	}
	return last.Action == "reconcile_failed"
}

// noteReconcileFailure 进入降级态：审计只在「健康→降级」时写一条（不随失败轮次刷屏），
// 日志每轮都记。审计写失败不吞：留待下一轮补写（失败轮次或恢复前）。
func (w *Worker) noteReconcileFailure(ctx context.Context, err error) {
	w.logf("reconcile failed (degraded, queue paused): %v", err)
	w.degraded.Store(true)
	// 原因每轮刷新：上一轮的错不是这一轮的现状，健康出口要能看出变化（超时→拒绝连接→别的）。
	w.degradedReason.Store(err.Error())
	if w.reconcileFailedAudited.Load() {
		return
	}
	// 同一场降级事故只写一条：重启后内存标记没了，靠审计里的最近事件判重。
	if w.reconcileIncidentOpen(ctx) {
		w.reconcileFailedAudited.Store(true)
		return
	}
	w.auditMu.Lock()
	w.pendingReconcileErr = err.Error()
	w.auditMu.Unlock()
	w.flushPendingFailureAudit(ctx)
}

// flushPendingFailureAudit 把还没落账的 reconcile_failed 补写进审计。
// 返回 false 表示仍有未落账的故障审计（写失败），调用方留到下一轮再补，
// 保证审计里永远是「失败在前、恢复在后」。
func (w *Worker) flushPendingFailureAudit(ctx context.Context) bool {
	w.auditMu.Lock()
	msg := w.pendingReconcileErr
	w.auditMu.Unlock()
	if msg == "" || w.reconcileFailedAudited.Load() {
		return true
	}
	if aerr := w.d.Store.AppendAudit(ctx, "system", "reconcile_failed", w.cfg.Cluster, "failed",
		map[string]any{"error": msg}); aerr != nil {
		w.logf("reconcile failure audit not written, will retry next round: %v", aerr)
		return false
	}
	w.reconcileFailedAudited.Store(true)
	w.auditMu.Lock()
	w.pendingReconcileErr = ""
	w.auditMu.Unlock()
	return true
}

// noteReconcileRecovered 收敛恢复：从降级态回到健康态时写恢复审计与日志。
// 故障审计若还没落账，先补它再写恢复（顺序不能反）；恢复审计写失败同样留待下一轮补写。
func (w *Worker) noteReconcileRecovered(ctx context.Context) {
	recovered := w.degraded.Swap(false)
	if recovered {
		w.degradedReason.Store("")
		w.logf("reconcile recovered")
	}
	if !w.flushPendingFailureAudit(ctx) {
		return // 故障审计还没落账：先不写恢复，下一轮补齐（保持 失败→恢复 的顺序）
	}
	// 需要写恢复审计的两种情况：本进程降级过；或审计里还留着一场没关的降级事故（重启后补关）。
	if !recovered && !w.reconcileIncidentOpen(ctx) {
		return
	}
	if aerr := w.d.Store.AppendAudit(ctx, "system", "reconcile_recovered", w.cfg.Cluster, "ok", nil); aerr != nil {
		w.logf("reconcile recovery audit not written, will retry next round: %v", aerr)
		return
	}
	w.reconcileFailedAudited.Store(false)
}
