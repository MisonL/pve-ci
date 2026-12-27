package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/MisonL/pve-ci/internal/archive"
	"github.com/MisonL/pve-ci/internal/cliexit"
	"github.com/MisonL/pve-ci/internal/clock"
	"github.com/MisonL/pve-ci/internal/config"
	"github.com/MisonL/pve-ci/internal/ledger"
	"github.com/MisonL/pve-ci/internal/lock"
	"github.com/MisonL/pve-ci/internal/paths"
	"github.com/MisonL/pve-ci/internal/pipeline"
	"github.com/MisonL/pve-ci/internal/preflight"
	"github.com/MisonL/pve-ci/internal/pvetransport"
	"github.com/MisonL/pve-ci/internal/secrets"
	"github.com/MisonL/pve-ci/internal/templateverify"
	"github.com/MisonL/pve-ci/internal/version"
)

func main() {
	var serr error
	os.Args, serr = stripStateDirFlag(os.Args)
	if serr != nil {
		eprintln("pve-ci:", serr)
		os.Exit(cliexit.SchemaInvalid)
	}
	showVersion := flag.Bool("version", false, "print CLI version and skill contract version")
	flag.Usage = func() {
		eprintf("usage: pve-ci [--version] <command> [flags]\ncommands: run [submit|wait|logs|events|artifacts|cancel|list|get] | status | logs | reap [--server <url>|--local] | vm destroy | preflight | precheck-wrapper | template verify | spare status|provision | supervisor tick|install|uninstall | audit [--server <url>] | skill install|where|check | server [migrate] | login | logout [--offline] | whoami | info | watch | alert-send | passwd | user add|list|disable|enable|password | project create|list|delete|member | cluster add | clusters | capacity | config publish|list | snapshot upload | token create|revoke|list\n")
	}
	flag.Parse()

	args := flag.Args()
	switch {
	case *showVersion:
		fmt.Println(version.DisplayLine(version.Commit()))
	case len(args) >= 2 && args[0] == "template" && args[1] == "verify":
		os.Exit(runTemplateVerify(args[2:]))
	case len(args) >= 1 && args[0] == "skill":
		os.Exit(runSkill(args[1:]))
	case len(args) >= 1 && args[0] == "supervisor":
		os.Exit(runSupervisor(args[1:]))
	case len(args) >= 2 && args[0] == "spare" && args[1] == "status":
		os.Exit(runSpareStatus(args[2:]))
	case len(args) >= 2 && args[0] == "spare" && args[1] == "provision":
		os.Exit(runSpareProvision(args[2:]))
	case len(args) >= 1 && args[0] == "audit":
		os.Exit(runAudit(args[1:]))
	case len(args) >= 1 && args[0] == "logs":
		os.Exit(runLogs(args[1:]))
	case len(args) >= 1 && args[0] == "status":
		os.Exit(runStatus(args[1:]))
	case len(args) >= 2 && args[0] == "run" && remoteRunVerb(args[1]):
		os.Exit(runRemoteRun(args[1:]))
	case len(args) >= 1 && args[0] == "run":
		os.Exit(runMain(args[1:]))
	case len(args) >= 1 && args[0] == "server":
		os.Exit(runServer(args[1:]))
	case len(args) >= 1 && args[0] == "login":
		os.Exit(runLogin(args[1:]))
	case len(args) >= 1 && args[0] == "whoami":
		os.Exit(runWhoami(args[1:]))
	case len(args) >= 1 && args[0] == "info":
		os.Exit(runServerInfo(args[1:]))
	case len(args) >= 1 && args[0] == "watch":
		os.Exit(runWatch(args[1:]))
	case len(args) >= 1 && args[0] == "alert-send":
		os.Exit(runAlertSend(args[1:]))
	case len(args) >= 1 && args[0] == "passwd":
		os.Exit(runPasswd(args[1:]))
	case len(args) >= 1 && args[0] == "logout":
		os.Exit(runLogout(args[1:]))
	case len(args) >= 1 && args[0] == "clusters":
		os.Exit(runClusters(args[1:]))
	case len(args) >= 1 && args[0] == "capacity":
		os.Exit(runCapacity(args[1:]))
	case len(args) >= 1 && args[0] == "user":
		os.Exit(runUser(args[1:]))
	case len(args) >= 1 && args[0] == "project":
		os.Exit(runProject(args[1:]))
	case len(args) >= 1 && args[0] == "cluster":
		os.Exit(runCluster(args[1:]))
	case len(args) >= 2 && args[0] == "config" && args[1] == "publish":
		os.Exit(runConfigPublish(args[2:]))
	case len(args) >= 2 && args[0] == "config" && args[1] == "list":
		os.Exit(runConfigList(args[2:]))
	case len(args) >= 2 && args[0] == "snapshot" && args[1] == "upload":
		os.Exit(runSnapshotUpload(args[2:]))
	case len(args) >= 1 && args[0] == "token":
		os.Exit(runToken(args[1:]))
	case len(args) >= 1 && args[0] == "precheck-wrapper":
		os.Exit(runPrecheckWrapper(args[1:]))
	case len(args) >= 1 && args[0] == "preflight":
		os.Exit(runPreflight(args[1:]))
	case len(args) >= 1 && args[0] == "reap":
		os.Exit(runReap(args[1:]))
	case len(args) >= 3 && args[0] == "vm" && args[1] == "destroy":
		os.Exit(runVMDestroy(args[2:]))
	default:
		flag.Usage()
		os.Exit(30)
	}
}

