// Reaper：按所有权证据强度分级回收（v3 §15.3 reaper 分层）。
// 证据=description 中的 HMAC 标记 `pve-ci <run|spare>=<id> tok=<hex> ts=<unix>`；
// ≤899 永不触碰；HMAC 无效只告警；销毁前逐字段复核（重读 config）、任务收敛才允许 unlock。
package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MisonL/pve-ci/internal/config"
	"github.com/MisonL/pve-ci/internal/journal"
	"github.com/MisonL/pve-ci/internal/ledger"
	"github.com/MisonL/pve-ci/internal/pvetransport"
	"github.com/MisonL/pve-ci/internal/schema"
	"github.com/MisonL/pve-ci/internal/secrets"
)

type VMInfo struct {
	VMID        int
	Name        string
	Description string
	Status      string
}

type Action struct {
	VMID    int
	Class   string // destroy | warn | skip
	Reason  string
	Purpose string
}

type ReapInput struct {
	VMs         []VMInfo
	View        *ledger.View
	Now         time.Time
	Key         *secrets.Key
	SpareMaxAge time.Duration
}

var reMarker = regexp.MustCompile(`^pve-ci (run|spare)=([A-Za-z0-9-]+) tok=([0-9a-f]{64}) ts=([0-9]+)$`)

type marker struct {
	kind, id, tok string
	ts            time.Time
}

func parseMarker(desc string) (marker, bool) {
	m := reMarker.FindStringSubmatch(strings.TrimSpace(desc))
	if m == nil {
		return marker{}, false
	}
	unix, err := strconv.ParseInt(m[4], 10, 64)
	if err != nil {
		return marker{}, false
	}
	return marker{kind: m[1], id: m[2], tok: m[3], ts: time.Unix(unix, 0).UTC()}, true
}

// MarkerTime 返回标记里的时间戳（调用方必须先 VerifyMarker 通过才可采信）。
func MarkerTime(desc string) (time.Time, bool) {
	m, ok := parseMarker(desc)
	if !ok {
		return time.Time{}, false
	}
	return m.ts, true
}

// purpose 把标记绑定到具体 vmid：复制到别的 VM 上 HMAC 即失效。
func (m marker) purpose(vmid int) string {
	return m.kind + "=" + m.id + ":" + strconv.Itoa(vmid) + ":" + strconv.FormatInt(m.ts.Unix(), 10)
}

const reapGrace = 15 * time.Minute

// ReapPlan 只做判定，不产生任何写操作（预览=Plan 的输出）。
func ReapPlan(in ReapInput) []Action {
	var acts []Action
	for _, vm := range in.VMs {
		if vm.VMID < 900 || vm.VMID > 999 {
			continue // 其它 VM（含 100/899 及一切 900 以下）永不触碰
		}
		m, ok := parseMarker(vm.Description)
		if !ok {
			acts = append(acts, Action{VMID: vm.VMID, Class: "warn", Reason: "unmarked-900-vm"})
			continue
		}
		if !in.Key.Verify(m.purpose(vm.VMID), m.tok) {
			acts = append(acts, Action{VMID: vm.VMID, Class: "warn", Reason: "bad-hmac"})
			continue
		}
		age := in.Now.Sub(m.ts)
		switch m.kind {
		case "run":
			rs := in.View.Runs[m.id]
			if rs == nil {
				if age > reapGrace {
					acts = append(acts, Action{VMID: vm.VMID, Class: "destroy", Reason: "orphan-grace-passed", Purpose: m.purpose(vm.VMID)})
				} else {
					acts = append(acts, Action{VMID: vm.VMID, Class: "skip", Reason: "grace-window"})
				}
				continue
			}
			if !rs.Terminal {
				acts = append(acts, Action{VMID: vm.VMID, Class: "skip", Reason: "active-run"})
				continue
			}
			if rs.RetainUntil != nil && in.Now.Before(*rs.RetainUntil) {
				acts = append(acts, Action{VMID: vm.VMID, Class: "skip", Reason: "retain-until"})
				continue
			}
			acts = append(acts, Action{VMID: vm.VMID, Class: "destroy", Reason: "terminal-run", Purpose: m.purpose(vm.VMID)})
		case "spare":
			if age > in.SpareMaxAge {
				acts = append(acts, Action{VMID: vm.VMID, Class: "destroy", Reason: "spare-max-age", Purpose: m.purpose(vm.VMID)})
			} else {
				acts = append(acts, Action{VMID: vm.VMID, Class: "skip", Reason: "spare-fresh"})
			}
		}
	}
	return acts
}

