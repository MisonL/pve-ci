// Run 主流水线（v1，maxParallel=1）：reconcile → preflight → 身份/构建 → 缓存判定 →
// VM 准备（ISO/克隆/启动/QGA/见证/prechecks）→ 步骤链 → 证据镜像 → 候选 verdict →
// teardown（销毁证明）→ 保现场/最终 verdict（v3 §8 请求生命周期 / §15.2 写前账本）。
package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/MisonL/pve-ci/internal/archive"
	"github.com/MisonL/pve-ci/internal/assert"
	"github.com/MisonL/pve-ci/internal/buildbackend"
	"github.com/MisonL/pve-ci/internal/ciproj"
	"github.com/MisonL/pve-ci/internal/cliexit"
	"github.com/MisonL/pve-ci/internal/config"
	"github.com/MisonL/pve-ci/internal/faults"
	"github.com/MisonL/pve-ci/internal/guestassets"
	"github.com/MisonL/pve-ci/internal/journal"
	"github.com/MisonL/pve-ci/internal/ledger"
	"github.com/MisonL/pve-ci/internal/pvetransport"
	"github.com/MisonL/pve-ci/internal/qga"
	"github.com/MisonL/pve-ci/internal/secrets"
	"github.com/MisonL/pve-ci/internal/staging"
	"github.com/MisonL/pve-ci/internal/verdict"
)

const vmPhaseWorst = 54 * time.Minute

var ErrStepTimeout = errors.New("step timeout")

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

type stepEvidence struct {
	id     string
	stdout []byte
	appLog []byte
}

// RunMarker 构造可被 reaper 验证的 run 标记：pve-ci run=<id> tok=<hmac> ts=<unix>。
// HMAC 覆盖 vmid，标记挪到别的 VM 上即失效。
func RunMarker(key *secrets.Key, runID string, vmid int, now time.Time) string {
	ts := strconv.FormatInt(now.Unix(), 10)
	purpose := "run=" + runID + ":" + strconv.Itoa(vmid) + ":" + ts
	tok := strings.Repeat("0", 64)
	if key != nil {
		tok = key.Sign(purpose)
	}
	return "pve-ci run=" + runID + " tok=" + tok + " ts=" + ts
}

func encodePS(script string) string {
	u := utf16.Encode([]rune(script))
	b := make([]byte, len(u)*2)
	for i, val := range u {
		b[i*2] = byte(val)
		b[i*2+1] = byte(val >> 8)
	}
	return base64.StdEncoding.EncodeToString(b)
}

type RunOptions struct {
	KeepOnFailure bool
	NoDestroy     bool
	Force         bool
	Wait          time.Duration
}

type IdentityResult struct {
	PreKey         string
	FullKey        string
	Identity       string
	ProductsSHA    string
	SourceSHA      string
	TemplateDigest string
	Dirty          []string
}

type StepOutcome struct {
	ExitCode int
	Stdout   []byte
	AppLog   []byte
	Files    map[string][]byte
}

// Deps：注入缝。生产在 cmd 层接线；单测注入世界级 fake 与桩。
type Deps struct {
	T     pvetransport.Transport
	L     *ledger.Ledger
	Cache *Cache
	Emit  *verdict.Emitter
	Cfg   *config.Config
	Now   func() time.Time
	Loc   *time.Location

	StateDir      string
	PreflightFn   func(ctx context.Context) error
	IdentityFn    func(ctx context.Context) (IdentityResult, error)
	IdentityStage func(stageManifestSHA string) string
	BuildFn       func(ctx context.Context) (string, error)
	StepRunner    func(ctx context.Context, vmid int, st ciproj.StepSpec, w assert.Witness) (StepOutcome, error)
	RandomNonce   func() string
	RunID         string
	ISOBuild      func(staging.BuildRequest) (staging.ISOInfo, error)
	FullKeyFn     func(productsSHA string) string
	HMACKey       *secrets.Key
	Sleep         func(ctx context.Context, d time.Duration)
	ProductsExist func(productsSHA string) bool
	// RefreshArchive 是「用最终 verdict 重封归档」的接缝（nil 用默认实现）。
	RefreshArchive func(d Deps, v *verdict.Verdict) error
	// AllocVM 只透传外部（store）预留的 vmid；nil 时走内部 spare/空号扫描（v1）。
	AllocVM func(ctx context.Context) (int, error)
	// J 是事件写入视界（v3 走 store，v1 走账本）；nil 时回退到 L。
	J journal.View
}

// journalAppend 统一事件写入；faults/journal_fail 或存储失败都返回错误。
func (d Deps) journalAppend(typ string, data map[string]any) error {
	if d.J != nil {
		return d.J.Append(context.Background(), typ, data)
	}
	if d.L == nil {
		return nil
	}
	return d.L.Append(ledger.Event{Type: typ, RunID: runIDFrom(d), OwnerEpoch: d.L.CurrentEpoch(), Data: data})
}

// firstJournal 取可选注入的 journal 视界。
func firstJournal(js []journal.View) journal.View {
	if len(js) > 0 {
		return js[0]
	}
	return nil
}

// writeJournal 写一条事件；j 非 nil 时走 j（便于故障注入），否则回退账本。
func writeJournal(l *ledger.Ledger, j journal.View, runID, typ string, data map[string]any) error {
	if j != nil {
		return j.Append(context.Background(), typ, data)
	}
	if l == nil {
		return nil
	}
	return l.Append(ledger.Event{Type: typ, RunID: runID, OwnerEpoch: l.CurrentEpoch(), Data: data})
}

// JournalDeleteISO 写 ISO 删除意图；失败即拒绝删除。
func (d Deps) JournalDeleteISO(_ context.Context, runID, path string) error {
	return d.journalAppend(ledger.TypeISODeleteIssued, map[string]any{"runId": runID, "path": path})
}

func (d *Deps) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

func (d *Deps) loc() *time.Location {
	if d.Loc != nil {
		return d.Loc
	}
	return time.Local
}

// retainWindow：工作时段（HH:MM-HH:MM）60m、其余 30m；具体值取自 policy.failureRetain。
func retainWindow(fr ciproj.FailureRetain, now time.Time, loc *time.Location) time.Duration {
	t := now.In(loc)
	parts := strings.SplitN(fr.WorkWindow, "-", 2)
	if len(parts) == 2 {
		if start, err1 := time.Parse("15:04", parts[0]); err1 == nil {
			if end, err2 := time.Parse("15:04", parts[1]); err2 == nil {
				hhmm := time.Date(0, 1, 1, t.Hour(), t.Minute(), 0, 0, time.UTC)
				if !hhmm.Before(start) && hhmm.Before(end) {
					return fr.WorkRetainDuration()
				}
			}
		}
	}
	return fr.IdleRetainDuration()
}

func isInfraClass(c string) bool { return verdict.IsInfraClass(c) }

func strp(s string) *string { return &s }

func runIDFrom(d Deps) string {
	if d.RunID != "" {
		return d.RunID
	}
	return "runid-not-set"
}