// stripStateDirFlag 在解析命令前收口 --state-dir：优先于 PVE_CI_STATE_DIR，并从参数里移除。
// 各子命令的 FlagSet 不注册它——此前只预扫、不摘除，命令里带 --state-dir 会被 flag 当成
// 未知旗标退 2。返回新的参数切片（含 argv[0]）。
func stripStateDirFlag(args []string) ([]string, error) {
	out := make([]string, 0, len(args))
	looksLikeFlag := func(s string) bool { return len(s) > 1 && s[0] == '-' }
	for i := 0; i < len(args); i++ {
		a := args[i]
		// Go 的 flag 包把 -x 与 --x 当同一个旗标；这里也要认单横线，否则
		// `-state-dir /tmp/x` 会被子命令当成未知旗标退 2。
		for _, name := range []string{"--state-dir", "-state-dir"} {
			if a == name {
				if i+1 >= len(args) || looksLikeFlag(args[i+1]) {
					return nil, fmt.Errorf("state-dir: %s requires a directory path", name)
				}
				_ = os.Setenv("PVE_CI_STATE_DIR", args[i+1])
				i++
				a = ""
				break
			}
			if v, ok := strings.CutPrefix(a, name+"="); ok {
				if v == "" {
					return nil, fmt.Errorf("state-dir: %s= requires a directory path", name)
				}
				_ = os.Setenv("PVE_CI_STATE_DIR", v)
				a = ""
				break
			}
		}
		if a != "" {
			out = append(out, a)
		}
	}
	return out, nil
}

func loadConfig(displayPath string) (*config.Config, error) {
	return config.Load(displayPath)
}