type ExecReport struct {
	Destroyed []int
	Waiting   []int
	Errors    []string
}

// ReapExecute 执行 destroy 类动作：dryRun 时零调用；否则先重读 config 复核标记，
// 锁未清时先证明相关任务已收敛，才允许 unlock。
func ReapExecute(ctx context.Context, t pvetransport.Transport, l *ledger.Ledger, acts []Action, dryRun bool, key *secrets.Key, cfg *config.Config, js ...journal.View) (ExecReport, error) {
	j := firstJournal(js)
	var rep ExecReport
	if dryRun {
		for _, a := range acts {
			if a.Class == "destroy" {
				rep.Waiting = append(rep.Waiting, a.VMID) // 预览把 destroy 挂在 waiting 里，表示"待执行"
			}
		}
		return rep, nil
	}
	// 孤儿 run（账本无 RunCreated）写带 RunID 的意图会让 ledger View 凭空造出一个非终态
	// RunState，下一轮 ReapPlan 把它当 active-run 永久跳过。是否归属只看账本已有事实。
	var viewRuns map[string]*ledger.RunState
	if v, verr := l.View(); verr == nil {
		viewRuns = v.Runs
	}
	for _, a := range acts {
		if a.Class != "destroy" {
			continue
		}
		// 销毁前逐字段复核：重读 config，标记必须仍在本 VM 且 HMAC 有效
		cfgOut, err := t.QmConfig(ctx, a.VMID)
		if err != nil {
			rep.Errors = append(rep.Errors, fmt.Sprintf("%d: reread config: %v", a.VMID, err))
			continue
		}
		desc := ""
		hasLock := false
		for _, line := range strings.Split(string(cfgOut), "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "description:") {
				desc = strings.TrimSpace(strings.TrimPrefix(line, "description:"))
			}
			if strings.HasPrefix(line, "lock:") {
				hasLock = true
			}
		}
		m, ok := parseMarker(desc)
		if !ok || m.purpose(a.VMID) != a.Purpose || !key.Verify(m.purpose(a.VMID), m.tok) {
			rep.Errors = append(rep.Errors, fmt.Sprintf("%d: marker changed since plan", a.VMID))
			continue
		}
		if hasLock {
			settled, proof, err := tasksSettledProof(ctx, t)
			if err != nil {
				rep.Errors = append(rep.Errors, fmt.Sprintf("%d: task check: %v", a.VMID, err))
				continue
			}
			if !settled {
				rep.Waiting = append(rep.Waiting, a.VMID)
				continue
			}
			if err := t.QmUnlock(ctx, a.VMID, proof); err != nil {
				rep.Errors = append(rep.Errors, fmt.Sprintf("%d: unlock: %v", a.VMID, err))
				continue
			}
		}
		volids := volidsFromConfig(cfgOut)
		// 意图归属到账本里已有的 run（spare 与孤儿无归属）：ledger View 只把带 RunID 的事件
		// 挂进 RunState.Events，reconcile 的 destroyIssued 才能在 VM 消失后读回卷清单；
		// 账本里没有该 run 时保持 RunID 为空，防止凭空造出非终态 RunState。
		runID := ""
		if m.kind == "run" && viewRuns[m.id] != nil {
			runID = m.id
		}
		// 意图先写后执行：journal 失败时不停机、不销毁。卷清单随意图持久化，
		// 后续 reconcile 在 VM 消失后才能核对 thin 存储残留（空清单会零迭代误判通过）。
		if ierr := writeJournal(l, j, runID, ledger.TypeDestroyIssued, map[string]any{
			"vmid": a.VMID, "volids": toAny(volids), "by": "reap",
		}); ierr != nil {
			return rep, fmt.Errorf("reap %d: destroy intent: %w", a.VMID, ierr)
		}
		// 保现场的 VM 仍在运行，qm destroy 会拒绝（真机：VM is running - destroy failed）；
		// 保留窗口已过，先强制停机。已停机的 VM 这里可能报错，交给 destroy 兜底。
		_, _ = t.QmStop(ctx, a.VMID)
		if _, err := t.QmDestroy(ctx, pvetransport.QmDestroyParams{VMID: a.VMID}); err != nil {
			rep.Errors = append(rep.Errors, fmt.Sprintf("%d: destroy: %v", a.VMID, err))
			continue
		}
		// 销毁证明：config 必须明确消失；有磁盘卷的还要证明 thin 存储里无残留。
		// 传输错误或卷残留都按"未证实"处理，不记 destroyed、不释放任何东西。
		if _, cerr := t.QmConfig(ctx, a.VMID); cerr == nil {
			rep.Errors = append(rep.Errors, fmt.Sprintf("%d: destroy unverified: VM still present", a.VMID))
			continue
		} else if !isConfigGone(cerr) {
			rep.Errors = append(rep.Errors, fmt.Sprintf("%d: destroy unverified: %v", a.VMID, cerr))
			continue
		}
		if rerr := ResidueProof(ctx, t, cfg.Storage.Thin, a.VMID, volids); rerr != nil {
			rep.Errors = append(rep.Errors, fmt.Sprintf("%d: destroy unverified: %v", a.VMID, rerr))
			continue
		}
		if err := l.Append(ledger.Event{
			Type: ledger.TypeReapEvent, OwnerEpoch: l.CurrentEpoch(),
			Data: map[string]any{"vmid": a.VMID, "reason": a.Reason},
		}); err != nil {
			return rep, err
		}
		if err := l.Append(ledger.Event{
			Type: ledger.TypeDestroyed, OwnerEpoch: l.CurrentEpoch(),
			Data: map[string]any{"vmid": a.VMID},
		}); err != nil {
			return rep, err
		}
		rep.Destroyed = append(rep.Destroyed, a.VMID)
	}
	return rep, nil
}

