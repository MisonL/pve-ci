// Preflight 三阶段门禁（v3 §8 步骤 12 见证与预检 / §9.2 模板校验）：bootstrap 豁免 template/identity/repo 部分项；
// offline-safe 跳过一切写探针。fixture 附加项：备份窗口、备份任务锁、宿主时钟偏差。
package preflight

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/MisonL/pve-ci/internal/archive"
	"github.com/MisonL/pve-ci/internal/clock"
	"github.com/MisonL/pve-ci/internal/config"
	"github.com/MisonL/pve-ci/internal/ledger"
	"github.com/MisonL/pve-ci/internal/lock"
	"github.com/MisonL/pve-ci/internal/paths"
	"github.com/MisonL/pve-ci/internal/pvetransport"
	"github.com/MisonL/pve-ci/internal/secrets"
	"github.com/MisonL/pve-ci/internal/templateverify"
)

type Item struct {
	ID     string `json:"id"`
	State  string `json:"state"` // ok | fail | skipped
	Reason string `json:"reason,omitempty"`
}

type Result struct {
	Ready bool   `json:"ready"`
	Items []Item `json:"items"`
}

func redactedItem(it Item) Item {
	it.Reason = string(archive.Redact([]byte(it.Reason)))
	return it
}

type Options struct {
	Phase       string // bootstrap | pre-build | pre-run
	OfflineSafe bool
	Now         time.Time
	StateDir    string
	LedgerFile  string
	CIJSONPath  string
	KeyFile     string
	Lookup      func(string) (string, error)
}

// CheckBackupWindow：配置格式 "Sun 05:00-06:00[,Sat 05:00-06:00]"；空配置表示不限制。
// 复用 config.ParseBackupWindowEntry：跨零点窗口（如 Sat 23:00-01:00）在当天 [start,24:00]
// 与次日 [00:00,end] 两段内都算命中；此前 smin>emin 时恒不命中（窗口静默失效）。
func CheckBackupWindow(cfg *config.Config, now time.Time) Item {
	if cfg == nil || strings.TrimSpace(cfg.BackupWindow) == "" {
		return redactedItem(Item{ID: "backup-window", State: "ok"})
	}
	mins := now.Hour()*60 + now.Minute()
	for _, spec := range strings.Split(cfg.BackupWindow, ",") {
		spec = strings.TrimSpace(spec)
		if spec == "" {
			continue
		}
		day, smin, emin, err := config.ParseBackupWindowEntry(spec)
		if err != nil {
			return redactedItem(Item{ID: "backup-window", State: "fail", Reason: "bad backupWindow entry " + spec})
		}
		if withinBackupWindow(day, smin, emin, now.Weekday(), mins) {
			return redactedItem(Item{ID: "backup-window", State: "fail", Reason: "within vzdump window (" + spec + ")"})
		}
	}
	return redactedItem(Item{ID: "backup-window", State: "ok"})
}

// withinBackupWindow 判断 nowDay/mins 是否落在一周内名为 day、[smin,emin] 的窗口里。
// 两端都含；smin > emin 表示跨零点（当天从 smin 到 24:00，次日从 00:00 到 emin）。
func withinBackupWindow(day time.Weekday, smin, emin int, nowDay time.Weekday, mins int) bool {
	if nowDay == day {
		if smin <= emin {
			return mins >= smin && mins <= emin
		}
		return mins >= smin
	}
	if smin > emin && nowDay == (day+1)%7 {
		return mins <= emin
	}
	return false
}