// Run 执行并返回最终 verdict 与退出码。
func Run(ctx context.Context, d Deps, ci *ciproj.Project, opts RunOptions) (*verdict.Verdict, int) {
	runStart := d.now()
	nonce := "nonce-unset"
	if d.RandomNonce != nil {
		nonce = d.RandomNonce()
	}
	v := verdict.Verdict{
		SchemaVersion: verdict.SchemaVersion,
		RunID:         runIDFrom(d),
		Action:        "done",
		Evidence:      "this-run",
		Flags: verdict.Flags{
			KeepOnFailure: opts.KeepOnFailure || opts.NoDestroy,
			NoDestroy:     opts.NoDestroy,
			Force:         opts.Force,
		},
	}
	fullKeyUsed := ""
	productsUsed := ""
	epoch := d.L.CurrentEpoch()
	ev := func(typ string, data map[string]any) error {
		if d.J != nil {
			// 事件是终局事实，ctx 取消（Ctrl-C、整体超时）后仍要落库：database/sql
			// 对已取消的 ctx 立即返回 ctx.Err()，沿用它会丢 verdict_final，并把
			// cancelled 误降级成 internal/exit 50。
			return d.J.Append(context.WithoutCancel(ctx), typ, data)
		}
		return d.L.Append(ledger.Event{Type: typ, RunID: v.RunID, OwnerEpoch: epoch, Data: data})
	}
	progress := func(phase string, extra map[string]any) {
		m := map[string]any{"runId": v.RunID, "phase": phase}
		for k, val := range extra {
			m[k] = val
		}
		_ = d.Emit.Progress(m)
	}

	var (
		vmid    int
		witness = assert.Witness{Nonce: nonce}
		class   string
		isoInfo staging.ISOInfo
	)
	preparedOK := false
	buildTransient := false

	// priorLeak：此前某一轮的清理没做完（VM 可能残留）。清理证据是粘性的——后面
	// 再成功多少轮都不能把它洗白，否则泄漏的 VM 无人回收且 verdict 谎报已清理。
	priorLeak := false
	finalize := func() (*verdict.Verdict, int) {
		if class != "" {
			v.Status = verdict.StatusFailed
			v.FailureClass = strp(class)
			// retryable 只由重试预算决定（一期仅 build_infra_failed），
			// 且构建基础设施失败里只有 SSH/传输/超时类子类可重试（spec §25.5）。
			v.Retryable = verdict.IsRetryableClass(class)
			if class == verdict.FCBuildInfraFailed && !buildTransient {
				v.Retryable = false
			}
		} else if v.Status == "" {
			v.Status = verdict.StatusPassed
		}
		if v.Status == verdict.StatusPassed && !(v.Checks.HashReconcile && v.Checks.PreChecks) {
			v.Status = verdict.StatusFailed
			v.FailureClass = strp(verdict.FCInfraFailed)
			v.ErrorKind = strp("evidence_incomplete")
		}

		keep := (opts.KeepOnFailure || opts.NoDestroy) && v.Status == verdict.StatusFailed
		if vmid != 0 {
			switch {
			case keep:
				hard := ci.Policy.RetainHardTTLDuration()
				w := retainWindow(ci.Policy.FailureRetain, d.now(), d.loc())
				if w > hard {
					w = hard
				}
				until := d.now().Add(w)
				ictx, icancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
				isoOK, isoErr := deleteISO(ictx, d, v.RunID)
				icancel()
				v.Cleanup = verdict.Cleanup{Destroyed: false, ISODeleted: isoOK, RetainUntil: &until}
				cleanupLocalISO(isoInfo)
				if !isoOK {
					v.Checks.Teardown = false
					ev(ledger.TypeUnknownOp, map[string]any{"op": "iso_delete", "err": errString(isoErr)})
				}
				v.Checks.TeardownSkipped = true
				_ = d.L.SetRetainUntil(v.RunID, until)
				ev(ledger.TypeTeardownStarted, map[string]any{"skipped": true, "retainUntil": until.Format(time.RFC3339)})
			default:
				ev(ledger.TypeTeardownStarted, nil)
				progress("teardown", nil)
				tctx, tcancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
				defer tcancel()
				tStart := d.now()
				cu, cerr := doTeardown(tctx, d, vmid, v.RunID)
				v.Timings.Teardown += int64(d.now().Sub(tStart).Seconds())
				// 本轮 teardown 成功也不代表整个 run 干净：之前某轮漏清的 VM 还在。
				// 「此前泄漏过」记在 priorLeak 里（v.Cleanup 每轮会被这里覆盖）。
				v.Cleanup = cu
				if priorLeak {
					v.Cleanup.Destroyed = false
				}
				// 本地 ISO/staging 只服务于本次执行；VM 保现场不依赖它们，失败时也要清
				defer cleanupLocalISO(isoInfo)
				if cerr != nil {
					v.Checks.Teardown = false
					if v.Status == verdict.StatusPassed {
						v.Status = verdict.StatusFailed
						v.FailureClass = strp(verdict.FCInfraFailed)
						v.ErrorKind = strp("cleanup:" + cerr.Error())
						v.NextAction = strp("run-reap")
					}
				} else if priorLeak || !v.Cleanup.Destroyed {
					v.Checks.Teardown = false
					if v.Status == verdict.StatusPassed {
						v.Status = verdict.StatusFailed
						v.FailureClass = strp(verdict.FCInfraFailed)
						v.ErrorKind = strp("cleanup: earlier attempt left a VM")
						v.NextAction = strp("run-reap")
					}
				} else {
					v.Checks.Teardown = true
				}
			}
			if v.Status == verdict.StatusPassed && v.Checks.Teardown && !v.Checks.TeardownSkipped && d.HMACKey != nil && ci.Policy.Reuse.WarmSpare > 0 {
				if perr := provisionSpareAfterRun(context.WithoutCancel(ctx), d, ci); perr != nil {
					ev(ledger.TypeUnknownOp, map[string]any{"op": "spare_provision", "err": perr.Error()})
				}
			}
		} else if v.VM.VMID != 0 && !v.Cleanup.Destroyed {
			// 分配过 VM、但（上一次尝试的）清理没成功：不能声称 teardown 完成，
			// 残留的 VM 要按 run-reap 处理。此前无条件置 true，verdict 自相矛盾。
			v.Checks.Teardown = false
			if v.NextAction == nil {
				v.NextAction = strp("run-reap")
			}
		} else {
			v.Checks.Teardown = true // 未分配 VM（no_change/早失败）无 teardown 义务
		}
		if v.Status == verdict.StatusFailed && v.NextAction == nil {
			v.NextAction = strp("inspect-logs")
		}
		// 归档在 teardown 之前封存（保证日志耐久），但归档里的 verdict 必须反映最终判定：
		// teardown/保留现场结果确定后重写 verdict.json 并重新封存。
		if v.Archive != "" {
			refresh := refreshArchiveVerdict
			if d.RefreshArchive != nil {
				refresh = d.RefreshArchive
			}
			if aerr := refresh(d, &v); aerr != nil {
				_ = ev(ledger.TypeUnknownOp, map[string]any{"op": "archive_verdict", "err": aerr.Error()})
				// spec §20.5：归档里的判定没重封成功，这份绿就是无证据的绿。留着 passed 会让
				// GC 在保留期一过把它当普通通过归档回收，缓存也记一条 passed。
				if v.Status == verdict.StatusPassed {
					v.Status = verdict.StatusFailed
					v.FailureClass = strp(verdict.FCInfraFailed)
					v.NextAction = strp("inspect-logs")
				}
				if v.ErrorKind == nil {
					v.ErrorKind = strp("evidence:archive-verdict")
				}
			}
		}
		if jerr := ev(ledger.TypeVerdictFinal, map[string]any{"status": string(v.Status)}); jerr != nil {
			// 终态事实没写进去就不能回报成功：这是流水线内部缺陷（internal → 退出码 50），
			// 不是可重试的 infra（20）。必须同步把 verdict 本身降级为失败：
			// v3 worker 只看 verdict（不读退出码），留着 status=passed 会把没落账的 run 记为通过。
			v.Status = verdict.StatusFailed
			v.FailureClass = strp(verdict.FCInternal)
			v.Retryable = false
			if v.ErrorKind == nil {
				v.ErrorKind = strp("journal:verdict_final")
			}
			// stdout 契约是「永远一帧最终 verdict」：这里也要把降级后的 verdict 发出去。
			_ = d.Emit.Final(&v)
			return &v, cliexit.Code(v)
		}
		_ = ev(ledger.TypeLedgerCommitted, map[string]any{"unlocked": true})
		if d.Cache != nil && fullKeyUsed != "" && v.Status != verdict.StatusNoChange {
			evidence := "this-run"
			if rerr := d.Cache.Record(CacheEntry{FullKey: fullKeyUsed, PreKey: v.PreKey, RunID: v.RunID,
				TerminalAt: d.now().UTC(), Status: string(v.Status), Evidence: evidence, ProductsSHA: productsUsed}); rerr != nil {
				// 缓存持久化失败不可静默：该 key 已被 taint（本进程内不再命中），并记事件暴露。
				_ = ev(ledger.TypeUnknownOp, map[string]any{"op": "cache_record", "err": rerr.Error()})
				if v.Status != verdict.StatusPassed && v.ErrorKind == nil {
					v.ErrorKind = strp("cache_record: " + rerr.Error())
				}
			}
		}
		if err := d.Emit.Final(&v); err != nil {
			// 终帧没发出去同样不能回报成功：降级 verdict 后按 internal 退出（50），
			// 并再补发一次终帧（第一次可能只是瞬时写失败）。
			v.Status = verdict.StatusFailed
			v.FailureClass = strp(verdict.FCInternal)
			v.Retryable = false
			if v.ErrorKind == nil {
				v.ErrorKind = strp("emit:final")
			}
			_ = d.Emit.Final(&v)
			return &v, cliexit.Code(v)
		}
		code := cliexit.Code(v)
		if v.FailureClass != nil && *v.FailureClass == verdict.FCCancelled {
			code = cliexit.Interrupted
		}
		return &v, code
	}

	// 1. reconcile 先行
	if _, err := Reconcile(ctx, d.T, d.L, clockAdapter{d}, d.Cfg, d.HMACKey); err != nil {
		class = verdict.FCInfraFailed
		v.ErrorKind = strp("reconcile")
		return finalize()
	}

	// 2. preflight
	if d.PreflightFn != nil {
		if err := d.PreflightFn(ctx); err != nil {
			class = verdict.FCInfraFailed
			kind := "preflight: " + trimCLIXML(err.Error())
			if len(kind) > 400 {
				kind = kind[:400]
			}
			v.ErrorKind = strp(kind)
			v.NextAction = strp("fix-preflight:gate")
			return finalize()
		}
	}

	// 3. 身份
	idr, err := d.IdentityFn(ctx)
	if err != nil {
		// 工具链指纹探测走的是到构建机的 SSH：那是 build infra，一期重试预算只覆盖
		// build_infra_failed，一律归 infra_failed 会让构建机瞬断变成一次即终的失败。
		// 其余 identity 错误（模板配置、pvesh）仍属控制器侧 infra，不进构建重试循环。
		class = verdict.FCInfraFailed
		if errors.Is(err, buildbackend.ErrBuildInfra) {
			class = verdict.FCBuildInfraFailed
			// 与构建阶段同口径：只有 SSH/传输/超时类才进重试预算（spec §25.5）。
			buildTransient = errors.Is(err, buildbackend.ErrBuildInfraTransient)
		}
		v.ErrorKind = strp("identity")
		return finalize()
	}
	v.PreKey, v.Identity = idr.PreKey, idr.Identity
	v.Source = verdict.Source{SHA: idr.SourceSHA, Dirty: idr.Dirty}
	v.Template = verdict.Template{VMID: ci.VM.Template, Digest: idr.TemplateDigest}
	ev(ledger.TypeRequestReceived, map[string]any{"keepOnFailure": opts.KeepOnFailure})
	ev(ledger.TypeRunCreated, map[string]any{"identity": idr.Identity, "preKey": idr.PreKey, "ttl": "90s"})

	// 4. 构建 + 缓存
	ev(ledger.TypeBuildStarted, nil)
	progress("build", nil)
	buildStart := d.now()
	productsSHA, err := d.BuildFn(ctx)
	v.Timings.Build = int64(d.now().Sub(buildStart).Seconds())
	if err != nil {
		switch {
		case errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled):
			// 用户取消优先于任何构建分类；否则取消会被当成可重试 infra 再跑一轮。
			class = verdict.FCCancelled
		case errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded):
			// attempt 预算/run 期限把 ctx 掐断：是超时，不是「用户取消」（否则不会重试）。
			class = verdict.FCInfraTimeout
		case errors.Is(err, buildbackend.ErrConfigInvalid):
			// ci.json 写了后端无法满足的设置（例如非法的 build[].timeout）：
			// 这是配置问题，重试不会变好，也不能算编译失败。
			class = verdict.FCConfigInvalid
			v.Retryable = false
		case errors.Is(err, buildbackend.ErrBuildFailed):
			class = verdict.FCBuildFailed
		case errors.Is(err, buildbackend.ErrBuildInfra):
			class = verdict.FCBuildInfraFailed
			buildTransient = errors.Is(err, buildbackend.ErrBuildInfraTransient)
		default:
			class = verdict.FCInfraFailed
		}
		v.ErrorKind = strp("build: " + err.Error())
		return finalize()
	}
	productsUsed = productsSHA
	ev(ledger.TypeBuildDone, map[string]any{"productsSha": productsSHA})
	fullKey := idr.FullKey
	if d.FullKeyFn != nil {
		fullKey = d.FullKeyFn(productsSHA)
	}
	fullKeyUsed = fullKey
	productsOK := productsUsed != ""
	if d.ProductsExist != nil {
		productsOK = d.ProductsExist(productsUsed)
	}
	if d.Cache != nil && ci.Policy.Reuse.ResultCache && !opts.Force {
		hit, ok := d.Cache.Lookup(fullKey, time.Duration(ci.Policy.Reuse.MaxCacheAgeHours)*time.Hour, d.now(), productsOK)
		if ok {
			v.Status = verdict.StatusNoChange
			v.Evidence = "cache"
			v.CachedFromRunID = strp(hit.RunID)
			age := hit.AgeHours
			v.CachedAgeHours = &age
			return finalize()
		}
	}

	// 5. VM 准备（infra 失败允许一轮新 VM 重试；预算/水位不足不重试）
	attempt := 0
	for {
		attempt++
		if ws, why := probeWater(ctx, d); ws == "stop" || ws == "refuse" {
			class = verdict.FCInfraFailed
			v.ErrorKind = strp("capacity:" + ws + ":" + why)
			v.Attempts = append(v.Attempts, verdict.Attempt{VMID: 0, Class: class, Reason: why})
			break
		} else if ws == "warn" {
			progress("thin_water_warn", map[string]any{"detail": why})
		}
		var att qga.Attestation
		var perr error
		class, vmid, att, isoInfo, perr = prepareVM(ctx, d, ci, &v, nonce, progress, ev)
		if class == "" {
			preparedOK = true
			witness = assert.Witness{Nonce: nonce, MachineGUID: att.MachineGUID, BootID: att.BootID}
			break
		}
		reason := "vm_prepare"
		if perr != nil {
			reason = "vm_prepare: " + trimCLIXML(perr.Error())
		}
		v.Attempts = append(v.Attempts, verdict.Attempt{VMID: vmid, Class: class, Reason: reason})
		if v.ErrorKind == nil && perr != nil {
			kind := reason
			if len(kind) > 300 {
				kind = kind[:300]
			}
			v.ErrorKind = strp(kind)
		}
		ev(ledger.TypeUnknownOp, map[string]any{"phase": "vm_prepare", "class": class, "reason": reason})
		if (opts.KeepOnFailure || opts.NoDestroy) && vmid != 0 {
			// 保现场：不销毁、不换 VM 重试，留给 finalize 的 retain 分支
			break
		}
		if vmid != 0 {
			rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
			tStart := d.now()
			cu, rerr := doTeardown(rctx, d, vmid, v.RunID)
			v.Timings.Teardown += int64(d.now().Sub(tStart).Seconds())
			rcancel()
			// 重试前的清理也是本 run 的清理，而且是**粘性的**：任何一轮漏清（rerr != nil
			// 或 cu.Destroyed=false）都必须留进最终 verdict，不能被下一轮成功的 teardown
			// 覆盖——否则「第一轮留了台 VM + 第二轮全绿」会以 cleanup.destroyed=true 落账
			// 并进结果缓存，泄漏的 VM 再也没人收。
			leakedNow := rerr != nil || !cu.Destroyed
			v.Cleanup = cu
			if priorLeak || leakedNow {
				// 一旦有一轮漏清，这个 run 的清理证据就钉死在 false：后续轮次成功
				// 也不能把它洗白。
				priorLeak = true
				v.Cleanup.Destroyed = false
				v.Checks.Teardown = false
				if rerr != nil {
					ev(ledger.TypeUnknownOp, map[string]any{"vmid": vmid, "op": "retry_teardown", "err": rerr.Error()})
				} else {
					ev(ledger.TypeUnknownOp, map[string]any{"vmid": vmid, "op": "retry_teardown", "err": "destroy incomplete"})
				}
				if v.NextAction == nil || *v.NextAction == "" {
					v.NextAction = strp("run-reap")
				}
			}
			vmid = 0
			// 本次尝试的 staging 产物随尝试结束；下一次尝试会重新构建。
			cleanupLocalISO(isoInfo)
			isoInfo = staging.ISOInfo{}
		}
		if ctx.Err() != nil {
			// 取消/超时后不再开新一轮 VM 准备（teardown 已按 WithoutCancel 跑完）。
			break
		}
		rd, _ := time.ParseDuration(ci.Policy.RunDeadline)
		if attempt >= 2 || rd-d.now().Sub(runStart) < vmPhaseWorst {
			break
		}
		progress("retry_infra", map[string]any{"attempt": attempt})
	}
	if !preparedOK {
		// vmid==0 时 finalize 的默认 teardown 分支不会执行，这里兜底清 staging。
		cleanupLocalISO(isoInfo)
		return finalize()
	}

	// 6. 步骤链（收集证据供归档）
	stepsStart := d.now()
	var collected []stepEvidence
	for _, st := range ci.Steps {
		if st.Kind == "builtin" {
			continue
		}
		if cerr := ctx.Err(); cerr != nil {
			if errors.Is(cerr, context.DeadlineExceeded) {
				class = verdict.FCInfraTimeout
			} else {
				class = verdict.FCCancelled
			}
			v.Steps = append(v.Steps, verdict.StepResult{ID: st.ID, State: "skipped", Attempt: attempt})
			break
		}
		if ws, why := probeWater(ctx, d); ws == "stop" || ws == "refuse" {
			class = verdict.FCInfraFailed
			v.ErrorKind = strp("capacity:" + ws + ":" + why)
			v.Steps = append(v.Steps, verdict.StepResult{ID: st.ID, State: "skipped", Attempt: attempt})
			break
		} else if ws == "warn" {
			progress("thin_water_warn", map[string]any{"detail": why})
		}
		if rd, perr := time.ParseDuration(ci.Policy.RunDeadline); perr == nil && d.now().Sub(runStart) > rd {
			class = verdict.FCInfraTimeout
			v.Steps = append(v.Steps, verdict.StepResult{ID: st.ID, State: "skipped", Attempt: attempt})
			break
		}
		ev(ledger.TypeStepStarted, map[string]any{"step": st.ID})
		progress("step", map[string]any{"id": st.ID, "attempt": attempt})
		stepStart := d.now()
		stepWitness := witness
		stepWitness.StepID = st.ID
		out, err := d.StepRunner(ctx, vmid, st, stepWitness)
		stepMs := d.now().Sub(stepStart).Milliseconds()
		if err != nil {
			ev(ledger.TypeStepFinished, map[string]any{"step": st.ID, "err": err.Error()})
			state := "failed"
			switch {
			case errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled):
				class = verdict.FCCancelled
			case errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded):
				class = verdict.FCInfraTimeout
			case errors.Is(err, ErrStepTimeout):
				state = "timeout"
				if st.FailureKind == "infra" {
					class = verdict.FCInfraTimeout
				} else {
					class = verdict.FCTestTimeout
				}
			case errors.Is(err, qga.ErrPoisoned):
				class = verdict.FCInfraFailed
			default:
				class = verdict.FCInfraFailed
			}
			if len(out.Stdout) > 0 || len(out.AppLog) > 0 {
				collected = append(collected, stepEvidence{id: st.ID, stdout: out.Stdout, appLog: out.AppLog})
			}
			v.Steps = append(v.Steps, verdict.StepResult{ID: st.ID, State: state, Attempt: attempt,
				DurationMs: stepMs, Log: "steps/" + st.ID + ".log"})
			// 步骤失败的原因必须进 verdict：只看 status=failed 分不出超时、断言失败还是 guest 报错。
			if v.ErrorKind == nil {
				v.ErrorKind = strp("step " + st.ID + ": " + trimCLIXML(err.Error()))
			}
			break
		}
		if (st.LogPath != "" && len(out.AppLog) == 0) || (st.StdoutLog != "" && len(out.Stdout) == 0) {
			ev(ledger.TypeStepFinished, map[string]any{"step": st.ID, "err": "empty-log"})
			if st.FailureKind == "infra" {
				class = verdict.FCInfraFailed
			} else {
				class = verdict.FCInfraFailed
			}
			if len(out.Stdout) > 0 || len(out.AppLog) > 0 {
				collected = append(collected, stepEvidence{id: st.ID, stdout: out.Stdout, appLog: out.AppLog})
			}
			v.Steps = append(v.Steps, verdict.StepResult{ID: st.ID, State: "failed", Attempt: attempt, Log: "steps/" + st.ID + ".log"})
			break
		}
		var res assert.Result
		if st.Assert != nil {
			var aerr error
			res, aerr = assert.Run(*st.Assert, assert.LogSet{Stdout: out.Stdout, AppLog: out.AppLog, Files: out.Files}, stepWitness)
			if aerr != nil {
				ev(ledger.TypeStepFinished, map[string]any{"step": st.ID, "assertErr": aerr.Error()})
				if errors.Is(aerr, assert.ErrStaleLog) {
					class = verdict.FCAborted
				} else {
					class = verdict.FCInfraFailed
				}
				if len(out.Stdout) > 0 || len(out.AppLog) > 0 {
					collected = append(collected, stepEvidence{id: st.ID, stdout: out.Stdout, appLog: out.AppLog})
				}
				v.Steps = append(v.Steps, verdict.StepResult{ID: st.ID, State: "failed", Attempt: attempt,
					DurationMs: stepMs, Log: "steps/" + st.ID + ".log"})
				break
			}
		}
		if st.Assert != nil && st.Assert.RecordProbe != "" {
			if b, ok := out.Files["probe:"+st.Assert.RecordProbe]; ok {
				var m map[string]any
				if json.Unmarshal(trimJSONBOM(b), &m) == nil {
					if v.Probe == nil {
						v.Probe = map[string]any{}
					}
					for k, val := range m {
						v.Probe[k] = val
					}
				} else {
					ev(ledger.TypeUnknownOp, map[string]any{"op": "probe_parse", "step": st.ID})
				}
			} else if _, perr := out.Files["probe-error:"+st.Assert.RecordProbe]; perr {
				ev(ledger.TypeUnknownOp, map[string]any{"op": "probe_error", "step": st.ID})
			} else {
				ev(ledger.TypeUnknownOp, map[string]any{"op": "probe_missing", "step": st.ID})
			}
		}
		exitOK := false
		for _, e := range st.ExpectedExitCodes {
			if e == out.ExitCode {
				exitOK = true
			}
		}
		if !exitOK || len(res.Failed) > 0 {
			v.Steps = append(v.Steps, verdict.StepResult{ID: st.ID, State: "failed", Attempt: attempt,
				ExitCode: out.ExitCode, DurationMs: stepMs, Log: "steps/" + st.ID + ".log", AssertsPassed: res.AssertsPassed})
			ev(ledger.TypeStepFinished, map[string]any{"step": st.ID, "exit": out.ExitCode, "failedAsserts": res.Failed})
			collected = append(collected, stepEvidence{id: st.ID, stdout: out.Stdout, appLog: out.AppLog})
			if st.FailureKind == "infra" {
				class = verdict.FCInfraFailed
			} else {
				class = verdict.FCTestFailed
			}
			break
		}
		v.Steps = append(v.Steps, verdict.StepResult{ID: st.ID, State: "passed", Attempt: attempt,
			ExitCode: out.ExitCode, DurationMs: stepMs, Log: "steps/" + st.ID + ".log", AssertsPassed: res.AssertsPassed})
		ev(ledger.TypeStepFinished, map[string]any{"step": st.ID, "exit": out.ExitCode})
		collected = append(collected, stepEvidence{id: st.ID, stdout: out.Stdout, appLog: out.AppLog})
		heartbeatLease(ctx, d, vmid)
	}
	v.Timings.Steps = int64(d.now().Sub(stepsStart).Seconds())

	// 7. 本地归档封存（先归档再 teardown；脱敏在读回层由 logs 命令执行）
	if aerr := writeRunArchive(d, ci, &v, class, collected); aerr != nil {
		ev(ledger.TypeUnknownOp, map[string]any{"op": "archive", "err": aerr.Error()})
		if class == "" {
			class = verdict.FCInfraFailed
			v.ErrorKind = strp("evidence:archive")
		}
	}
	// 7b. 证据镜像（销毁前耐久副本人质）
	ev(ledger.TypeCollectDone, nil)
	mctx, mcancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer mcancel()
	mirrorEvidence(mctx, d, v.RunID)

	// 8. 候选 verdict 只进账本
	ev(ledger.TypeVerdictCandidate, map[string]any{"status": v.Status})
	// 故障注入：模拟 owner 在 candidate 之后崩溃；重启后由 Reconcile 收敛现场。
	if faults.Enabled("after_candidate") {
		os.Exit(137)
	}

	return finalize()
}