// tasksSettledProof：证明"相关任务已收敛"，返回可审计的证明结构——
// 有历史任务用其真实 UPID；无任何任务时用 settled 理由（不再伪造 UPID）。
func tasksSettledProof(ctx context.Context, t pvetransport.Transport) (bool, *pvetransport.TaskSettled, error) {
	out, err := t.PveshGet(ctx, pvetransport.PveshPath{Kind: pvetransport.PTasksList})
	if err != nil {
		return false, nil, err
	}
	var tasks []struct {
		UPID   string `json:"upid"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(out, &tasks); err != nil {
		return false, nil, fmt.Errorf("parse tasks: %w", err)
	}
	lastUPID := ""
	for _, tk := range tasks {
		if tk.Status == "running" {
			return false, nil, nil
		}
		lastUPID = tk.UPID
	}
	if lastUPID != "" {
		return true, &pvetransport.TaskSettled{UPID: lastUPID, Status: "settled:last-task-finished"}, nil
	}
	return true, &pvetransport.TaskSettled{Status: "settled:no-running-tasks"}, nil
}

// 孤儿 ISO 巡检：存储里 ci-<runid>.iso 且该 run 无活动/保留引用 → 受控删除。
// 正则只负责把文件名里的 run id 抠出来；是否合法交给 schema.ValidRunID（单一出处）：
// 后缀 4 位（CLI mint）与 8 位 hex（服务端 mint）都是真的，此前只认 4 位会把服务端
// 的孤儿 ISO 全漏掉。
var reCIISO = regexp.MustCompile(`^[a-z0-9-]+:iso/(ci-(.+)\.iso)$`)

// ISOVol 是 ISO 存储里一条本工具生成的镜像引用（文件名带 runID，可回溯归属）。
type ISOVol struct {
	VolID string
	RunID string
}

// ISOVols 解析 pvesh storage content，挑出 ci-<runID>.iso。
// runID 语法在这里唯一判定：对不上的一律当外来文件，reconcile 与 reap 共用这份判定。
func ISOVols(contentJSON []byte) ([]ISOVol, error) {
	var vols []struct {
		VolID string `json:"volid"`
	}
	if err := json.Unmarshal(contentJSON, &vols); err != nil {
		return nil, fmt.Errorf("parse storage content: %w", err)
	}
	var out []ISOVol
	for _, v := range vols {
		if m := reCIISO.FindStringSubmatch(v.VolID); m != nil && schema.ValidRunID(m[2]) {
			out = append(out, ISOVol{VolID: v.VolID, RunID: m[2]})
		}
	}
	return out, nil
}

// PlanOrphanISOs 纯判定：输入存储 content JSON，返回可回收的 ISO 文件名。
func PlanOrphanISOs(l *ledger.Ledger, contentJSON []byte) ([]string, error) {
	vols, err := ISOVols(contentJSON)
	if err != nil {
		return nil, err
	}
	evs, err := l.Events()
	if err != nil {
		return nil, err
	}
	type runRef struct {
		finished bool
		retained bool
	}
	runs := map[string]*runRef{}
	retain := map[string]bool{}
	now := time.Now().UTC()
	for _, e := range evs {
		if e.RunID == "" {
			continue
		}
		r, ok := runs[e.RunID]
		if !ok {
			r = &runRef{}
			runs[e.RunID] = r
		}
		switch e.Type {
		case ledger.TypeVerdictFinal, ledger.TypeLost, ledger.TypeAbandon:
			r.finished = true
		case ledger.TypeRetainSet:
			if s, ok := e.Data["until"].(string); ok {
				if t, perr := time.Parse(time.RFC3339, s); perr == nil && now.Before(t) {
					retain[e.RunID] = true
					r.retained = true
				}
			}
		}
	}
	var plan []string
	for _, v := range vols {
		if r := runs[v.RunID]; r != nil && (!r.finished || r.retained) {
			continue // 活动或保留中
		}
		if idx := strings.LastIndex(v.VolID, "/"); idx >= 0 {
			plan = append(plan, v.VolID[idx+1:])
		}
	}
	sort.Strings(plan)
	return plan, nil
}

// ReapOrphanISOs：对 PlanOrphanISOs 结果执行受控删除（三验证），返回已删文件名。
func ReapOrphanISOs(ctx context.Context, t pvetransport.Transport, l *ledger.Ledger, isoStorage string, js ...journal.View) ([]string, error) {
	j := firstJournal(js)
	content, err := t.PveshGet(ctx, pvetransport.PveshPath{Kind: pvetransport.PStorageContent, Storage: isoStorage})
	if err != nil {
		return nil, err
	}
	plan, err := PlanOrphanISOs(l, content)
	if err != nil {
		return nil, err
	}
	// 归属只看账本已有的 run（与 ReapExecute 同口径）：给不存在的 run 写带 RunID 的事件，
	// 会让 View 凭空造出一个非终态 RunState，之后 ReapPlan 把它当 active-run 永久跳过。
	var viewRuns map[string]*ledger.RunState
	if v, verr := l.View(); verr == nil {
		viewRuns = v.Runs
	}
	var deleted []string
	var perErrs []error
	for _, base := range plan {
		resolved, rerr := t.ISOPath(ctx, isoStorage+":iso/"+base)
		if rerr != nil {
			perErrs = append(perErrs, fmt.Errorf("%s: resolve: %w", base, rerr))
			continue
		}
		runID := ""
		if m := reCIISO.FindStringSubmatch(isoStorage + ":iso/" + base); m != nil && viewRuns[m[2]] != nil {
			runID = m[2]
		}
		if ierr := writeJournal(l, j, runID, ledger.TypeISODeleteIssued, map[string]any{"file": base, "by": "reap"}); ierr != nil {
			perErrs = append(perErrs, fmt.Errorf("%s: delete intent: %w", base, ierr))
			continue
		}
		out, derr := t.ISODelete(ctx, strings.TrimSpace(string(resolved)))
		if derr != nil {
			perErrs = append(perErrs, fmt.Errorf("%s: delete: %w", base, derr))
			continue
		}
		if strings.TrimSpace(string(out)) != "GONE" {
			perErrs = append(perErrs, fmt.Errorf("%s: still present", base))
			continue
		}
		// 删除已落地，但完成事件写不进账本必须报错：静默吞掉等于账本与存储各说各话。
		if aerr := l.Append(ledger.Event{Type: ledger.TypeISODeleted, RunID: runID,
			OwnerEpoch: l.CurrentEpoch(), Data: map[string]any{"file": base}}); aerr != nil {
			perErrs = append(perErrs, fmt.Errorf("%s: iso_deleted event: %w", base, aerr))
		}
		deleted = append(deleted, base)
	}
	return deleted, errors.Join(perErrs...)
}
