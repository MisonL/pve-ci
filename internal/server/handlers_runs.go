// run 生命周期 API：提交（幂等）、读取、事件/日志/归档（出口脱敏）、取消与等待。
package server

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MisonL/pve-ci/internal/archive"
	"github.com/MisonL/pve-ci/internal/auth"
	"github.com/MisonL/pve-ci/internal/schema"
	"github.com/MisonL/pve-ci/internal/store"
	"github.com/MisonL/pve-ci/internal/worker"
)

type submitBody struct {
	Project   string          `json:"project"`
	TarSHA    string          `json:"tarSha"`
	ConfigSHA string          `json:"configSha"`
	Flags     json.RawMessage `json:"flags,omitempty"`
	// Priority 是可选的排队优先级（0-maxRunPriority）。用 RawMessage 而不是 int：
	// int 会把 `"high"`、`1.5` 这类值连同真正的坏 JSON 一起吞进 400 invalid JSON body，
	// 而语义错误应该是 422 + 明确 code（与本文件其余校验同口径）。
	Priority json.RawMessage `json:"priority,omitempty"`
}

// maxRunPriority 与 store 里 eff = priority + 已排队小时数 的封顶一致：超过 10 没有意义，
// 收下只会让提交者以为自己能插到队首。
const maxRunPriority = 10

// parsePriority 解析并校验可选的 priority 字段。
func parsePriority(raw json.RawMessage) (int, string) {
	if len(raw) == 0 {
		return 0, ""
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return 0, "priority must be an integer"
	}
	num, ok := v.(json.Number)
	if !ok {
		return 0, "priority must be an integer"
	}
	i, err := num.Int64()
	if err != nil {
		return 0, "priority must be an integer"
	}
	if i < 0 || i > maxRunPriority {
		return 0, fmt.Sprintf("priority must be 0-%d", maxRunPriority)
	}
	return int(i), ""
}