// clockAdapter 让 Reconcile 用 d.now。
type clockAdapter struct{ d Deps }

func (c clockAdapter) Now() time.Time { return c.d.now() }
func (c clockAdapter) MonoNS() int64  { return c.d.now().UnixNano() }

// prepareVM 分配 vmid 并完成 clone→start→QGA→见证→staged→prechecks。返回 (class, vmid)。
func prepareVM(ctx context.Context, d Deps, ci *ciproj.Project, v *verdict.Verdict, nonce string,
	progress func(string, map[string]any), ev func(string, map[string]any) error) (string, int, qga.Attestation, staging.ISOInfo, error) {

	// 每次尝试重新计 boot；失败的重试不把上一轮的 boot 留在最终 verdict 里
	v.Timings.Boot = 0
	var vmid int
	var isoInfo staging.ISOInfo
	fail := func(e error) (string, int, qga.Attestation, staging.ISOInfo, error) {
		// 取消/超时导致的准备失败不能被记成普通 infra：前者会让 retry 再开一台，
		// 后者会被当成「用户取消」而不是超时。
		cls := verdict.FCInfraFailed
		switch {
		case errors.Is(ctx.Err(), context.Canceled):
			cls = verdict.FCCancelled
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			cls = verdict.FCInfraTimeout
		}
		return cls, vmid, qga.Attestation{}, isoInfo, e
	}
	view, err := d.L.View()
	if err != nil {
		return fail(fmt.Errorf("ledger view: %w", err))
	}
	rows, err := d.T.QmList(ctx)
	if err != nil {
		return fail(fmt.Errorf("qm list: %w", err))
	}
	used := map[int]bool{}
	for _, r := range rows {
		used[r.VMID] = true
	}
	spareVMID, spareOK := 0, false
	if d.AllocVM == nil {
		spareVMID, spareOK = tryConsumeReadySpare(ctx, d, v, ci)
	}
	vmid = spareVMID
	if !spareOK && d.AllocVM != nil {
		// v3：worker 是唯一分配层，这里只透传已预留的号。
		id, aerr := d.AllocVM(ctx)
		if aerr != nil {
			return fail(fmt.Errorf("alloc vmid: %w", aerr))
		}
		// 预留号在 PVE 上已被别的 VM 占用（状态库回滚、手工 VM、旧 owner 残留）时绝不使用，
		// 更不能在后续 teardown 里碰它：直接失败并让 worker 释放本次分配。
		if used[id] {
			return verdict.FCInfraFailed, 0, qga.Attestation{}, isoInfo,
				fmt.Errorf("reserved vmid %d already occupied on PVE; refusing to use", id)
		}
		vmid = id
	}
	if !spareOK && d.AllocVM == nil {
		vmid = 0
		for vm := d.Cfg.VMID.CIStart; vm <= d.Cfg.VMID.CIEnd; vm++ {
			if _, alloc := view.VMIDsAllocated[vm]; !alloc && !used[vm] {
				vmid = vm
				break
			}
		}
		if vmid == 0 {
			return fail(errors.New("no free vmid in range"))
		}
	}
	ev(ledger.TypeVMIDAllocated, map[string]any{"vmid": vmid, "spare": spareOK})
	v.VM = verdict.VMInfo{VMID: vmid, Spare: spareOK}
	progress("vm_allocated", map[string]any{"vmid": vmid, "spare": spareOK})

	// ISO 组装 + 上传（三向不变量已在 staging 包保证）
	if d.StateDir == "" {
		return fail(errors.New("state dir unset"))
	}
	isoBuild := d.ISOBuild
	if isoBuild == nil {
		isoBuild = func(req staging.BuildRequest) (staging.ISOInfo, error) { return staging.Build(req, nil) }
	}
	iso, err := isoBuild(staging.BuildRequest{
		RunID: v.RunID, RepoDir: ci.RepoDir, StageEntries: ci.Stage,
		GuestScripts: guestassets.FS(), OutDir: d.StateDir, Nonce: nonce,
	})
	if err != nil {
		ev(ledger.TypeISOBuilt, map[string]any{"err": err.Error()})
		return fail(fmt.Errorf("iso build: %w", err))
	}
	isoInfo = iso
	ev(ledger.TypeISOBuilt, map[string]any{"sha": iso.SHA256})
	// identity 要绑定 stage manifest（v3 §13.1）：ISO 组装完成后才有这个摘要。
	if d.IdentityStage != nil && iso.ManifestSHA != "" {
		v.Identity = d.IdentityStage(iso.ManifestSHA)
	}
	if err := staging.UploadAndVerify(ctx, d.T, d.Cfg.Storage.ISO, iso); err != nil {
		return fail(fmt.Errorf("iso upload: %w", err))
	}
	ev(ledger.TypeISOUploaded, map[string]any{"sha": iso.SHA256})

	if !spareOK {
		// 意图先写后执行：journal 失败时绝不 clone，避免"动作发生但账本不知道"。
		if err := ev(ledger.TypeCloneStarted, map[string]any{"template": ci.VM.Template, "vmid": vmid}); err != nil {
			return fail(fmt.Errorf("clone intent: %w", err))
		}
		if _, err := d.T.QmClone(ctx, pvetransport.CloneParams{
			TemplateID: ci.VM.Template, VMID: vmid, Name: "ci-" + strings.ToLower(v.RunID),
			Description: RunMarker(d.HMACKey, v.RunID, vmid, d.now()),
		}); err != nil {
			return fail(fmt.Errorf("clone: %w", err))
		}
		_ = ev(ledger.TypeCloneDone, map[string]any{"vmid": vmid})
		zero, tags := 0, "pve-ci"
		if err := d.T.QmSet(ctx, pvetransport.SetParams{VMID: vmid, Protection: &zero, Tags: &tags}); err != nil {
			return fail(fmt.Errorf("clear protection: %w", err))
		}
		ev(ledger.TypeProtectionCleared, nil)
	}
	// 供给盘只能挂在停机的 VM 上：真机实测对运行中的 guest 热插 scsi1 会落到第二个
	// VirtIO SCSI 控制器并报 Code 12（warm spare 因此先关机再挂载、挂完重新开机）。
	if stOut, serr := d.T.QmStatus(ctx, vmid); serr == nil && strings.Contains(string(stOut), "running") {
		if err := ev(ledger.TypeStopIssued, map[string]any{"vmid": vmid, "phase": "prepare"}); err != nil {
			return fail(fmt.Errorf("stop intent: %w", err))
		}
		if _, err := d.T.QmStop(ctx, vmid); err != nil {
			return fail(fmt.Errorf("stop for scsi1 attach: %w", err))
		}
		ev(ledger.TypeVMStopped, map[string]any{"phase": "prepare"})
	}
	scsi := d.Cfg.Storage.ISO + ":iso/ci-" + v.RunID + ".iso,media=cdrom"
	if err := d.T.QmSet(ctx, pvetransport.SetParams{VMID: vmid, SCSIISO: &scsi}); err != nil {
		return fail(fmt.Errorf("attach scsi1: %w", err))
	}
	ev(ledger.TypeCDAttached, map[string]any{"drive": "scsi1"})
	bootStart := d.now()
	if err := ev(ledger.TypeStartIssued, map[string]any{"vmid": vmid}); err != nil {
		return fail(fmt.Errorf("start intent: %w", err))
	}
	if _, err := d.T.QmStart(ctx, vmid); err != nil {
		return fail(fmt.Errorf("start: %w", err))
	}
	ev(ledger.TypeVMStarted, nil)
	// 停机 attach 的 scsi1 在开机后才生效；qm start 返回时配置可能还没落盘，轮询等到 pending 清空
	sleep := d.Sleep
	if sleep == nil {
		sleep = sleepCtx
	}
	scsiClear := false
	for i := 0; i < 30; i++ {
		if cerr := ctx.Err(); cerr != nil {
			return fail(fmt.Errorf("scsi1 wait: %w", cerr))
		}
		pend, perr := d.T.QmPending(ctx, vmid)
		if perr != nil || !pendingHas(pend, "scsi1") {
			scsiClear = true
			break
		}
		sleep(ctx, 2*time.Second)
	}
	if !scsiClear {
		return fail(errors.New("scsi1 still pending after boot"))
	}

	// QGA 就绪 + 指纹见证
	startup, _ := time.ParseDuration(ci.VM.StartupTimeout)
	r := &qga.Runner{T: d.T, Now: d.now, PollInterval: 2 * time.Second, Sleep: d.Sleep}
	att, err := r.Bootstrap(ctx, vmid, d.now().Add(startup))
	if err != nil {
		return fail(fmt.Errorf("guest agent bootstrap: %w", err))
	}
	// boot = QmStart 起算到 QGA 就绪（含 scsi1 生效等待与引导轮询）
	v.Timings.Boot = int64(d.now().Sub(bootStart).Seconds())
	ev(ledger.TypeReadyProbe, map[string]any{"machineGuid": att.MachineGUID})
	ev(ledger.TypeEvidence, map[string]any{"nonce": nonce, "bootId": att.BootID})

	// staged：从 ISO 执行 stage-verify（encoded 启动器）
	if err := launchGuestScript(ctx, d.T, vmid, stageVerifyLauncher(nonce)); err != nil {
		return fail(fmt.Errorf("stage-verify: %w", err))
	}
	ev(ledger.TypeStaged, map[string]any{"hashesOk": true})
	v.Checks.HashReconcile = true
	v.Attestation.HashReconcile = true
	// prechecks
	if err := launchGuestScript(ctx, d.T, vmid, prechecksLauncher(nonce, d.now().Unix())); err != nil {
		detail := ""
		if pc, perr := d.T.FileReadAll(ctx, vmid, `C:\ci\evidence\prechecks.json`); perr != nil {
			detail = "evidence read: " + perr.Error()
		} else if bad := prechecksFailureDetail(pc); bad != "" {
			detail = bad
		}
		if detail != "" {
			return fail(fmt.Errorf("prechecks: %w (%s)", err, detail))
		}
		return fail(fmt.Errorf("prechecks: %w", err))
	}
	ev(ledger.TypePrechecks, map[string]any{"ok": true})
	v.Checks.PreChecks = true
	pc, perr := d.T.FileReadAll(ctx, vmid, `C:\ci\evidence\prechecks.json`)
	if perr != nil {
		return fail(fmt.Errorf("prechecks evidence: %w", perr))
	}
	sum := sha256.Sum256(pc)
	v.Attestation.PreChecksSHA = hex.EncodeToString(sum[:])
	// 网络侧无入口只能从外部证明：guest 内部自连不走防火墙，135 永远“通”
	ip := guestIPv4(pc)
	if ip == "" {
		return fail(errors.New("prechecks evidence: no guest ip, cannot verify network exposure"))
	}
	probeOut, perr := d.T.ExposureProbe(ctx, ip)
	if perr != nil {
		return fail(fmt.Errorf("prechecks: exposure probe: %w", perr))
	}
	if open := openPortsFromProbe(probeOut); len(open) > 0 {
		return fail(fmt.Errorf("prechecks: ports open from the PVE host: %v", open))
	}
	// 逐字段写入：整体赋值会把上面刚算出的 PreChecksSHA 一起抹掉
	v.Attestation.Nonce = nonce
	v.Attestation.MachineGUID = att.MachineGUID
	v.Attestation.BootID = att.BootID
	return "", vmid, att, isoInfo, nil
}

