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
	"strings"
	"time"

	"github.com/MisonL/pve-ci/internal/client"
	"github.com/MisonL/pve-ci/internal/paths"
	"github.com/MisonL/pve-ci/internal/version"
)

// watch 是给 systemd timer（和人）跑的巡检：把「服务端是否健康」和「今晚的备份到底成没成」
// 收敛成一次带退出码的检查，异常时按 PVE_CI_ALERT_CMD 投递一条 JSON。
// 一期部署里除了单元自身的 OnFailure 没有任何告警生产者，degraded 与备份缺失都是静默故障。

const (
	watchDefaultMaxAge = 26 * time.Hour
	watchDefaultRepeat = 6 * time.Hour
	watchProbeTimeout  = 20 * time.Second
)

type watchFinding struct {
	Code   string `json:"code"`
	Level  string `json:"level"`
	Detail string `json:"detail"`
}

type watchServer struct {
	Status   string `json:"status"`
	Degraded bool   `json:"degraded"`
	// DegradedReason 是服务端算好的降级原因（已脱敏）。巡检 finding 带上它，
	// 没配告警通道时 journal 里那一行就还能看出坏在哪。
	DegradedReason string `json:"degradedReason,omitempty"`
	Version        string `json:"version,omitempty"`
	Contract       string `json:"contract,omitempty"`
}

// watchState 记录上一次的结果，用于告警去重：同一故障每 5 分钟跑一次，
// 不能每次投递一遍；但恢复后必须翻回 ok，否则下一次故障会被静音。
type watchState struct {
	LastStatus  string    `json:"lastStatus"`
	LastAlertAt time.Time `json:"lastAlertAt,omitempty"`
}

func defaultWatchStatePath() string {
	return filepath.Join(paths.StateDir(), "watch.state")
}