func (s *Server) submitRun(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	key := r.Header.Get("Idempotency-Key")
	raw, err := io.ReadAll(io.LimitReader(r.Body, (4<<20)+1))
	if err != nil {
		s.writeErr(w, http.StatusBadRequest, "bad_request", "unreadable body")
		return
	}
	if len(raw) > 4<<20 {
		s.writeErr(w, http.StatusRequestEntityTooLarge, "body_too_large", "request body exceeds 4 MiB")
		return
	}
	// 与其余路由同口径拒未知字段（DisallowUnknownFields）：裸 Unmarshal 会把拼错的
	// tarhash 静默丢掉，提交照样 202，跑出来的却是默认值。
	var body submitBody
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		s.writeErr(w, http.StatusBadRequest, "bad_request", "invalid JSON body")
		return
	}
	if key == "" {
		s.writeErr(w, http.StatusUnprocessableEntity, "idempotency_required", "Idempotency-Key header is required")
		return
	}
	// 键长上限与令牌侧同一口径（maxIdempotencyKeyLen）：键会进永久表的唯一索引，
	// 请求哈希对比也按全文算，不限长等于用请求头给库里灌任意大的值。
	if len(key) > maxIdempotencyKeyLen {
		s.writeErr(w, http.StatusUnprocessableEntity, "idempotency_required",
			fmt.Sprintf("Idempotency-Key exceeds %d characters", maxIdempotencyKeyLen))
		return
	}
	if !schema.ValidProjectSlug(body.Project) {
		s.writeErr(w, http.StatusUnprocessableEntity, "bad_project", "invalid project id")
		return
	}
	if body.TarSHA == "" || body.ConfigSHA == "" {
		s.writeErr(w, http.StatusUnprocessableEntity, "bad_request", "tarSha and configSha are required")
		return
	}
	// spec §25.2：摘要是 sha256 的 64 位小写 hex。形状不对就在入口拦掉，
	// 别让它进存储层再回一个「快照找不到」——那会把「字段拼错」说成「没上传」。
	if !schema.ValidHex64(body.TarSHA) || !schema.ValidHex64(body.ConfigSHA) {
		s.writeErr(w, http.StatusUnprocessableEntity, "bad_snapshot_ref",
			"tarSha and configSha must be 64-character lowercase hex sha256")
		return
	}
	priority, perr := parsePriority(body.Priority)
	if perr != "" {
		s.writeErr(w, http.StatusUnprocessableEntity, "bad_priority", perr)
		return
	}
	if !s.can(r.Context(), sub, body.Project, auth.ActionSubmitRun) {
		s.auditDenied(r, sub.ID, "submit_run", body.Project)
		s.writeErr(w, http.StatusForbidden, "forbidden", "submit_run role required")
		return
	}
	// spec §12.2：延长失败现场保留是破坏性操作，要求 project admin 或 org admin。
	// 不设这道门，runner 反复带旗提交就能把失败 VM 钉在 900-999 池上占住并发额度。
	if wantsExtendedRetention(body.Flags) && !s.can(r.Context(), sub, body.Project, auth.ActionExtendRetention) {
		s.deny(w, r, sub.ID, "submit_run", body.Project, "retention flags require project admin")
		return
	}
	if _, gerr := s.cfg.Store.GetProject(r.Context(), body.Project); errors.Is(gerr, store.ErrNotFound) {
		s.writeErr(w, http.StatusNotFound, "unknown_project", "project not found")
		return
	} else if gerr != nil {
		s.internalErr(w, r, "submitRun", gerr)
		return
	}
	if s.cfg.Worker == nil {
		s.writeErr(w, http.StatusServiceUnavailable, "not_ready", "worker unavailable")
		return
	}
	flags := "{}"
	if len(body.Flags) > 0 {
		flags = string(body.Flags)
	}
	run, created, err := s.cfg.Worker.Submit(r.Context(), worker.SubmitParams{
		Project: body.Project, Actor: sub.ID, TarSHA: body.TarSHA, ConfigSHA: body.ConfigSHA,
		FlagsJSON: flags, IdempotencyKey: key, RequestHash: sha256Hex(raw), Priority: priority,
		Auth: &store.ProjectActor{ProjectID: body.Project, ActorID: sub.ID, OrgAdmin: actorGrantsOrgAdmin(sub)},
	})
	switch {
	case errors.Is(err, store.ErrIdempotencyConflict):
		s.writeErr(w, http.StatusConflict, "idempotency_conflict", "same key with a different request body")
		return
	case errors.Is(err, worker.ErrSnapshotForbidden):
		s.deny(w, r, sub.ID, "submit_run", body.TarSHA, "snapshot belongs to another actor")
		return
	case errors.Is(err, worker.ErrTemplateMismatch):
		s.writeErr(w, http.StatusUnprocessableEntity, "config_template_mismatch",
			"ci.json vm.template does not match the configured template")
		return
	case errors.Is(err, worker.ErrBadFlags):
		s.writeErr(w, http.StatusUnprocessableEntity, "bad_flags", "flags must be an object with known boolean keys")
		return
	case errors.Is(err, store.ErrNotFound):
		s.writeErr(w, http.StatusUnprocessableEntity, "unknown_snapshot_or_config", "snapshot or ci config not found")
		return
	case errors.Is(err, store.ErrForbiddenActor):
		s.auditDenied(r, sub.ID, "submit_run", body.Project)
		s.writeErr(w, http.StatusForbidden, "forbidden", "submit_run role required")
		return
	case err != nil:
		// worker/store 的原始错误可能带节点地址或 schema 细节：只进日志，不回显。
		s.internalErrCode(w, r, "submitRun", "submit_failed", err)
		return
	}
	s.audit(r.Context(), sub.ID, "submit_run", run.ID, "ok", map[string]any{"project": run.Project, "idempotent": !created})
	status := http.StatusOK // 200 replay / 202 first
	if created {
		status = http.StatusAccepted
	}
	s.writeJSON(w, status, map[string]any{"runId": run.ID, "state": run.State, "attachedTo": run.AttachedTo})
}