// pendingHas 判断 `qm pending` 输出里某设备是否有待应用的变更。
// PVE 9 输出 `cur <key>: ...`（当前）与 `new <key>: ...`（待应用）；PVE 8 用 `pending <key>: ...`。
// 只看 new/pending 行，cur 行是该设备当前就在配置里，不代表还没生效。
func pendingHas(out []byte, key string) bool {
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(strings.TrimSpace(line))
		if len(f) < 2 || (f[0] != "new" && f[0] != "pending") {
			continue
		}
		if strings.HasPrefix(f[1], key+":") {
			return true
		}
	}
	return false
}

// launchGuestScript 以固定 argv 的 EncodedCommand 跑 guest 脚本（b64 只含安全字符）。
// prechecksFailureDetail 从 guest 证据里挑出 FAIL 项，直接进 attempt reason（排障不用再登 VM）。
func prechecksFailureDetail(b []byte) string {
	var ev struct {
		Checks map[string]string `json:"checks"`
	}
	if err := json.Unmarshal(trimJSONBOM(b), &ev); err != nil {
		return ""
	}
	var bad []string
	for k, v := range ev.Checks {
		if strings.HasPrefix(v, "FAIL") {
			bad = append(bad, k+"="+v)
		}
	}
	sort.Strings(bad)
	return strings.Join(bad, "; ")
}