func runStatus(args []string) int {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "output JSON")
	reconcile := fs.Bool("reconcile", false, "reconcile ledger with PVE reality (takes the writer lock)")
	runIDFilter := fs.String("run-id", "", "only this run")
	cfgPath := fs.String("config", filepath.Join(paths.ConfigDir(), "default.json"), "config path")
	_ = fs.Parse(args)
	if rejectPositional(fs) {
		return 30
	}
	if refuseV1VerbInServerMode("status", "`pve-ci run list --project <p>` 或 `pve-ci run get --run-id <id>`") {
		return 30
	}

	var epoch ledger.EpochSource
	var tok *lock.Token
	var deferredReconcile *pipeline.Report
	var err error
	if *reconcile {
		cfg, err := loadConfig(*cfgPath)
		if err != nil {
			eprintf("status: %v\n", err)
			return cliexit.SchemaInvalid
		}
		tok, err = lock.Acquire(paths.StateDir(), lock.LeaseSpec{PID: os.Getpid(), TTL: 90 * time.Second})
		if err != nil {
			var held *lock.ErrHeld
			if errors.As(err, &held) {
				eprintf("status: %v (mode=attach/queue)\n", err)
				return 22
			}
			eprintf("status: %v\n", err)
			return 20
		}
		defer tok.Release()
		epoch = tok
		l, err := ledger.Open(paths.LedgerPath(), epoch, clock.System())
		if err != nil {
			eprintf("status: %v\n", err)
			return 20
		}
		key, kerr := loadHMACKey()
		if kerr != nil {
			eprintf("status: hmac key: %v\n", kerr)
			return 20
		}
		rep, err := pipeline.Reconcile(context.Background(), pvetransport.New(cfg), l, clock.System(), cfg, key)
		if err != nil {
			eprintf("status: reconcile: %v\n", err)
			return 20
		}
		if *jsonOut {
			// 与下面的 runs 合并成单帧 JSON（此前分两段输出，--json 的消费者只能解析到第一段）。
			deferredReconcile = &rep
		} else {
			fmt.Printf("reconcile: adopted=%v lost=%v abandoned=%v freed=%v residues=%v waiting=%v\n",
				rep.Adopted, rep.Lost, rep.Abandoned, rep.Freed, rep.Residues, rep.WaitingForTask)
		}
	}
	l, err := ledger.Open(paths.LedgerPath(), epoch, clock.System())
	if err != nil {
		eprintf("status: %v\n", err)
		return 20
	}
	v, err := l.View()
	if err != nil {
		eprintf("status: %v\n", err)
		return 20
	}
	type runOut struct {
		RunID       string     `json:"runId"`
		Status      string     `json:"status"`
		Terminal    bool       `json:"terminal"`
		RetainUntil *time.Time `json:"retainUntil,omitempty"`
	}
	runs := []runOut{}
	for id, rs := range v.Runs {
		if *runIDFilter != "" && id != *runIDFilter {
			continue
		}
		runs = append(runs, runOut{RunID: id, Status: rs.Status, Terminal: rs.Terminal, RetainUntil: rs.RetainUntil})
	}
	sort.Slice(runs, func(i, j int) bool { return runs[i].RunID < runs[j].RunID })
	if *jsonOut {
		_ = json.NewEncoder(os.Stdout).Encode(statusJSONFrame(deferredReconcile, runs))
	} else {
		for _, r := range runs {
			fmt.Printf("%s  %-12s terminal=%v\n", r.RunID, r.Status, r.Terminal)
		}
	}
	return 0
}

// statusJSONFrame 把 reconcile 与 runs 合成单帧 JSON（--json 的消费者只读一帧，
// 此前 --reconcile 先打一段 reconcile、再打一段 runs，第二段会被静默丢掉）。
func statusJSONFrame(rep *pipeline.Report, runs any) map[string]any {
	out := map[string]any{"runs": runs}
	if rep != nil {
		out["reconcile"] = rep
	}
	return out
}

// serverModeDetected 报告当前状态目录是否属于 v3 server 部署：ci.db 与 logs/server.log
// 同时存在。一枚 ci.db 不足为凭——v1 状态目录里也可能留着以前跑过 server 的残留；
// server 一定会在自己的状态目录写 logs/server.log。
func serverModeDetected() bool {
	db, err := os.Stat(filepath.Join(paths.StateDir(), "ci.db"))
	if err != nil || !db.Mode().IsRegular() {
		return false
	}
	logFile, lerr := os.Stat(filepath.Join(paths.StateDir(), "logs", "server.log"))
	return lerr == nil && logFile.Mode().IsRegular()
}