func (s *Server) listRuns(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	project := r.URL.Query().Get("project")
	if project == "" {
		s.writeErr(w, http.StatusBadRequest, "bad_request", "project query required")
		return
	}
	if !s.can(r.Context(), sub, project, auth.ActionReadRun) {
		s.auditDenied(r, sub.ID, "list_runs", project)
		s.writeErr(w, http.StatusForbidden, "forbidden", "read_run role required")
		return
	}
	limit := runsDefaultLimit
	if lstr := r.URL.Query().Get("limit"); lstr != "" {
		n, perr := strconv.Atoi(lstr)
		if perr != nil || n <= 0 || n > runsMaxLimit {
			s.writeErr(w, http.StatusBadRequest, "invalid_args",
				fmt.Sprintf("limit must be between 1 and %d", runsMaxLimit))
			return
		}
		limit = n
	}
	offset := 0
	if ostr := r.URL.Query().Get("offset"); ostr != "" {
		n, oerr := strconv.Atoi(ostr)
		if oerr != nil || n < 0 {
			s.writeErr(w, http.StatusBadRequest, "invalid_args", "offset must be a non-negative integer")
			return
		}
		offset = n
	}
	runs, err := s.cfg.Store.ListRunsPage(r.Context(), project, limit, offset)
	if err != nil {
		s.internalErr(w, r, "listRuns", err)
		return
	}
	out := make([]map[string]any, 0, len(runs))
	for _, run := range runs {
		out = append(out, runSummary(run))
	}
	s.writeJSON(w, http.StatusOK, out)
}

const (
	eventsDefaultLimit = 1000
	eventsMaxLimit     = 5000

	runsDefaultLimit = 50
	runsMaxLimit     = 200

	// maxIdempotencyKeyLen 是 Idempotency-Key 的统一上限（提交 run 与签发令牌同口径）。
	maxIdempotencyKeyLen = 200
)

// timeOrNil 把未发生的时刻输出成 null 而不是零值：排队中的 run 只有 createdAt，
// 输出 0001-01-01T00:00:00Z 会被消费方当成真实时间。
func timeOrNil(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}

func runSummary(run *store.Run) map[string]any {
	var verdict any
	if len(run.VerdictJSON) > 0 {
		// verdict 也是出口：build 错误文本可能带凭据，与 events/logs 一样先脱敏。
		verdict = json.RawMessage(archive.Redact(run.VerdictJSON))
	}
	return map[string]any{
		"runId": run.ID, "project": run.Project, "actor": run.Actor, "state": run.State,
		"cluster": run.Cluster, "attachedTo": run.AttachedTo, "createdAt": run.CreatedAt,
		"startedAt": timeOrNil(run.StartedAt), "finishedAt": timeOrNil(run.FinishedAt), "verdict": verdict,
		// 这两条回答「这条结论是哪份输入跑出来的」：同一项目两条 run 结果不同时，
		// 没有它们就分不清是源码变了还是配置被换过。sha 对 read_run 角色不是秘密
		// （`config list` 已列出 sha），而原文仍然只在 publish_config 下可见。
		"tarSha": run.TarSHA, "configSha": run.ConfigSHA,
		// 提交的优先级要能读回来，否则「我设的到底生效没」只能翻库。
		"priority": run.Priority,
	}
}