func launchGuestScript(ctx context.Context, t pvetransport.Transport, vmid int, encoded string) error {
	res, err := t.GuestExecSync(ctx, vmid, 60, []string{"powershell", "-NoProfile", "-ExecutionPolicy", "Bypass", "-EncodedCommand", encoded})
	if err != nil {
		return err
	}
	if !res.Exited || res.ExitCode != 0 {
		tail := strings.TrimSpace(string(res.ErrData) + " " + string(res.OutData))
		tail = strings.Join(strings.Fields(tail), " ")
		if len(tail) > 300 {
			tail = tail[:300] + "..."
		}
		if tail != "" {
			return fmt.Errorf("guest script exit %d (%s)", res.ExitCode, tail)
		}
		return fmt.Errorf("guest script exit %d", res.ExitCode)
	}
	return nil
}

// doTeardown：归属核验 → shutdown → destroy → 销毁证明（config 真消失 + 卷清单核对）→ ISO 受控删除。
func doTeardown(ctx context.Context, d Deps, vmid int, runID string) (verdict.Cleanup, error) {
	cu := verdict.Cleanup{}
	var (
		volids     []string
		destroyErr error
	)
	// 破坏性操作前先证明这台 VM 属于本 run：config 在时必须带有效 HMAC 且绑定本 vmid。
	// 状态库回滚/VMID 复用/旧 owner 残留都可能让预留号落在别人的 VM 上，这里必须硬拒绝。
	cfg, cerr := d.T.QmConfig(ctx, vmid)
	switch {
	case cerr == nil:
		kind, id, ok := VerifyMarker(d.HMACKey, descOfConfig(cfg), vmid)
		if !ok || kind != "run" || id != runID {
			return cu, fmt.Errorf("teardown: vmid %d ownership check failed (marker mismatch); refusing destructive ops", vmid)
		}
		volids = volidsFromConfig(cfg)
	case isConfigGone(cerr):
		// VM 已不存在：无归属可核，按原路径尝试收尾（destroy 会报不存在，最终 cleanup=false）。
	default:
		// 传输错误 ≠ VM 消失：归属无法证明，绝不动它。
		return cu, fmt.Errorf("teardown: ownership probe: %w", cerr)
	}

	// 第一段：停机 → 清保护位 → destroy（意图先写）→ 证明消失。
	// 意图写失败时绝不 destroy；第二段 ISO 删除仍然执行（两段互不跳过）。
	if err := d.journalAppend(ledger.TypeStopIssued, map[string]any{"vmid": vmid, "phase": "teardown"}); err != nil {
		destroyErr = fmt.Errorf("stop intent: %w", err)
	} else {
		if _, err := d.T.QmShutdown(ctx, vmid, 120, true); err != nil {
			_, _ = d.T.QmStop(ctx, vmid)
		}
		// 克隆继承模板的 protection=1；prepare 可能没走到清保护位就失败，这里幂等清一次
		zero := 0
		_ = d.T.QmSet(ctx, pvetransport.SetParams{VMID: vmid, Protection: &zero})
		evData := map[string]any{"vmid": vmid, "volids": toAny(volids)}
		if err := d.journalAppend(ledger.TypeDestroyIssued, evData); err != nil {
			destroyErr = fmt.Errorf("destroy intent: %w", err)
		} else if _, derr := d.T.QmDestroy(ctx, pvetransport.QmDestroyParams{VMID: vmid}); derr != nil {
			destroyErr = fmt.Errorf("destroy: %w", derr)
		} else if _, cerr := d.T.QmConfig(ctx, vmid); cerr == nil {
			destroyErr = errors.New("config-still-present")
		} else if !isConfigGone(cerr) {
			// 传输错误 ≠ config 已消失（防伪证）
			destroyErr = fmt.Errorf("config-verify-unresolved:%v", cerr)
		} else {
			if rerr := ResidueProof(ctx, d.T, d.Cfg.Storage.Thin, vmid, volids); rerr != nil {
				// 卷残留无法核验 = 销毁证明不完整：不能声明 destroyed（防伪证）。
				destroyErr = rerr
			}
			if destroyErr == nil {
				cu.Destroyed = true
				if aerr := d.journalAppend(ledger.TypeDestroyed, map[string]any{"vmid": vmid}); aerr != nil {
					// 证明已成立但 destroyed 事件没落账：v1 的 vmid 不会随账本释放，
					// 不能吞掉——记 unknown_op 并让本轮以 infra 失败暴露。
					_ = d.journalAppend(ledger.TypeUnknownOp, map[string]any{"vmid": vmid, "op": "destroyed", "err": aerr.Error()})
					destroyErr = fmt.Errorf("destroyed event: %w", aerr)
				}
			}
		}
	}

	// 第二段：ISO 删除（不受 destroy 失败影响）。
	isoOK, isoErr := deleteISO(ctx, d, runID)
	cu.ISODeleted = isoOK
	if destroyErr != nil {
		return cu, destroyErr
	}
	if isoErr != nil {
		return cu, fmt.Errorf("iso-delete:%v", isoErr)
	}
	return cu, nil
}