// clientSessionPresent 报告这台机器是否接入过 server：存过会话（client.json 里有 server）、
// 或环境里设了 PVE_CI_SERVER（agent 侧最常见的配法），都说明事实来源在 server，本机 state
// 目录里那份 ledger 只是 v1 的历史残留。
func clientSessionPresent() bool {
	if strings.TrimSpace(os.Getenv("PVE_CI_SERVER")) != "" {
		return true
	}
	s, err := loadSessionChecked()
	if err != nil {
		// 会话文件损坏不能当成「没登录过」：那样最坏的输入反倒回到已退休的旧路径。
		eprintf("client: 会话文件不可读（%v）；按 server 部署处理，v1 动词已停用\n", err)
		return true
	}
	return strings.TrimSpace(s.Server) != ""
}

// serverDeploymentDetected 判定「这台机器的 run 事实来源是 server」。两个信号任一成立即可：
// 本机就是 server 宿主（state 目录里有 ci.db + server 日志），或这台机器接入过某个 server
// （存过会话 / 设了 PVE_CI_SERVER）。只看前者会让工作站上的 v1 动词读出陈旧账本还退 0——
// agent 会把 12 天前的 v1 run 列表当成生产现状。
func serverDeploymentDetected() bool { return serverModeDetected() || clientSessionPresent() }

// printServerModeLedgerHint 给「在 server 模式下仍能跑、但读的是本地/宿主状态」的诊断
// 动词（preflight、template verify、spare status）提示：这里的结论不代表 server 的队列。
// 本地留着旧 ledger 更要提示——那份账本比空账本更容易被人当成现状。
func printServerModeLedgerHint(command string) {
	if !serverDeploymentDetected() {
		return
	}
	eprintf("%s: 当前是 v3 server 模式，本命令看的是本机/宿主直连状态，不代表 server 的队列与账本；"+
		"run 视图请用 `pve-ci run list`/`run get` 或登录后看 Web UI（`/`）\n", command)
}

// refuseV1VerbInServerMode 让已退休的 v1 动词在 server 部署下失败关闭：它们读的是本地
// ledger，而 server 模式的事实来源在 SQLite（继续跑只会给出「空账本」或陈旧账本的假结论）；
// 销毁类动词还会绕过 server 的归属视图直接动 PVE。返回 true 表示已拒绝，调用方直接返回退出码。
// 判定用 serverDeploymentDetected()（本机是宿主 **或** 这台机器接入过 server），只看宿主
// 标记会把工作站漏掉——那里同样有 ledger，且它读到的是退役前的旧 run。
func refuseV1VerbInServerMode(command, replacement string) bool {
	if !serverDeploymentDetected() {
		return false
	}
	eprintf("%s: v3 server 模式下不可用（本地 ledger 已退休）；请改用 %s\n"+
		"（确在 v1 单机模式：先 `pve-ci logout` 清掉保存的会话——server 连不上或会话文件损坏时用 `pve-ci logout --offline`，它只清本地凭据、不吊销服务端会话——或 unset PVE_CI_SERVER）\n", command, replacement)
	return true
}

func runTemplateVerify(args []string) int {
	fs := flag.NewFlagSet("template verify", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "output JSON")
	cfgPath := fs.String("config", filepath.Join(paths.ConfigDir(), "default.json"), "config path")
	_ = fs.Parse(args)
	if rejectPositional(fs) {
		return 30
	}
	printServerModeLedgerHint("template verify")

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		eprintf("template verify: %v\n", err)
		return cliexit.SchemaInvalid
	}
	tr := pvetransport.New(cfg)
	res, err := templateverify.Run(context.Background(), tr, cfg)
	if err != nil {
		eprintf("template verify: %v\n", err)
		return 40
	}
	// Detail 会带出 PVE 侧原文（节点地址、版本行等）：出口前与别处同口径脱敏。
	for i := range res.Checks {
		res.Checks[i].Detail = string(archive.Redact([]byte(res.Checks[i].Detail)))
	}
	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(res)
	} else {
		for _, c := range res.Checks {
			state := "ok"
			if !c.OK {
				state = "FAIL"
			}
			fmt.Printf("%-14s %-4s %s\n", c.ID, state, c.Detail)
		}
	}
	if !res.OK() {
		return 40
	}
	return 0
}