func (s *Server) getRun(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	run, ok := s.runOrErr(w, r, sub)
	if !ok {
		return
	}
	out := runSummary(run)
	// 排队中的 run 额外给排位与队列长度：一期是串行 lane，提交者最想知道的就是
	// 「还要等几条」。排位按**整个集群的队列**算——你的等待确实取决于所有人的 run，
	// 只算自己项目会低估；但这里只给数字，不暴露他人 run 的标识或项目。
	// 被挂靠成 follower 的 run 不在候选集里（queuedCandidates 排除 attached_to<>''），
	// 但它等的正是 leader 的那一轮，所以报 leader 的排位与长度；leader 与被删的
	// 历史链不同，它一定同项目（合并键含 project），可见性已由 runOrErr 覆盖。
	// 终态 run 不带这两个字段——给个 0 会被读成「排在第 0 位」。
	// 还有几种同样正常的缺席：该 run 已被 worker 领走但还没落 state（租约未过期不参与
	// 选取）；以及被挂靠的 run 其 leader **已在跑、已终态但结论还没复制回来、或正处 unreachable**（`settleQueuedFollowers` 对 unreachable 是继续等）——这几种 leader
	// 都不在候选集里，排位自然无从给出，别把它读成「队列坏了」。
	// 查询本身失败不能与上述缺席混在一起：那种情况下写 queueStatus=unavailable，
	// 让调用方看得见「读不到」，而不是把缺席读成正常。
	if run.State == "queued" {
		target := run.ID
		if run.AttachedTo != "" {
			leader, lerr := s.cfg.Store.GetRun(r.Context(), run.AttachedTo)
			if lerr != nil {
				s.logf("queue leader %s of run %s: %v", run.AttachedTo, run.ID, lerr)
				// leader 读不到时**不能**静默退化成「合法缺席」：那与 follower/被领走
				// 两种正常语义混在一起，正是本节要消除的误读。
				// 这条分支没有用例：悬挂的 attached_to 在受支持的写路径下造不出来
				// （级联删除会连着 follower 一起走），而它兜住的另一件事——瞬态读错误
				// （busy/IO）——虽可达却没有注入接缝。两者都不编测试，也不把「读不到」
				// 当「没有」。
				out["queueStatus"] = "unavailable"
			} else {
				target = leader.ID
			}
		}
		// 一次读同时拿到排位与长度：分两次查会让 worker 在两次之间领走一条，
		// 于是同一份响应可能出现「排第 4 / 共 2 条」。
		pos, depth, queued, qerr := s.cfg.Store.QueuePosition(r.Context(), run.Cluster, target, s.now())
		if qerr != nil {
			s.logf("queue position for %s: %v", run.ID, qerr)
			out["queueStatus"] = "unavailable"
		} else if queued {
			out["queuePosition"] = pos
			out["queueDepth"] = depth
		}
	}
	s.writeJSON(w, http.StatusOK, out)
}

func (s *Server) getEvents(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	run, ok := s.runOrErr(w, r, sub)
	if !ok {
		return
	}
	// after 游标解析失败此前静默按 0：客户端游标写错会把整段事件重发一遍，
	// 看起来像事件流变长，而不是参数写错。
	after := int64(0)
	if aStr := r.URL.Query().Get("after"); aStr != "" {
		n, perr := strconv.ParseInt(aStr, 10, 64)
		if perr != nil || n < 0 {
			s.writeErr(w, http.StatusBadRequest, "invalid_args", "after must be a non-negative integer")
			return
		}
		after = n
	}
	// 分页上限：event 表按 run 增长，无上限的读会把整段事件流一次读进内存并原样下发。
	// 一次多取一条用来判断是否还有下一页（X-Next-After 给出续读游标）。
	limit := eventsDefaultLimit
	if lstr := r.URL.Query().Get("limit"); lstr != "" {
		n, perr := strconv.Atoi(lstr)
		if perr != nil || n <= 0 || n > eventsMaxLimit {
			s.writeErr(w, http.StatusBadRequest, "invalid_args", "limit must be between 1 and 5000")
			return
		}
		limit = n
	}
	var evs []store.Event
	var err error
	if epStr := r.URL.Query().Get("epoch"); epStr != "" {
		// 新游标 (epoch, seq)：兼容旧客户端（只带 after 时仍是原 seq 语义）。
		epoch, perr := strconv.ParseInt(epStr, 10, 64)
		if perr != nil || epoch < 0 {
			s.writeErr(w, http.StatusBadRequest, "invalid_args", "epoch must be a non-negative integer")
			return
		}
		evs, err = s.cfg.Store.EventsAfterPage(r.Context(), run.ID, epoch, after, limit+1)
	} else {
		evs, err = s.cfg.Store.EventsPage(r.Context(), run.ID, after, limit+1)
	}
	if err != nil {
		s.internalErr(w, r, "getEvents", err)
		return
	}
	if len(evs) > limit {
		evs = evs[:limit]
		w.Header().Set("X-Next-After", strconv.FormatInt(evs[len(evs)-1].Seq, 10))
	}
	out := make([]map[string]any, 0, len(evs))
	for _, ev := range evs {
		out = append(out, map[string]any{
			"epoch": ev.Epoch, "seq": ev.Seq, "type": ev.Type, "at": ev.At, "data": json.RawMessage(archive.Redact(ev.Data)),
		})
	}
	s.writeJSON(w, http.StatusOK, out)
}