// reVMVolid 匹配 qm config 里的磁盘卷：
//   - 块存储（lvm/zfs）：<storage>:vm-<vmid>-disk-<n>
//   - 目录型存储（dir/nfs）：<storage>:<vmid>/vm-<vmid>-disk-<n>.qcow2（raw 同理）
//
// 两形都要认：漏掉目录型存储的卷，残留证明会把「卷还在」判成干净，随后释放 vmid。
var reVMVolid = regexp.MustCompile(`[a-z0-9-]+:(?:vm-[0-9]+-disk-[0-9]+|[0-9]+/vm-[0-9]+-disk-[0-9]+\.(?:qcow2|raw))`)

func volidsFromConfig(cfg []byte) []string {
	seen := map[string]bool{}
	var volids []string
	for _, m := range reVMVolid.FindAllString(string(cfg), -1) {
		if !seen[m] {
			seen[m] = true
			volids = append(volids, m)
		}
	}
	return volids
}

// descOfConfig 提取 qm config 文本里的 description 行（HMAC 标记所在处）。
func descOfConfig(cfg []byte) string {
	for _, line := range strings.Split(string(cfg), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "description:") {
			return strings.TrimSpace(strings.TrimPrefix(line, "description:"))
		}
	}
	return ""
}

func toAny(in []string) []any {
	out := make([]any, len(in))
	for i, s := range in {
		out[i] = s
	}
	return out
}