// runReap 实现 reaper 命令：默认预览（Plan 输出）；--execute --yes 才执行。
func runReap(args []string) int {
	fs := flag.NewFlagSet("reap", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "output JSON")
	execute := fs.Bool("execute", false, "execute destructive actions")
	yes := fs.Bool("yes", false, "confirm execution")
	dryRunFlag := fs.Bool("dry-run", false, "explicit preview (default behavior; accepted for skill/scheduler compatibility)")
	cfgPath := fs.String("config", filepath.Join(paths.ConfigDir(), "default.json"), "config path")
	server, pat, cacert := remoteFlags(fs)
	local := fs.Bool("local", false, "强制走已退休的 v1 本地路径（直连 PVE + 本地 ledger）")
	_ = fs.Parse(args)
	if rejectPositional(fs) {
		return 30
	}
	// 回收目标必须显式选择：本地保存过某个 server 的会话不该让 `reap` 突然改打远程，
	// 反之在 server 部署的机器上按已退休的本地 ledger 销毁会误删正在跑的 CI 机。
	if *local && *server != "" {
		eprintln("reap: --local 与 --server 互斥（前者走 v1 本地路径，后者走 server）")
		return 30
	}
	if *server != "" {
		return runReapRemote(*server, *cacert, *pat, *execute, *yes, *dryRunFlag)
	}
	if !*local && serverDeploymentDetected() {
		eprintln("reap: 当前是 v3 server 模式，本地 ledger 已退休。请用 `pve-ci reap --server <url>`；" +
			"确认要走 v1 本地路径才加 --local")
		return 30
	}

	// 破坏性路径先过角色门禁，且必须在读配置/连 PVE 之前（拒绝路径不产生任何外部副作用）。
	if *execute && *yes && !*dryRunFlag {
		gate := reapExecutionGate{Interactive: reapInteractive(), Role: os.Getenv(reapSchedulerRoleEnv)}
		if gerr := gate.check(); gerr != nil {
			eprintf("reap: %v\n", gerr)
			return cliexit.Infra
		}
	}

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		eprintf("reap: %v\n", err)
		return cliexit.SchemaInvalid
	}
	key, err := secrets.LoadOrCreateChecked(filepath.Join(paths.StateDir(), "reap-hmac.key"), paths.StateDir())
	if err != nil {
		eprintf("reap: key: %v\n", err)
		return 20
	}
	tr := pvetransport.New(cfg)
	rows, err := tr.QmList(context.Background())
	if err != nil {
		eprintf("reap: qm list: %v\n", err)
		return 20
	}
	var vms []pipeline.VMInfo
	for _, r := range rows {
		if r.VMID < 900 || r.VMID > 999 {
			continue
		}
		cfgOut, err := tr.QmConfig(context.Background(), r.VMID)
		if err != nil {
			eprintf("reap: read config vm %d: %v\n", r.VMID, err)
			vms = append(vms, pipeline.VMInfo{VMID: r.VMID, Name: r.Name, Status: r.Status})
			continue
		}
		desc := ""
		for _, line := range strings.Split(string(cfgOut), "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "description:") {
				desc = strings.TrimSpace(strings.TrimPrefix(line, "description:"))
			}
		}
		vms = append(vms, pipeline.VMInfo{VMID: r.VMID, Name: r.Name, Description: desc, Status: r.Status})
	}

	dryRun := !(*execute && *yes) || *dryRunFlag
	var l *ledger.Ledger
	var tok *lock.Token
	if dryRun {
		l, err = ledger.Open(paths.LedgerPath(), nil, clock.System())
	} else {
		tok, err = lock.Acquire(paths.StateDir(), lock.LeaseSpec{PID: os.Getpid(), TTL: 90 * time.Second})
		if err != nil {
			var held *lock.ErrHeld
			if errors.As(err, &held) {
				eprintf("reap: %v (mode=attach/queue)\n", err)
				return 22
			}
			eprintf("reap: %v\n", err)
			return 20
		}
		defer tok.Release()
		l, err = ledger.Open(paths.LedgerPath(), tok, clock.System())
	}
	if err != nil {
		eprintf("reap: ledger: %v\n", err)
		return 20
	}
	view, err := l.View()
	if err != nil {
		eprintf("reap: view: %v\n", err)
		return 20
	}
	plan := pipeline.ReapPlan(pipeline.ReapInput{
		VMs: vms, View: view, Now: time.Now().UTC(), Key: key,
		SpareMaxAge: time.Duration(cfg.Reuse.SpareMaxAgeHours) * time.Hour,
	})
	rep, err := pipeline.ReapExecute(context.Background(), tr, l, plan, dryRun, key, cfg)
	if err != nil {
		eprintf("reap: execute: %v\n", err)
		return 20
	}
	after := reapAfterExecute(dryRun, paths.StateDir(), cfg, time.Now,
		func() ([]string, error) { return pipeline.ReapOrphanISOs(context.Background(), tr, l, cfg.Storage.ISO) },
		localProductsGC)
	if *jsonOut {
		_ = json.NewEncoder(os.Stdout).Encode(reapJSON(dryRun, plan, rep, after))
	} else {
		for _, a := range plan {
			fmt.Printf("vm %d  %-7s %s\n", a.VMID, a.Class, a.Reason)
		}
		fmt.Printf("dryRun=%v destroyed=%v waiting=%v errors=%v isosDeleted=%v prunedProducts=%v\n",
			dryRun, rep.Destroyed, rep.Waiting, rep.Errors, after.ISOs, after.Products)
	}
	return reapExitCode(dryRun, rep, after)
}