func runWatch(args []string) int {
	fs := flag.NewFlagSet("watch", flag.ExitOnError)
	server, pat, cacert := remoteFlags(fs)
	backups := fs.String("backups", "/var/backups/pve-ci", "备份集目录（backup.sh 的 --dest）")
	maxAge := fs.Duration("max-age", watchDefaultMaxAge, "最新备份集允许的最大年龄；0 表示不检查备份")
	repeat := fs.Duration("repeat", watchDefaultRepeat, "同一故障的重复投递间隔；0 表示每次都投")
	statePath := fs.String("state", defaultWatchStatePath(), "去重状态文件（0600）")
	requireChannel := fs.Bool("require-channel", false, "没配 PVE_CI_ALERT_CMD 时判故障（部署验收用）")
	queueMaxWait := fs.Duration("queue-max-wait", 0, "队首排队超过此时长判故障（0 表示不检查队列；需要凭据读 /v1/capacity）")
	fs.Parse(args)
	if rejectPositional(fs) {
		return 30
	}
	if *maxAge < 0 {
		eprintln("watch: --max-age 不能为负")
		return 30
	}
	if *repeat < 0 {
		eprintln("watch: --repeat 不能为负（0 表示每次都投递）")
		return 30
	}
	if *queueMaxWait < 0 {
		eprintln("watch: --queue-max-wait 不能为负（0 表示不检查队列）")
		return 30
	}

	var srv watchServer
	var backupAge int64 = -1
	// 空数组而不是 null：消费方（journalctl + jq、告警脚本）按长度判断，null 会让
	// `jq '.findings | length'` 直接报错，看起来像巡检本身失败。
	findings := []watchFinding{}

	// 单元里 watch 以 pve-ci 系统用户跑，没有登录会话，而 /readyz 本来就不需要凭据。
	// 两个地址来源都为空时要点名 PVE_CI_SERVER：沿用 newClient 的提示会让人去给定时任务
	// 建一个交互登录会话，既做不到也不该做。
	if *server == "" && os.Getenv("PVE_CI_SERVER") == "" {
		findings = append(findings, watchFinding{"server_unreachable", "fail",
			"no server URL: set PVE_CI_SERVER (units: /etc/pve-ci/watch.env) or pass --server <url>; /readyz needs no credentials"})
	} else if meta, err := probeServer(server, cacert, pat); err != nil {
		findings = append(findings, err.finding())
	} else {
		srv = meta
		if meta.Degraded {
			detail := "server reports degraded=true（宿主对账或后端未收敛）"
			if meta.DegradedReason != "" {
				detail += "：" + truncateForLog(meta.DegradedReason, 200)
			}
			findings = append(findings, watchFinding{"degraded", "fail", detail})
		}
		if meta.Contract != "" && meta.Contract != version.ContractVersion {
			// 只 warn：升级期工作站用新 CLI 打旧 server（或反之）是正常状态，
			// 但它必须显式可见，别以 4xx 或解析失败的形式出现。
			findings = append(findings, watchFinding{"contract_mismatch", "warn",
				fmt.Sprintf("server contract %s (version %s) != CLI contract %s",
					meta.Contract, meta.Version, version.ContractVersion)})
		}
	}

	if *maxAge > 0 {
		age, err := newestBackupAge(*backups, time.Now())
		switch {
		case errors.Is(err, errNoBackupSet):
			findings = append(findings, watchFinding{"backup_missing", "fail",
				fmt.Sprintf("%s 下没有 sets/<时间戳> 备份集", *backups)})
		case err != nil:
			findings = append(findings, watchFinding{"backup_check_failed", "fail", err.Error()})
		default:
			backupAge = int64(age.Seconds())
			if age > *maxAge {
				findings = append(findings, watchFinding{"backup_stale", "fail",
					fmt.Sprintf("最新备份集年龄 %s，超过 %s", age.Truncate(time.Second), *maxAge)})
			}
		}
	}

	// 队列检查：一期是串行 lane，排队超时会静默结算成 queue_refused——服务 ready、
	// 备份也新，但没有 run 真的跑起来（2026-12-26/27 就是这个形态）。/v1/capacity 要鉴权，
	// 没凭据时**跳过并显式写进输出**：不把「没检查」冒充成「队列健康」。
	queueChecked := false
	if *queueMaxWait > 0 {
		qFindings, qChecked := checkQueueBacklog(server, cacert, pat, *queueMaxWait)
		findings = append(findings, qFindings...)
		queueChecked = qChecked
	}

	// 缺投递通道默认**不**算 findings：那会破坏「findings 为空即健康」这个读法，也会让
	// 去重逻辑把「没通道」当成一次故障反复投递。但部署时必须能把它变成硬失败——否则
	// 巡检装好了、通道没配，真出事那天什么都出不了这台机器，而日志里一路是 ok:true。
	if *requireChannel && strings.TrimSpace(os.Getenv("PVE_CI_ALERT_CMD")) == "" {
		findings = append(findings, watchFinding{"alert_channel_missing", "fail",
			"未配 PVE_CI_ALERT_CMD：告警只进本单元 journal 与 OnFailure，出不了这台机器（见 deploy/lxc/watch.env.example）"})
	}

	fails := 0
	failCodes := make([]string, 0, len(findings))
	for _, f := range findings {
		if f.Level == "fail" {
			failCodes = append(failCodes, f.Code)
			fails++
		}
	}

	out := map[string]any{
		"checkedAt": time.Now().UTC().Format(time.RFC3339),
		"ok":        fails == 0,
		"findings":  findings,
		"alerted":   false,
	}
	if srv.Status != "" {
		out["server"] = srv
	}
	if *queueMaxWait > 0 {
		out["queueChecked"] = queueChecked
	}
	if backupAge >= 0 {
		out["backupAgeSeconds"] = backupAge
	}
	if fails > 0 {
		out["summary"] = "pve-ci watch: " + strings.Join(failCodes, ", ")
	}

	state := loadWatchState(*statePath)
	status := "ok"
	if fails > 0 {
		status = "bad"
	}
	due := false
	if fails > 0 {
		switch {
		case state.LastStatus != "bad":
			due = true
		case *repeat <= 0:
			due = true
		case time.Since(state.LastAlertAt) >= *repeat:
			due = true
		}
	}
	if fails > 0 {
		eprintf("watch: %d 项故障：%s\n", fails, strings.Join(failCodes, ", "))
	}
	channel := strings.TrimSpace(os.Getenv("PVE_CI_ALERT_CMD"))
	if channel == "" {
		out["channel"] = "none"
	} else {
		out["channel"] = "cmd"
	}
	if due && channel == "" {
		// 没有通道就不能自称已投递：运维按 alerted 判断通道是否真的把消息送出去了。
		// 状态里的 lastAlertAt 也不更新，等通道配上后第一次巡检就会补投。
		out["alertNote"] = "未配置 PVE_CI_ALERT_CMD：故障只进本单元 journal 与 OnFailure 告警"
	} else if due {
		payload, jerr := json.Marshal(out)
		if jerr != nil {
			eprintln("watch: 序列化告警载荷:", jerr)
		} else if aerr := deliverAlert(payload); aerr != nil {
			out["alertError"] = aerr.Error()
			eprintln("watch: 告警投递失败:", aerr)
		} else {
			out["alerted"] = true
			state.LastAlertAt = time.Now()
		}
	}
	state.LastStatus = status
	saveWatchState(*statePath, state)

	pretty, jerr := json.MarshalIndent(out, "", "  ")
	if jerr != nil {
		eprintln("watch: 输出序列化失败:", jerr)
		return 50
	}
	fmt.Println(string(pretty))
	if fails > 0 {
		return 20
	}
	return 0
}