func (s *Server) getLogs(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	run, ok := s.runOrErr(w, r, sub)
	if !ok {
		return
	}
	// 没有第二道 read_logs 门：日志授权完全由 runOrErr 的 read_run 决定。角色表里每个有
	// read_run 的角色都有 read_logs（auth/roles.go），所以原来那道判定永远为假 —— 留着会让
	// 人以为日志有独立的权限维度（SRV-P3-9）。
	step := r.PathValue("step")
	if !validStepName(step) {
		s.writeErr(w, http.StatusBadRequest, "bad_request", "invalid step name")
		return
	}
	dir, ok := s.archiveDir(run)
	if !ok {
		s.writeErr(w, http.StatusGone, "no_archive", "archive unavailable")
		return
	}
	// 与 CLI logs 同口径：只有经 checksums 校验的文件才发出去。
	// 流式读取（先算摘要比对清单，再流式脱敏输出）：单份日志最大可达 500MiB，
	// 整份读进内存会把并发请求打成 OOM。
	f, err := archive.OpenSealed(dir, "steps/"+step+".log")
	if err != nil {
		switch {
		case errors.Is(err, fs.ErrNotExist):
			s.writeErr(w, http.StatusNotFound, "not_found", "log not found")
		case errors.Is(err, archive.ErrIntegrity):
			s.writeErr(w, http.StatusConflict, "integrity_broken", "archive integrity check failed")
		default:
			s.internalErr(w, r, "getLogs", err)
		}
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if err := archive.StreamRedact(w, f); err != nil {
		// 响应头已发出，只能记日志；连接中断是客户端侧原因，不代表服务故障。
		s.logf("getLogs %s: stream: %v", step, err)
	}
}

func validStepName(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			continue
		}
		return false
	}
	return !strings.Contains(s, "..")
}