func mirrorEvidence(ctx context.Context, d Deps, runID string) {
	// 镜像目录来自配置（preflight log-mirror 项会做真实 put/get 探针暴露不匹配，
	// 失败事件 log_mirror 也会记账）。
	path := pvetransport.MirrorRoot(d.Cfg) + "/ci-log-" + runID + ".jsonl"
	var payload []byte
	if evs, err := d.L.Events(); err == nil {
		for _, e := range evs {
			if e.RunID != runID {
				continue
			}
			b, _ := json.Marshal(e)
			payload = append(payload, b...)
			payload = append(payload, '\n')
		}
	}
	// 镜像出口脱敏：影子账本存的是原文，上传前统一走 Redact。
	if err := d.T.LogMirrorPut(ctx, path, archive.Redact(payload)); err != nil {
		_ = d.L.Append(ledger.Event{Type: ledger.TypeUnknownOp, RunID: runID, OwnerEpoch: d.L.CurrentEpoch(),
			Data: map[string]any{"op": "log_mirror", "err": err.Error()}})
	}
}

// VerifyMarker 校验一段 VM description 标记：HMAC 有效且绑定本 vmid 时返回 kind/id。
func VerifyMarker(key *secrets.Key, desc string, vmid int) (kind, id string, ok bool) {
	m, parsed := parseMarker(desc)
	if !parsed || key == nil || !key.Verify(m.purpose(vmid), m.tok) {
		return "", "", false
	}
	return m.kind, m.id, true
}

func isConfigGone(err error) bool {
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "does not exist") || strings.Contains(s, "no such")
}

// ConfigGone 导出给 worker/supervisor 的销毁证明复用：只有明确的 not-found 才算 VM 已消失。
func ConfigGone(err error) bool { return err != nil && isConfigGone(err) }

// VolidsFromConfig 导出：从 qm config 文本提取该 VM 的磁盘卷 volid，供销毁后卷残留核对。
func VolidsFromConfig(cfg []byte) []string { return volidsFromConfig(cfg) }

// deleteISO：volid 经 pvesm path 解析（不硬编码挂载根）→ 受控删除 + 三验证。
func deleteISO(ctx context.Context, d Deps, runID string) (bool, error) {
	volid := d.Cfg.Storage.ISO + ":iso/ci-" + runID + ".iso"
	resolved, err := d.T.ISOPath(ctx, volid)
	if err != nil {
		return false, err
	}
	path := strings.TrimSpace(string(resolved))
	if jerr := d.JournalDeleteISO(ctx, runID, path); jerr != nil {
		return false, jerr
	}
	out, err := d.T.ISODelete(ctx, path)
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(string(out)) != "GONE" {
		return false, fmt.Errorf("iso still present")
	}
	// 完成事件必须走统一 journal（v3 即 SQLite）；只写临时账本会随 run 结束被删掉。
	// 事件写不下去 = 审计链缺环：ISO 虽已删除，也必须把失败暴露给调用方（不静默吞掉）。
	if jerr := d.journalAppend(ledger.TypeISODeleted, map[string]any{"runId": runID, "path": path}); jerr != nil {
		return true, fmt.Errorf("iso_deleted event: %w", jerr)
	}
	return true, nil
}

// heartbeatLease：每步成功后更新 guest 心跳文件（watchdog 第二层兜底的输入）。
func heartbeatLease(ctx context.Context, d Deps, vmid int) {
	script := "$ts=(Get-Date).ToUniversalTime().ToString('o');[IO.File]::WriteAllText('C:\\ci\\lease',$ts)"
	_, _ = d.T.GuestExecSync(ctx, vmid, 30, []string{"powershell", "-NoProfile", "-EncodedCommand", encodePS(script)})
}

// refreshArchiveVerdict：用最终 verdict 重写归档内的 verdict.json 并重新封存（Seal 幂等）。
// 归档本身在 teardown 前封存（日志耐久），但归档判定不能停在 teardown 前的 passed 推断。
func refreshArchiveVerdict(d Deps, v *verdict.Verdict) error {
	if v.Archive == "" || d.StateDir == "" {
		return nil
	}
	dir := filepath.Join(d.StateDir, filepath.FromSlash(v.Archive))
	b, err := json.MarshalIndent(struct {
		RunID        string          `json:"runId"`
		Status       string          `json:"status"`
		FailureClass *string         `json:"failureClass,omitempty"`
		ErrorKind    *string         `json:"errorKind,omitempty"`
		Retryable    bool            `json:"retryable"`
		Cleanup      verdict.Cleanup `json:"cleanup"`
		NextAction   *string         `json:"nextAction,omitempty"`
	}{v.RunID, string(v.Status), v.FailureClass, v.ErrorKind, v.Retryable, v.Cleanup, v.NextAction}, "", "  ")
	if err != nil {
		return err
	}
	// 与 steps 日志同出口口径：errorKind 可能带构建机/ssh 的 stderr，脱敏后再落盘。
	// 写 verdict 与重算清单在同一个写锁内完成：服务端 Verify/打包读不会看到中间态。
	return archive.UpdateSealed(dir, func() error {
		return os.WriteFile(filepath.Join(dir, "verdict.json"), archive.Redact(b), 0o600)
	})
}