// reapAftermath 汇总 ReapExecute 之后的清理结果（孤儿 ISO、本地产物 GC）与其错误。
type reapAftermath struct {
	ISOs       []string
	Products   []string
	ISOErr     error
	ProductErr error
}

// reapAfterExecute 在 ReapExecute 之后做资源清理。dry-run 一律跳过（预览不得删任何东西）；
// 两步的错误都保留在返回值里交给 reapExitCode，绝不静默吞掉。
// now 是时钟（不是时间点）：产物 GC 的窗口必须按 GC 真正执行的那一刻算，而不是按
// 调用方进入本函数的那一刻——孤儿 ISO 扫描可能耗时数秒到数分钟。
func reapAfterExecute(dryRun bool, stateDir string, cfg *config.Config, now func() time.Time,
	orphanISOs func() ([]string, error), gcProducts func(string, *config.Config, time.Time) ([]string, error)) reapAftermath {
	var a reapAftermath
	if dryRun {
		return a
	}
	a.ISOs, a.ISOErr = orphanISOs()
	if a.ISOErr != nil {
		eprintf("reap: orphan iso scan: %v\n", a.ISOErr)
	}
	// 常驻 server 由持 cache 实例的 gcLoop 独占产物 GC；本地 CLI 模式没有 server，
	// 调用方已持 stateDir 排他锁，可安全重开 cache.jsonl 回收未被引用且过窗的产物。
	a.Products, a.ProductErr = gcProducts(stateDir, cfg, now())
	if a.ProductErr != nil {
		eprintf("reap: products gc: %v\n", a.ProductErr)
	}
	return a
}

// reapExitCode：执行模式下 destroy 错误、ISO 扫描错误、产物 GC 错误都要非零退出。
func reapExitCode(dryRun bool, rep pipeline.ExecReport, a reapAftermath) int {
	if !dryRun && (len(rep.Errors) > 0 || a.ISOErr != nil || a.ProductErr != nil) {
		return 20
	}
	return 0
}