func CheckThinWater(ctx context.Context, t pvetransport.Transport, cfg *config.Config) Item {
	out, err := t.ThinWater(ctx)
	if err != nil {
		return redactedItem(Item{ID: "thin-water", State: "fail", Reason: err.Error()})
	}
	data, meta, perr := pvetransport.ParseThinWater(string(out))
	if perr != nil {
		return redactedItem(Item{ID: "thin-water", State: "fail", Reason: "unparsable lvs output: " + string(out)})
	}
	switch {
	case meta >= float64(cfg.Thresholds.MetaRefuse):
		return redactedItem(Item{ID: "thin-water", State: "fail", Reason: fmt.Sprintf("meta %.2f%% >= %d%%", meta, cfg.Thresholds.MetaRefuse)})
	case data >= float64(cfg.Thresholds.ThinStop):
		return redactedItem(Item{ID: "thin-water", State: "fail", Reason: fmt.Sprintf("data %.2f%% >= stop %d%% (abort run)", data, cfg.Thresholds.ThinStop)})
	case data >= float64(cfg.Thresholds.ThinRefuse):
		return redactedItem(Item{ID: "thin-water", State: "fail", Reason: fmt.Sprintf("data %.2f%% >= refuse %d%% (stop new VMs)", data, cfg.Thresholds.ThinRefuse)})
	case data >= float64(cfg.Thresholds.ThinWarn):
		return redactedItem(Item{ID: "thin-water", State: "ok", Reason: fmt.Sprintf("warn: data %.2f%% >= %d%%", data, cfg.Thresholds.ThinWarn)})
	}
	return redactedItem(Item{ID: "thin-water", State: "ok"})
}

func CheckVMIDFree(ctx context.Context, t pvetransport.Transport, cfg *config.Config, view *ledger.View) Item {
	rows, err := t.QmList(ctx)
	if err != nil {
		return redactedItem(Item{ID: "vmid-free", State: "fail", Reason: err.Error()})
	}
	live := map[int]bool{}
	for _, r := range rows {
		live[r.VMID] = true
	}
	free := 0
	for v := cfg.VMID.CIStart; v <= cfg.VMID.CIEnd; v++ {
		if live[v] {
			continue
		}
		if _, allocated := view.VMIDsAllocated[v]; allocated {
			continue
		}
		free++
	}
	need := 1 + cfg.Reuse.WarmSpare // maxParallel(v1)=1 + spare
	if free < need {
		return redactedItem(Item{ID: "vmid-free", State: "fail", Reason: fmt.Sprintf("free vmid %d < need %d", free, need)})
	}
	return redactedItem(Item{ID: "vmid-free", State: "ok", Reason: fmt.Sprintf("free=%d", free)})
}

func CheckStorageISO(ctx context.Context, t pvetransport.Transport, cfg *config.Config, offlineSafe bool, tmpDir string) Item {
	if offlineSafe {
		return redactedItem(Item{ID: "storage-iso", State: "skipped", Reason: "offline-safe"})
	}
	ts := time.Now().Unix()
	name := fmt.Sprintf("ci-probe-%d.iso", ts)
	local := tmpDir + "/" + name
	if err := os.WriteFile(local, []byte("pve-ci probe"), 0o600); err != nil {
		return redactedItem(Item{ID: "storage-iso", State: "fail", Reason: err.Error()})
	}
	defer os.Remove(local)
	if err := t.IsoPut(ctx, local, cfg.Storage.ISO+":iso/"+name); err != nil {
		return redactedItem(Item{ID: "storage-iso", State: "fail", Reason: err.Error()})
	}
	resolved, rerr := t.ISOPath(ctx, cfg.Storage.ISO+":iso/"+name)
	if rerr != nil {
		return redactedItem(Item{ID: "storage-iso", State: "fail", Reason: "probe resolve: " + rerr.Error()})
	}
	if _, err := t.ISODelete(ctx, strings.TrimSpace(string(resolved))); err != nil {
		return redactedItem(Item{ID: "storage-iso", State: "fail", Reason: "probe cleanup: " + err.Error()})
	}
	return redactedItem(Item{ID: "storage-iso", State: "ok"})
}