// writeRunArchive：steps 日志/prechecks/attestation 落盘 → TruncateNonAssert → Seal。
func writeRunArchive(d Deps, ci *ciproj.Project, v *verdict.Verdict, failureClass string, collected []stepEvidence) error {
	if d.StateDir == "" {
		return fmt.Errorf("state dir unset")
	}
	rel := archive.RelPath(ci.Project, d.now(), v.RunID)
	dir := filepath.Join(d.StateDir, filepath.FromSlash(rel))
	// 归档路径必须留在 StateDir 之内：ci.Project 参与路径拼接，即使调用方绕过
	// ciproj.Parse 构造出带 ../ 的 project，也不得在状态目录外建目录或写文件。
	if back, rerr := filepath.Rel(d.StateDir, dir); rerr != nil || back == ".." || strings.HasPrefix(back, ".."+string(filepath.Separator)) {
		return fmt.Errorf("archive path %q escapes state dir", rel)
	}
	if err := os.MkdirAll(filepath.Join(dir, "steps"), 0o700); err != nil {
		return err
	}
	// 归档唯一写入口：guest 输出先脱敏再落盘（controller 自产的 attestation 不经过这里）。
	write := func(relPath string, b []byte) error {
		p := filepath.Join(dir, filepath.FromSlash(relPath))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return err
		}
		return os.WriteFile(p, archive.Redact(b), 0o600)
	}
	var assertPaths []string
	for _, se := range collected {
		merged := append(append([]byte{}, se.stdout...), '\n')
		merged = append(merged, se.appLog...)
		relPath := "steps/" + se.id + ".log"
		if err := write(relPath, merged); err != nil {
			return err
		}
		assertPaths = append(assertPaths, relPath)
	}
	att, _ := json.MarshalIndent(v.Attestation, "", "  ")
	attPath := filepath.Join(dir, "attestation.json")
	if err := os.WriteFile(attPath, att, 0o600); err != nil {
		return err
	}
	// 归档自带 verdict（GC 用 status 区分失败归档，失败按天保留）。
	// 本函数在 teardown/finalize 之前运行：此时只能确认"失败"或"待定"，
	// 绝不能先写 passed——refreshArchiveVerdict 若失败，passed 会让 GC 把
	// 清理失败的证据当成功归档整份删除。pending 由 classifyArchive 按未知保守保留。
	status := "pending"
	if failureClass != "" || !(v.Checks.HashReconcile && v.Checks.PreChecks) {
		status = verdict.StatusFailed
	}
	vb, _ := json.MarshalIndent(struct {
		Status       string `json:"status"`
		FailureClass string `json:"failureClass,omitempty"`
	}{Status: status, FailureClass: failureClass}, "", "  ")
	if err := write("verdict.json", vb); err != nil {
		return err
	}
	if err := archive.TruncateNonAssert(dir, assertPaths, 500<<20); err != nil {
		return fmt.Errorf("truncate: %w", err)
	}
	if err := archive.Seal(dir); err != nil {
		return fmt.Errorf("seal: %w", err)
	}
	v.Archive = rel
	return nil
}

// 两个 encoded 启动器（脚本内容是常量，UTF-16LE base64）。
func stageVerifyLauncher(nonce string) string {
	script := `$cd = Get-CimInstance Win32_LogicalDisk -Filter "DriveType=5" | Where-Object { Test-Path (Join-Path $_.DeviceID "manifest.sha256") } | Select-Object -First 1;` +
		`if (-not $cd) { exit 2 }; & (Join-Path ($cd.DeviceID + "\") "guest\stage-verify.ps1") -Nonce "` + nonce + `"; exit $LASTEXITCODE`
	return encodePS(script)
}

func prechecksLauncher(nonce string, unix int64) string {
	script := `& "C:\ci\pre-checks.ps1" -Nonce "` + nonce + `" -ControllerUnix ` + strconv.FormatInt(unix, 10) + `; exit $LASTEXITCODE`
	return encodePS(script)
}

// cleanupLocalISO：清理本机 staging 产物（远程 ISO 已由 deleteISO 处理）。
func cleanupLocalISO(iso staging.ISOInfo) {
	if iso.Path != "" {
		_ = os.Remove(iso.Path)
	}
	if iso.TempDir != "" {
		_ = os.RemoveAll(iso.TempDir)
	}
}

// tryConsumeReadySpare：从账本找 ready spare，status/current digest 与记录一致才 CAS 消费。
func tryConsumeReadySpare(ctx context.Context, d Deps, v *verdict.Verdict, ci *ciproj.Project) (int, bool) {
	if d.HMACKey == nil || ci.Policy.Reuse.WarmSpare <= 0 {
		return 0, false
	}
	evs, err := d.L.Events()
	if err != nil {
		return 0, false
	}
	ready := map[int]string{}
	for _, e := range evs {
		switch e.Type {
		case ledger.TypeSpareProvisioned:
			if vmid, ok := dataIntAny(e.Data, "vmid"); ok {
				digest, _ := e.Data["configDigest"].(string)
				ready[vmid] = digest
			}
		case ledger.TypeSpareConsumed, ledger.TypeSpareDiscarded, ledger.TypeDestroyed:
			if vmid, ok := dataIntAny(e.Data, "vmid"); ok {
				delete(ready, vmid)
			}
		}
	}
	if len(ready) == 0 {
		return 0, false
	}
	var ids []int
	for id := range ready {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	for _, vmid := range ids {
		// PVE 9 的 status/current 不含 digest，配置指纹只在 /config
		cur, gerr := vmConfigDigest(ctx, d.T, vmid)
		if gerr != nil || cur == "" || cur != ready[vmid] {
			continue
		}
		ok, err := ConsumeSpare(ctx, d.T, d.L, d.HMACKey, d.Cfg, v.RunID, vmid, cur, RunMarker(d.HMACKey, v.RunID, vmid, d.now()))
		if err == nil && ok {
			return vmid, true
		}
	}
	return 0, false
}

func dataIntAny(data map[string]any, key string) (int, bool) {
	if data == nil {
		return 0, false
	}
	switch n := data[key].(type) {
	case json.Number:
		i, err := n.Int64()
		if err != nil {
			return 0, false
		}
		return int(i), true
	case float64:
		return int(n), true
	case int:
		return n, true
	}
	return 0, false
}

// provisionSpareAfterRun：teardown 成功后补建一台 spare（同步一次性命令；失败只记事件，不影响结论）。
func provisionSpareAfterRun(ctx context.Context, d Deps, ci *ciproj.Project) error {
	if ready, rerr := ReadySparesVerified(ctx, d.T, d.L); rerr == nil && len(ready) >= ci.Policy.Reuse.WarmSpare {
		return nil
	}
	view, err := d.L.View()
	if err != nil {
		return err
	}
	rows, err := d.T.QmList(ctx)
	if err != nil {
		return err
	}
	used := map[int]bool{}
	for _, r := range rows {
		used[r.VMID] = true
	}
	for vmid := d.Cfg.VMID.CIStart; vmid <= d.Cfg.VMID.CIEnd; vmid++ {
		if used[vmid] {
			continue
		}
		if _, alloc := view.VMIDsAllocated[vmid]; alloc {
			continue
		}
		return ProvisionSpare(ctx, d.T, d.L, d.HMACKey, vmid, ci.VM.Template, d.now())
	}
	return nil
}

// trimCLIXML 去掉 PowerShell 进度/错误流串行化（`#< CLIXML ...`）尾巴：
// 它跟在真正的错误信息后面，整串没法读，也会把 errorKind 撑爆。
func trimCLIXML(s string) string {
	if i := strings.Index(s, "#< CLIXML"); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return s
}

func classOfVerdict(v *verdict.Verdict) string {
	if v == nil || v.FailureClass == nil {
		return ""
	}
	return *v.FailureClass
}

// sleepCtx 是可被取消打断的等待：默认 time.Sleep 在 ctx 取消后仍会睡满，
// 取消的 run 会继续占着单实例 worker。
func sleepCtx(ctx context.Context, dur time.Duration) {
	t := time.NewTimer(dur)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