// reapJSON 是 --json 的载荷：清理结果必须出现在输出里，供日志留档与人工核对
// （deploy/scheduler/reap.sh 把整段 JSON 写进 reap.log，不做字段解析）。
func reapJSON(dryRun bool, plan []pipeline.Action, rep pipeline.ExecReport, a reapAftermath) map[string]any {
	return map[string]any{
		"dryRun":         dryRun,
		"plan":           plan,
		"exec":           rep,
		"isosDeleted":    a.ISOs,
		"prunedProducts": a.Products,
	}
}

// runVMDestroy 是逃生舱：唯一常态使用 exit 4 的命令（未确认即预览）。
func runVMDestroy(args []string) int {
	fs := flag.NewFlagSet("vm destroy", flag.ExitOnError)
	vmid := fs.Int("vmid", 0, "VMID (900-999)")
	execute := fs.Bool("execute", false, "execute destroy")
	yes := fs.Bool("yes", false, "confirm destroy")
	cfgPath := fs.String("config", filepath.Join(paths.ConfigDir(), "default.json"), "config path")
	_ = fs.Parse(args)
	if rejectPositional(fs) {
		return 30
	}
	if refuseV1VerbInServerMode("vm destroy", "`pve-ci reap --server <url>`（server 按归属与租约回收）") {
		return 30
	}
	if *vmid == 0 {
		// 没给 --vmid 时打 usage：只说 "vmid 0 outside 900-999" 让人不知道缺哪个旗标。
		fs.Usage()
		return 30
	}
	if *vmid < 900 || *vmid > 999 {
		eprintf("vm destroy: vmid %d outside 900-999\n", *vmid)
		return 30
	}
	if !(*execute && *yes) {
		fmt.Printf("preview: would destroy vm %d (pass --execute --yes to confirm)\n", *vmid)
		return 4
	}
	// 逃生舱也是破坏性销毁：与 reap --execute 同一道角色门禁（交互会话一律拒绝、非交互须
	// 显式 PVE_CI_SCHEDULER_ROLE=scheduler），且在读配置/连 PVE 之前。
	gate := reapExecutionGate{Interactive: reapInteractive(), Role: os.Getenv(reapSchedulerRoleEnv)}
	if gerr := gate.check(); gerr != nil {
		eprintf("vm destroy: %v\n", gerr)
		return cliexit.Infra
	}
	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		eprintf("vm destroy: %v\n", err)
		return cliexit.SchemaInvalid
	}
	tok, err := lock.Acquire(paths.StateDir(), lock.LeaseSpec{PID: os.Getpid(), TTL: 90 * time.Second})
	if err != nil {
		eprintf("vm destroy: %v\n", err)
		return 22
	}
	defer tok.Release()
	tr := pvetransport.New(cfg)
	// 逃生舱同样按销毁证明纪律：config 消失 + 卷无残留才记账并报告 destroyed。
	if derr := destroyWithProof(context.Background(), tr, cfg.Storage.Thin, *vmid); derr != nil {
		eprintf("vm destroy: %v\n", derr)
		return 20
	}
	l, lerr := ledger.Open(paths.LedgerPath(), tok, clock.System())
	if lerr != nil {
		eprintf("vm destroy: ledger open: %v\n", lerr)
		return 20
	}
	defer func() { _ = l.Close() }()
	if aerr := recordEscapeHatchDestroy(l, *vmid); aerr != nil {
		eprintf("vm destroy: ledger: %v\n", aerr)
		return 20
	}
	fmt.Printf("destroyed vm %d\n", *vmid)
	return 0
}