// probeServer 读 /readyz：它不需要凭据，所以 watch 单元里不放任何 secret。
func probeServer(server, cacert, pat *string) (watchServer, *watchProblem) {
	c, _, err := newClient(server, cacert, pat)
	if err != nil {
		return watchServer{}, &watchProblem{"server_unreachable", err.Error()}
	}
	ctx, cancel := context.WithTimeout(context.Background(), watchProbeTimeout)
	defer cancel()
	b, err := c.ServerInfo(ctx)
	if err != nil {
		var ce *client.Error
		if errors.As(err, &ce) && ce.Status == 503 {
			return watchServer{}, &watchProblem{"not_ready", detailOf(ce, err)}
		}
		return watchServer{}, &watchProblem{"server_unreachable", detailOf(nil, err)}
	}
	var body struct {
		Status         string `json:"status"`
		Degraded       bool   `json:"degraded"`
		DegradedReason string `json:"degradedReason"`
		Version        string `json:"version"`
		Contract       string `json:"contract"`
	}
	if jerr := json.Unmarshal(b, &body); jerr != nil {
		return watchServer{}, &watchProblem{"bad_readyz_body", truncateForLog(string(b), 200)}
	}
	if body.Status == "" {
		body.Status = "unknown"
	}
	return watchServer{Status: body.Status, Degraded: body.Degraded, DegradedReason: body.DegradedReason,
		Version: body.Version, Contract: body.Contract}, nil
}

type watchProblem struct {
	code   string
	detail string
}

func (p *watchProblem) finding() watchFinding {
	return watchFinding{Code: p.code, Level: "fail", Detail: p.detail}
}

var errNoBackupSet = errors.New("no backup set")

// newestBackupAge 返回 sets/ 下最新一份备份集的年龄。mtime 取目录本身：
// backup.sh 每晚生成一个新目录，目录时间就是这次备份的完成时间。
func newestBackupAge(dir string, now time.Time) (time.Duration, error) {
	sets := filepath.Join(dir, "sets")
	ents, err := os.ReadDir(sets)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, errNoBackupSet
		}
		return 0, fmt.Errorf("read %s: %w", sets, err)
	}
	var newest time.Time
	found := false
	for _, e := range ents {
		info, serr := e.Info()
		if serr != nil {
			continue
		}
		if !e.IsDir() {
			continue
		}
		if m := info.ModTime(); !found || m.After(newest) {
			newest, found = m, true
		}
	}
	if !found {
		return 0, errNoBackupSet
	}
	if newest.After(now) {
		return 0, nil
	}
	return now.Sub(newest), nil
}

func loadWatchState(path string) watchState {
	b, err := os.ReadFile(path)
	if err != nil {
		return watchState{}
	}
	var st watchState
	if json.Unmarshal(b, &st) != nil {
		return watchState{}
	}
	return st
}

func saveWatchState(path string, st watchState) {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		eprintln("watch: 状态序列化失败:", err)
		return
	}
	if mkdirErr := os.MkdirAll(filepath.Dir(path), 0o700); mkdirErr != nil {
		eprintln("watch: 状态目录:", mkdirErr)
		return
	}
	if werr := os.WriteFile(path, append(b, '\n'), 0o600); werr != nil {
		eprintln("watch: 写状态文件:", werr)
	}
}

// deliverAlert 把载荷从 stdin 交给 PVE_CI_ALERT_CMD。命令按空白切分成 argv 直接 exec，
// 不经 shell——所以路径与参数里不能有空格，也不要指望 shell 展开。
func deliverAlert(payload []byte) error {
	raw := strings.TrimSpace(os.Getenv("PVE_CI_ALERT_CMD"))
	if raw == "" {
		// 调用方已经判过通道；这里兜住误用：静默成功等于「投了但没人收到」。
		return errors.New("PVE_CI_ALERT_CMD is not set")
	}
	argv := strings.Fields(raw)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin = strings.NewReader(string(payload))
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %w (%s)", argv[0], err, truncateForLog(string(out), 200))
	}
	return nil
}