// getArtifact 返回归档 tar 流；X-Archive-SHA256 是脱敏后 tar 流的摘要（与 SECURITY.md 同口径），
// 不是原始证据的摘要——原文只在服务端，出口一律先脱敏。
func (s *Server) getArtifact(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	run, ok := s.runOrErr(w, r, sub)
	if !ok {
		return
	}
	if r.PathValue("n") != "1" {
		s.writeErr(w, http.StatusNotFound, "not_found", "artifact index out of range")
		return
	}
	dir, ok := s.archiveDir(run)
	if !ok {
		s.writeErr(w, http.StatusGone, "no_archive", "archive unavailable")
		return
	}
	// 校验与打包必须在同一把读锁里（archive.VerifyThen）：分两次取锁时 GC 可以在中间
	// 挪走归档或删掉非 steps 文件，客户端会拿到 500 或一份静默缺件的 tar。
	tmp, err := os.CreateTemp("", "pveci-artifact-*.tar")
	if err != nil {
		s.internalErr(w, r, "getArtifact", err)
		return
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	var sha string
	if err := archive.VerifyThen(dir, func() error {
		var perr error
		sha, perr = writeArchiveTar(dir, tmp)
		return perr
	}); err != nil {
		if errors.Is(err, archive.ErrIntegrity) {
			s.writeErr(w, http.StatusConflict, "integrity_broken", "archive integrity check failed")
		} else {
			s.internalErr(w, r, "getArtifact", err)
		}
		return
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		s.internalErr(w, r, "getArtifact", err)
		return
	}
	w.Header().Set("Content-Type", tarContentType)
	w.Header().Set("X-Archive-SHA256", sha)
	_, _ = io.Copy(w, tmp)
}

// writeArchiveTar 打包目录（内容脱敏）并返回 tar 摘要。
func writeArchiveTar(dir string, dst io.Writer) (string, error) {
	var files []string
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, rerr := filepath.Rel(dir, p)
		if rerr != nil {
			return rerr
		}
		files = append(files, rel)
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(files)
	hw := newHashWriter(dst)
	tw := tar.NewWriter(hw)
	// 小文件内存脱敏；大文件流式脱敏到临时文件再打包（tar 头需要长度）。
	// 单份证据最大 500MiB，整份读进内存会让并发下载把服务打成 OOM。
	memoryCap := artifactMemoryCap
	for _, rel := range files {
		p := filepath.Join(dir, rel)
		fi, serr := os.Stat(p)
		if serr != nil {
			return "", serr
		}
		if fi.Size() <= memoryCap {
			b, rerr := os.ReadFile(p)
			if rerr != nil {
				return "", rerr
			}
			if rel != "attestation.json" {
				b = archive.Redact(b)
			}
			if werr := tw.WriteHeader(&tar.Header{Name: rel, Mode: 0o600, Size: int64(len(b))}); werr != nil {
				return "", werr
			}
			if _, werr := tw.Write(b); werr != nil {
				return "", werr
			}
			continue
		}
		if err := writeLargeEntry(tw, p, rel); err != nil {
			return "", err
		}
	}
	if err := tw.Close(); err != nil {
		return "", err
	}
	return hw.Sum(), nil
}

// writeLargeEntry 把大文件流式脱敏到临时文件后写进 tar（长度未知时先落到磁盘，
// 不整份读进内存）。attestation.json 不脱敏，原样流式拷贝。
func writeLargeEntry(tw *tar.Writer, p, rel string) error {
	src, err := os.Open(p)
	if err != nil {
		return err
	}
	defer src.Close()
	tmp, err := os.CreateTemp("", "pveci-redact-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if rel == "attestation.json" {
		_, err = io.Copy(tmp, src)
	} else {
		err = archive.StreamRedact(tmp, src)
	}
	if err != nil {
		return err
	}
	fi, err := tmp.Stat()
	if err != nil {
		return err
	}
	if err := tw.WriteHeader(&tar.Header{Name: rel, Mode: 0o600, Size: fi.Size()}); err != nil {
		return err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return err
	}
	_, err = io.Copy(tw, tmp)
	return err
}

// artifactMemoryCap 是打包时单文件走内存脱敏的上限；超过则流式落到临时文件。
// 变量而非常量：测试可以调小以覆盖大文件路径。
var artifactMemoryCap int64 = 4 << 20

func (s *Server) cancelRun(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	run, ok := s.runOrErr(w, r, sub)
	if !ok {
		return
	}
	own := run.Actor == sub.ID && s.can(r.Context(), sub, run.Project, auth.ActionCancelOwn)
	other := s.can(r.Context(), sub, run.Project, auth.ActionCancelOther)
	if !own && !other {
		s.deny(w, r, sub.ID, "cancel_run", run.ID, "cancel not allowed")
		return
	}
	if run.State == "done" {
		// v3 §11.3：取消是幂等请求，终态后再取消返回 200 并说明是 no-op。
		// 409 会让 CLI 退 30（看着像失败），调用方于是重试本来就已经结束的事。
		s.writeJSON(w, http.StatusOK, map[string]any{"runId": run.ID, "state": run.State, "noop": true})
		return
	}
	if err := s.cfg.Store.RequestCancel(r.Context(), run.ID); err != nil {
		s.internalErr(w, r, "cancelRun", err)
		return
	}
	s.audit(r.Context(), sub.ID, "cancel_run", run.ID, "ok", nil)
	s.writeJSON(w, http.StatusOK, map[string]any{"runId": run.ID, "cancelRequested": true})
}

func (s *Server) waitRun(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	run, ok := s.runOrErr(w, r, sub)
	if !ok {
		return
	}
	timeout := waitDefault
	if v := r.URL.Query().Get("timeout"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			s.writeErr(w, http.StatusBadRequest, "invalid_args", "timeout must be a positive integer (seconds)")
			return
		}
		timeout = time.Duration(n) * time.Second
	}
	if timeout > waitMax {
		timeout = waitMax
	}
	deadline := s.now().Add(timeout)
	for {
		cur, err := s.cfg.Store.GetRun(r.Context(), run.ID)
		if errors.Is(err, store.ErrNotFound) {
			s.writeErr(w, http.StatusNotFound, "not_found", "run not found")
			return
		}
		if err != nil {
			s.internalErr(w, r, "waitRun", err)
			return
		}
		if cur.State == "done" {
			s.writeJSON(w, http.StatusOK, runSummary(cur))
			return
		}
		if s.now().After(deadline) {
			s.writeErr(w, http.StatusRequestTimeout, "wait_timeout", "run still in progress")
			return
		}
		select {
		case <-r.Context().Done():
			return
		// 500ms 轮询：100ms 时每个等待中的客户端每秒打 10 次 DB，几十个 agent
		// 同时 wait 就把 SQLite 读侧打成热点。
		case <-time.After(500 * time.Millisecond):
		}
	}
}