// destroyWithProof 执行逃生舱销毁并证明落地：destroy 成功、config 明确消失、
// 所有相关存储上无该 VM 的卷残留（卷清单取自销毁前 config；读不到时按 vmid 命名兜底）。
// 未证实返回错误，调用方不得记 destroyed。
func destroyWithProof(ctx context.Context, t pvetransport.Transport, thin string, vmid int) error {
	var volids []string
	if cfgOut, cerr := t.QmConfig(ctx, vmid); cerr == nil {
		volids = pipeline.VolidsFromConfig(cfgOut)
	}
	if _, derr := t.QmDestroy(ctx, pvetransport.QmDestroyParams{VMID: vmid}); derr != nil {
		return derr
	}
	if _, cerr := t.QmConfig(ctx, vmid); cerr == nil {
		return errors.New("destroy unverified: VM still present")
	} else if !pipeline.ConfigGone(cerr) {
		return fmt.Errorf("destroy unverified: %w", cerr)
	}
	if perr := pipeline.ResidueProof(ctx, t, thin, vmid, volids); perr != nil {
		return fmt.Errorf("destroy unverified: %w", perr)
	}
	return nil
}

// eventAppender 是记账最小接口（*ledger.Ledger 满足；测试可注入失败）。
type eventAppender interface {
	Append(ledger.Event) error
	CurrentEpoch() uint64
}

// recordEscapeHatchDestroy 只在销毁已证明后记账；任何写入失败都返回给调用方（不吞）。
func recordEscapeHatchDestroy(l eventAppender, vmid int) error {
	if err := l.Append(ledger.Event{Type: ledger.TypeReapEvent, OwnerEpoch: l.CurrentEpoch(),
		Data: map[string]any{"vmid": vmid, "reason": "escape-hatch"}}); err != nil {
		return fmt.Errorf("reap event: %w", err)
	}
	if err := l.Append(ledger.Event{Type: ledger.TypeDestroyed, OwnerEpoch: l.CurrentEpoch(),
		Data: map[string]any{"vmid": vmid}}); err != nil {
		return fmt.Errorf("destroyed event: %w", err)
	}
	return nil
}

func runPreflight(args []string) int {
	fs := flag.NewFlagSet("preflight", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "output JSON")
	phase := fs.String("phase", "pre-run", "bootstrap|pre-build|pre-run")
	offlineSafe := fs.Bool("offline-safe", false, "skip write probes (for scheduler precheck)")
	ciFile := fs.String("ci-file", "ci.json", "project ci.json path")
	cfgPath := fs.String("config", filepath.Join(paths.ConfigDir(), "default.json"), "config path")
	_ = fs.Parse(args)
	if rejectPositional(fs) {
		return 30
	}
	printServerModeLedgerHint("preflight")
	switch *phase {
	case "bootstrap", "pre-build", "pre-run":
	default:
		// 取值闭集：未知 phase 会落到默认分支，检查项按错误的阶段跑，结论不可信。
		eprintf("preflight: unknown --phase %q (want bootstrap|pre-build|pre-run)\n", *phase)
		return 30
	}

	// preflight 首步：把 key 装回 ssh-agent（存在时才调，失败不阻塞——随后 ssh 项会给出真相）
	if p, err := exec.LookPath("pve-ci-keyrefresh"); err == nil {
		_ = exec.Command(p).Run()
	}
	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		eprintf("preflight: %v\n", err)
		return cliexit.SchemaInvalid
	}
	opts := preflight.Options{
		Phase: *phase, OfflineSafe: *offlineSafe, Now: time.Now(),
		StateDir: paths.StateDir(), LedgerFile: paths.LedgerPath(), CIJSONPath: *ciFile,
	}
	res, err := preflight.Run(context.Background(), pvetransport.New(cfg), cfg, opts)
	if err != nil {
		eprintf("preflight: %v\n", err)
		return 40
	}
	if *jsonOut {
		_ = json.NewEncoder(os.Stdout).Encode(res)
	} else {
		for _, it := range res.Items {
			fmt.Printf("%-14s %-8s %s\n", it.ID, it.State, it.Reason)
		}
	}
	if !res.Ready {
		return 40
	}
	return 0
}