func detailOf(ce *client.Error, err error) string {
	if ce != nil && ce.Message != "" {
		return truncateForLog(ce.Message, 200)
	}
	return truncateForLog(err.Error(), 200)
}

func truncateForLog(s string, max int) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

// queueBacklogFinding 从 /v1/capacity 的响应里找出等得最久的队首，超过阈值就报故障。
// detail 给出集群、队列长度与队首已排时长；**不打印他人 run 的 id**——服务端只在调用方
// 有权读该项目时才回 headRunId/headProject，而这里连 headRunId 都不进 detail，
// 只在队首项目可读时附上项目名（早先这句写成「只看数字」，与实际输出不符，评审指出）。
func queueBacklogFinding(capacity []byte, maxWait time.Duration) (watchFinding, bool) {
	var doc struct {
		Queue json.RawMessage `json:"queue"`
	}
	if err := json.Unmarshal(capacity, &doc); err != nil {
		return watchFinding{"queue_check_failed", "fail", "解析 capacity 响应失败: " + err.Error()}, true
	}
	// 没有 queue 键 ≠ 队列是空的：那是服务端还不认识这个字段（旧构建）。把它读成健康
	// 正好违背本节立的「不把没检查冒充成健康」。
	if len(doc.Queue) == 0 || string(doc.Queue) == "null" {
		return watchFinding{"queue_check_failed", "fail",
			"capacity 响应里没有 queue 段——服务端版本可能过旧（队列可见性随本版本发布）"}, true
	}
	var queues map[string]struct {
		Depth                int    `json:"depth"`
		HeadRunID            string `json:"headRunId"`
		HeadProject          string `json:"headProject"`
		HeadQueuedForSeconds int64  `json:"headQueuedForSeconds"`
	}
	if err := json.Unmarshal(doc.Queue, &queues); err != nil {
		return watchFinding{"queue_check_failed", "fail", "解析 capacity.queue 失败: " + err.Error()}, true
	}
	worstCluster, worstWait := "", time.Duration(-1)
	for cluster, q := range queues {
		if w := time.Duration(q.HeadQueuedForSeconds) * time.Second; w > worstWait {
			worstCluster, worstWait = cluster, w
		}
	}
	if worstWait < 0 || worstWait <= maxWait {
		return watchFinding{}, false
	}
	q := queues[worstCluster]
	return watchFinding{"queue_backlog", "fail", fmt.Sprintf(
		"集群 %s 队首已排队 %s（阈值 %s），队列长度 %d%s",
		worstCluster, worstWait.Truncate(time.Second), maxWait, q.Depth,
		func() string {
			if q.HeadProject != "" {
				return "，队首属于项目 " + q.HeadProject
			}
			return ""
		}())}, true
}

// checkQueueBacklog 读 /v1/capacity 的队列段并给出 finding。
// 凭据来源与其余远程动词一致：--token / PVE_CI_TOKEN / 已登录会话文件任一即可
// （只看前两者会把「先 login 再跑 watch」这种常规部署误判成没凭据）。
// 返回 (findings, checked)：checked=false 表示根本没做成这次检查（无凭据、连不上、
// 或响应里没有可用的队列数据），调用方必须把它如实写进输出，不能读成健康。
func checkQueueBacklog(server, cacert, pat *string, maxWait time.Duration) ([]watchFinding, bool) {
	if *pat == "" && os.Getenv("PVE_CI_TOKEN") == "" {
		if _, err := os.Stat(sessionPath()); err != nil {
			eprintln("watch: --queue-max-wait 已设但没有任何凭据（--token / PVE_CI_TOKEN / 登录会话），队列检查跳过：/v1/capacity 需要鉴权")
			return nil, false
		}
	}
	c, _, err := newClient(server, cacert, pat)
	if err != nil {
		return []watchFinding{{"queue_check_failed", "fail", err.Error()}}, false
	}
	raw, err := c.Capacity(context.Background())
	if err != nil {
		return []watchFinding{{"queue_check_failed", "fail", err.Error()}}, false
	}
	f, hit := queueBacklogFinding(raw, maxWait)
	if !hit {
		return nil, true
	}
	if f.Code == "queue_check_failed" {
		return []watchFinding{f}, false // 有响应但没有可用队列数据（服务端版本过旧）
	}
	return []watchFinding{f}, true
}