type hashWriter struct {
	w io.Writer
	h hash.Hash
}

func newHashWriter(w io.Writer) *hashWriter { return &hashWriter{w: w, h: sha256.New()} }

func (h *hashWriter) Write(p []byte) (int, error) {
	h.h.Write(p)
	return h.w.Write(p)
}

func (h *hashWriter) Sum() string {
	sum := h.h.Sum(nil)
	return hex.EncodeToString(sum)
}

func (s *Server) listClusters(w http.ResponseWriter, r *http.Request) {
	sub := subject(r.Context())
	if sub == nil {
		s.writeErr(w, http.StatusUnauthorized, "unauthenticated", "login required")
		return
	}
	// 集群清单是全局基础设施元数据（节点地址），只对组织管理员开放。
	// 注意与 capacity 不同：容量视图对项目角色可见（只保留其有权项目的分配行），
	// 所以 runner 凭据的自检用 capacity，不是 clusters。
	if !s.isOrgAdmin(sub) {
		s.deny(w, r, sub.ID, "list_clusters", "clusters", "org admin required")
		return
	}
	clusters, err := s.cfg.Store.ListClusters(r.Context())
	if err != nil {
		s.internalErr(w, r, "listClusters", err)
		return
	}
	s.writeJSON(w, http.StatusOK, clusters)
}

// wantsExtendedRetention 只看两个延长保留的旗标是否被置真。flags 本身是否合法
// 由 worker 的 canonicalFlagsJSON 负责（未知键与坏 JSON 在那里退 422 bad_flags），
// 所以这里解析失败按「没有旗标」处理：那种提交根本建不出 run，不构成绕过。
func wantsExtendedRetention(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var f struct {
		KeepOnFailure bool `json:"keepOnFailure"`
		NoDestroy     bool `json:"noDestroy"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		return false
	}
	return f.KeepOnFailure || f.NoDestroy
}