func CheckLockLease(stateDir string) Item {
	tok, err := lock.Acquire(stateDir, lock.LeaseSpec{PID: os.Getpid(), TTL: 60 * time.Second})
	if err != nil {
		var held *lock.ErrHeld
		if errors.As(err, &held) {
			return redactedItem(Item{ID: "lock-lease", State: "ok", Reason: "mode=attach/queue (lease held by live leader)"})
		}
		return redactedItem(Item{ID: "lock-lease", State: "fail", Reason: err.Error()})
	}
	_ = tok.Release()
	return redactedItem(Item{ID: "lock-lease", State: "ok"})
}

// CheckBuildChain：控制器侧只需 bash/ssh/go 与平台 ISO 工具（构建本身走
// windows-ci 后端；Linux 用 xorriso 或 genisoimage，macOS 用 hdiutil）。
func CheckBuildChain(lookup func(string) (string, error), goos string) Item {
	var missing []string
	need := []string{"bash", "go", "ssh"}
	var isoBins []string
	if goos == "linux" {
		isoBins = []string{"xorriso", "genisoimage"}
	} else {
		need = append(need, "hdiutil")
	}
	for _, bin := range need {
		if _, err := lookup(bin); err != nil {
			missing = append(missing, bin)
		}
	}
	if len(isoBins) > 0 {
		found := false
		for _, bin := range isoBins {
			if _, err := lookup(bin); err == nil {
				found = true
				break
			}
		}
		if !found {
			missing = append(missing, strings.Join(isoBins, " or "))
		}
	}
	if len(missing) > 0 {
		return redactedItem(Item{ID: "build-chain", State: "fail", Reason: "missing: " + strings.Join(missing, ", ")})
	}
	return redactedItem(Item{ID: "build-chain", State: "ok"})
}

// CheckHMACKey：key 缺失时 offline-safe 不得静默通过（scheduler 自愈依赖它）。
// 已存在时走 secrets.LoadOrCreateChecked 的同一套校验（0600、属主、32 字节）——
// 此前只查长度：恢复演练后权限变成 0644 时 preflight 报 ok，直到 run 才退 20（R2-CLI-9）。
func CheckHMACKey(keyFile string, offlineSafe bool) Item {
	if _, err := os.Stat(keyFile); os.IsNotExist(err) {
		if offlineSafe {
			return redactedItem(Item{ID: "hmac-key", State: "fail", Reason: "missing reap-hmac.key; run pve-ci once or re-check without --offline-safe"})
		}
		if _, cerr := secrets.LoadOrCreateChecked(keyFile, filepath.Dir(keyFile)); cerr != nil {
			return redactedItem(Item{ID: "hmac-key", State: "fail", Reason: cerr.Error()})
		}
		return redactedItem(Item{ID: "hmac-key", State: "ok", Reason: "created"})
	}
	if _, lerr := secrets.LoadOrCreateChecked(keyFile, filepath.Dir(keyFile)); lerr != nil {
		return redactedItem(Item{ID: "hmac-key", State: "fail", Reason: lerr.Error()})
	}
	return redactedItem(Item{ID: "hmac-key", State: "ok"})
}

// CheckBackupLock 解析 /nodes/<node>/tasks 的输出：同一个任务对象 type==vzdump 且
// status==running 才算 vzdump 在跑。此前是整串子串匹配：列表里有历史 vzdump（每日任务
// 长期留在最近任务里）+ 任意别的 running 任务就误报，JSON 空格形态变化又会漏报（R2-CLI-4）。
func CheckBackupLock(out []byte) Item {
	var tasks []struct {
		Type   string `json:"type"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out), &tasks); err != nil {
		return Item{ID: "backup-lock", State: "fail", Reason: "cannot parse task list: " + err.Error()}
	}
	for _, tk := range tasks {
		if tk.Type == "vzdump" && tk.Status == "running" {
			return Item{ID: "backup-lock", State: "fail", Reason: "vzdump task running"}
		}
	}
	return Item{ID: "backup-lock", State: "ok"}
}

// probeCleanupTimeout 是探针清理（删掉刚写的探针文件）的独立预算。
const probeCleanupTimeout = 20 * time.Second

// CheckLogMirror：镜像通道真实 put/get 往返（挂载根不符或不可写时显性失败）。
func CheckLogMirror(ctx context.Context, t pvetransport.Transport, cfg *config.Config, offlineSafe bool) Item {
	if offlineSafe {
		return redactedItem(Item{ID: "log-mirror", State: "skipped", Reason: "offline-safe"})
	}
	root := pvetransport.MirrorRoot(cfg)
	probe := fmt.Sprintf("%s/ci-log-probe-%d.jsonl", root, time.Now().Unix())
	payload := []byte("pve-ci mirror probe\n")
	if err := t.LogMirrorPut(ctx, probe, payload); err != nil {
		return redactedItem(Item{ID: "log-mirror", State: "fail", Reason: err.Error()})
	}
	// 清理用独立的短超时上下文：探针预算耗尽或调用方取消后，探针文件仍必须删掉，
	// 否则每次超时都在镜像根留一个 ci-log-probe-*.jsonl（无人回收）。
	cleanup := func() string {
		cctx, ccancel := context.WithTimeout(context.WithoutCancel(ctx), probeCleanupTimeout)
		defer ccancel()
		if out, cerr := t.LogMirrorProbeDelete(cctx, probe); cerr != nil || strings.TrimSpace(string(out)) != "GONE" {
			if cerr != nil {
				return "probe cleanup failed: " + cerr.Error()
			}
			return "probe cleanup unverified"
		}
		return ""
	}
	got, err := t.LogMirrorGet(ctx, probe)
	if err != nil || !strings.Contains(string(got), "mirror probe") {
		warn := cleanup()
		reason := "readback mismatch"
		if warn != "" {
			reason += "; " + warn
		}
		return redactedItem(Item{ID: "log-mirror", State: "fail", Reason: reason})
	}
	warn := cleanup()
	if warn != "" {
		return redactedItem(Item{ID: "log-mirror", State: "ok", Reason: warn})
	}
	return redactedItem(Item{ID: "log-mirror", State: "ok"})
}

// Run 汇总全部检查项；Ready = 无 fail。
func Run(ctx context.Context, t pvetransport.Transport, cfg *config.Config, opts Options) (Result, error) {
	if opts.Lookup == nil {
		opts.Lookup = exec.LookPath
	}
	if opts.Now.IsZero() {
		opts.Now = time.Now()
	}
	var res Result
	add := func(it Item) { res.Items = append(res.Items, redactedItem(it)) }

	// 1/2/宿主时钟：节点状态一次取回
	nodeOK := false
	if out, err := t.PveshGet(ctx, pvetransport.PveshPath{Kind: pvetransport.PNodeStatus}); err != nil {
		add(Item{ID: "ssh", State: "fail", Reason: err.Error()})
		add(Item{ID: "pve-version", State: "skipped", Reason: "no node status"})
		add(Item{ID: "host-clock", State: "skipped", Reason: "no node status"})
	} else {
		var st struct {
			PVEVersion string `json:"pveversion"`
			Time       int64  `json:"time"`
		}
		_ = json.Unmarshal(out, &st)
		add(Item{ID: "ssh", State: "ok"})
		nodeOK = true
		minVer := cfg.MinPVEVersion
		if minVer == "" {
			minVer = "9.3"
		}
		if strings.HasPrefix(st.PVEVersion, "pve-manager/"+minVer+".") {
			add(Item{ID: "pve-version", State: "ok", Reason: st.PVEVersion})
		} else {
			add(Item{ID: "pve-version", State: "fail", Reason: st.PVEVersion})
		}
		if st.Time > 0 {
			skew := opts.Now.Unix() - st.Time
			if skew < 0 {
				skew = -skew
			}
			if skew > 120 {
				add(Item{ID: "host-clock", State: "fail", Reason: fmt.Sprintf("skew %ds > 120s", skew)})
			} else {
				add(Item{ID: "host-clock", State: "ok"})
			}
		} else {
			add(Item{ID: "host-clock", State: "skipped", Reason: "no time in node status"})
		}
	}
	_ = nodeOK

	// 3 template
	if opts.Phase == "bootstrap" {
		add(Item{ID: "template", State: "skipped", Reason: "bootstrap phase"})
	} else {
		tv, err := templateverify.Run(ctx, t, cfg)
		switch {
		case err != nil:
			add(Item{ID: "template", State: "fail", Reason: err.Error()})
		case !tv.OK():
			var failed []string
			for _, c := range tv.Checks {
				if !c.OK {
					failed = append(failed, c.ID)
				}
			}
			add(Item{ID: "template", State: "fail", Reason: "checks failed: " + strings.Join(failed, ",")})
		default:
			add(Item{ID: "template", State: "ok"})
		}
	}

	// 4 storage-vm
	if out, err := t.PveshGet(ctx, pvetransport.PveshPath{Kind: pvetransport.PStorageStatus, Storage: cfg.Storage.Thin}); err != nil {
		add(Item{ID: "storage-vm", State: "fail", Reason: err.Error()})
	} else if strings.Contains(string(out), `"active":1`) || strings.Contains(string(out), `"active": 1`) {
		add(Item{ID: "storage-vm", State: "ok"})
	} else {
		add(Item{ID: "storage-vm", State: "fail", Reason: "storage not active: " + strings.TrimSpace(string(out))})
	}

	// 5 storage-iso
	add(CheckStorageISO(ctx, t, cfg, opts.OfflineSafe, os.TempDir()))

	// 6 thin-water
	add(CheckThinWater(ctx, t, cfg))

	// 7 lock/lease
	add(CheckLockLease(opts.StateDir))

	// 8 vmid-free
	var view *ledger.View
	if l, err := ledger.Open(opts.LedgerFile, nil, clock.System()); err == nil {
		if v, verr := l.View(); verr == nil {
			view = v
		}
	}
	if view == nil {
		view = &ledger.View{VMIDsAllocated: map[int]string{}}
	}
	add(CheckVMIDFree(ctx, t, cfg, view))

	// 9 build-chain
	add(CheckBuildChain(opts.Lookup, runtime.GOOS))

	// 10 repo：ci.json 存在且为合法 JSON（schema 校验在 Task 15 接线 LoadCIJSON）
	if b, err := os.ReadFile(opts.CIJSONPath); err != nil {
		if opts.Phase == "bootstrap" {
			add(Item{ID: "repo", State: "skipped", Reason: "bootstrap phase"})
		} else {
			add(Item{ID: "repo", State: "fail", Reason: err.Error()})
		}
	} else {
		var probe map[string]any
		if err := json.Unmarshal(b, &probe); err != nil {
			add(Item{ID: "repo", State: "fail", Reason: "ci.json unparsable"})
		} else {
			add(Item{ID: "repo", State: "ok"})
		}
	}

	// 11 identity：产物缺席时标注 post-build
	add(Item{ID: "identity", State: "skipped", Reason: "post-build 复核"})

	// 12 hmac-key：run 与 reap 共用的所有权签名 key（缺失时在线创建；offline-safe 下 fail）
	keyFile := opts.KeyFile
	if keyFile == "" {
		keyFile = filepath.Join(paths.StateDir(), "reap-hmac.key")
	}
	add(CheckHMACKey(keyFile, opts.OfflineSafe))

	add(CheckLogMirror(ctx, t, cfg, opts.OfflineSafe))

	// 夹具附加
	add(CheckBackupWindow(cfg, opts.Now))
	if out, err := t.PveshGet(ctx, pvetransport.PveshPath{Kind: pvetransport.PTasksList}); err != nil {
		add(Item{ID: "backup-lock", State: "skipped", Reason: err.Error()})
	} else {
		add(CheckBackupLock(out))
	}

	res.Ready = true
	for _, it := range res.Items {
		if it.State == "fail" {
			res.Ready = false
		}
	}
	return res, nil
}
