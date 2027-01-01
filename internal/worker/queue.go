// Submit 的服务端入口：身份/归属校验、服务端 pre_key、幂等与请求合并。
package worker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/MisonL/pve-ci/internal/auth"
	"github.com/MisonL/pve-ci/internal/pipeline"
	"github.com/MisonL/pve-ci/internal/runner"
	"github.com/MisonL/pve-ci/internal/schema"
	"github.com/MisonL/pve-ci/internal/store"
	"github.com/MisonL/pve-ci/internal/version"
)

// ErrBadFlags：flags 不是合法对象或含未知键。属于客户端输入错误（服务端映射 4xx）。
var ErrBadFlags = errors.New("worker: invalid flags")

// ErrTemplateMismatch：ci.json 的 vm.template 与控制面配置的模板不一致。
// 传输层按配置模板校验 clone 源（不一致返回 ErrTokenInvalid），这类配置注定在
// clone 期失败——提交期就拒掉，别等占了一次 vmid 才失败。
var ErrTemplateMismatch = errors.New("worker: ci.json vm.template does not match the configured template")

type SubmitParams struct {
	Project        string
	Actor          string
	TarSHA         string
	ConfigSHA      string
	FlagsJSON      string
	IdempotencyKey string
	RequestHash    string
	Priority       int
	// Auth 非空时 store 在同一事务里复核提交者仍是项目 runner+（HTTP 提交路径给）。
	Auth *store.ProjectActor
}

// Submit 入队一次 run；返回 (run, created)。
// pre_key 在服务端算（快照内容 + 配置字节 + guest 资产 + 模板逻辑选择），一期 buildEnv 不参与；
// 不读宿主实况（不调 QmConfig）——宿主不可达/降级期间提交仍必须能入队。
func (w *Worker) Submit(ctx context.Context, p SubmitParams) (*store.Run, bool, error) {
	if !schema.ValidProjectSlug(p.Project) {
		return nil, false, fmt.Errorf("worker: bad project %q", p.Project)
	}
	if p.Actor == "" || p.IdempotencyKey == "" || p.RequestHash == "" {
		return nil, false, errors.New("worker: actor/idempotency/request hash required")
	}
	flagsJSON, err := canonicalFlagsJSON(p.FlagsJSON)
	if err != nil {
		return nil, false, err
	}
	var run *store.Run
	var created bool
	var preKey string
	err = w.withSnapshotLock(func() error {
		var serr error
		run, created, preKey, serr = w.createRunFor(ctx, p, flagsJSON)
		return serr
	})
	if err != nil {
		return nil, created, err
	}
	if created && coalesceWanted(flagsJSON) {
		run, err = w.attachToLeader(ctx, p.Project, preKey, flagsJSON, run.ID, p.Priority)
		if err != nil {
			return nil, true, err
		}
	}
	return run, created, nil
}

// withSnapshotLock 把「读快照登记行 → 建 run」与上传/回收的提交段串行化：
// 不串行时 GC 可能在这两步之间删掉无引用且过期的快照，新 run 于是指向不存在的
// tar，要等到 prepareSource 才以 infra_failed 收场。
func (w *Worker) withSnapshotLock(fn func() error) error {
	if w.d.Source == nil {
		return fn()
	}
	return w.d.Source.WithCommitLock(fn)
}

// createRunFor 校验快照/配置并建 run；调用方负责快照提交锁。
func (w *Worker) createRunFor(ctx context.Context, p SubmitParams, flagsJSON string) (*store.Run, bool, string, error) {
	snap, err := w.d.Store.GetSnapshot(ctx, p.Project, p.TarSHA)
	if err != nil {
		// spec §25.1：跨项目引用快照直接 403（不是「找不到」）——同一 tarSHA 在别的项目
		// 有登记行时，返回归属拒绝，别让引用别人源码的尝试以 422 unknown 收场。
		if errors.Is(err, store.ErrNotFound) {
			n, nErr := w.d.Store.SnapshotRefs(ctx, p.TarSHA)
			if nErr != nil {
				return nil, false, "", nErr // 查不动归属就报错，别降级成 422「找不到」
			}
			if n > 0 {
				return nil, false, "", ErrSnapshotForbidden
			}
		}
		return nil, false, "", err
	}
	if snap.Actor != p.Actor && !w.canUseSnapshot(ctx, p.Actor, p.Project) {
		return nil, false, "", ErrSnapshotForbidden
	}
	cfgRow, err := w.d.Store.GetCIConfig(ctx, p.Project, p.ConfigSHA)
	if err != nil {
		return nil, false, "", err
	}
	if w.d.Cfg != nil && w.d.Cfg.VMID.Template > 0 {
		var probe struct {
			VM struct {
				Template int `json:"template"`
			} `json:"vm"`
		}
		if err := json.Unmarshal(cfgRow.Raw, &probe); err == nil && probe.VM.Template != 0 &&
			probe.VM.Template != w.d.Cfg.VMID.Template {
			return nil, false, "", fmt.Errorf("%w: ci.json vm.template=%d, configured template=%d",
				ErrTemplateMismatch, probe.VM.Template, w.d.Cfg.VMID.Template)
		}
	}
	preKey, err := w.preKey(p.Project, snap.ContentSHA, cfgRow.Raw)
	if err != nil {
		return nil, false, "", err
	}
	now := w.d.Now()
	// run id 语法只允许 [a-z0-9]+ 的项目段；项目 slug 里的连字符在这里去掉，
	// 并截到 8 个字符（与 CLI 的 slugFromProject 同口径）——合法项目名最长 64 字符，
	// 不截的话 "ci-"+runID 超出 VM 名预算（pvetransport.ValidVMName），clone 被自己拒绝。
	slug := runIDSlug(p.Project)
	// 4 字节随机后缀（32 bit；原 2 字节 16 bit 在同秒撞号概率不可忽略）：
	// run id 是 ISO 名、work 目录、远端 runDir 的命名空间，撞号会删到别人的产物。
	newID := func() string {
		return fmt.Sprintf("%s-%s-%s", now.UTC().Format("20060102T150405"), slug, w.d.RandHex(4))
	}
	deadline := time.Time{}
	if w.cfg.QueueDeadline > 0 {
		deadline = now.Add(w.cfg.QueueDeadline)
	}
	var run *store.Run
	var created bool
	for attempt := 0; attempt < 5; attempt++ {
		run, created, err = w.d.Store.CreateRun(ctx, store.CreateRunParams{
			ID: newID(), Project: p.Project, Actor: p.Actor, Cluster: w.cfg.Cluster,
			PreKey: preKey, TarSHA: p.TarSHA, ContentSHA: snap.ContentSHA, ConfigSHA: p.ConfigSHA,
			FlagsJSON: flagsJSON, IdempotencyKey: p.IdempotencyKey, RequestHash: p.RequestHash,
			Priority: p.Priority, Deadline: deadline, Auth: p.Auth,
		})
		if !errors.Is(err, store.ErrDuplicateRun) {
			break
		}
	}
	return run, created, preKey, err
}

// preKey 只含模板的逻辑选择（spec §13.1），不读宿主：解析后的模板摘要由 runner 在
// envFingerprint/fullKey 里绑定。
func (w *Worker) preKey(project, contentSHA string, cfgRaw []byte) (string, error) {
	guestSHA, err := runner.GuestAssetsSHA()
	if err != nil {
		return "", err
	}
	in := pipeline.IdentityInputs{
		Project:          project,
		WorktreeSnapshot: contentSHA,
		CIJSONRaw:        cfgRaw,
		CLIVersion:       version.Version,
		GuestScriptsSHA:  guestSHA,
		TemplateSelect:   pipeline.TemplateSelect(w.d.Cfg.VMID.Template),
		MachineType:      "q35",
	}
	pre, _, _ := pipeline.Compute(in)
	return pre, nil
}

// canUseSnapshot 判定提交者能否使用该项目的快照（上传者本人另有直通）。
// 快照按项目共享：同项目的 runner 及以上成员都能用，不限上传者本人。
func (w *Worker) canUseSnapshot(ctx context.Context, actor, project string) bool {
	if actor == "" {
		return false
	}
	if w.isOrgAdmin(ctx, actor) {
		return true
	}
	role, err := w.d.Store.ProjectRole(ctx, actor, project)
	if err != nil {
		return false
	}
	return auth.RoleRank(role) >= auth.RoleRank("runner")
}

func (w *Worker) isOrgAdmin(ctx context.Context, actor string) bool {
	u, err := w.d.Store.GetUserByID(ctx, actor)
	return err == nil && u.OrgRole == "admin"
}

// runIDSlug 把项目名折成 run id 的项目段：去连字符、小写、截 8 字符（空则 proj）。
func runIDSlug(project string) string {
	s := strings.ReplaceAll(strings.ToLower(project), "-", "")
	if len(s) > 8 {
		s = s[:8]
	}
	if s == "" {
		s = "proj"
	}
	return s
}

// randHex 是 run id 随机后缀的默认随机源；测试通过 Deps.RandHex 注入撞号场景。
func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		// 随机源失败时退化为时间戳低 4 位，仍满足 run id 语法（不与并发冲突保证，仅兜底）。
		return fmt.Sprintf("%04x", time.Now().UnixNano()&0xffff)
	}
	return hex.EncodeToString(b)
}

// canonicalFlagsJSON 归一化提交的 flags：语义等价（缺省值、字段序、空白）落到同一个
// 字符串。flags_json 同时是合并键（ActiveRunByKey 精确匹配），不归一化时
// `{}`、`{"force":false}`、`{"coalesce":true}` 互不相等，本应合并的重复提交不会合并。
// 未知键与坏 JSON 拒绝：拼错的旗标静默当成没传，等于让用户以为旗标生效了。
func canonicalFlagsJSON(raw string) (string, error) {
	var in struct {
		Coalesce      *bool `json:"coalesce"`
		Force         bool  `json:"force"`
		KeepOnFailure bool  `json:"keepOnFailure"`
		NoDestroy     bool  `json:"noDestroy"`
	}
	if raw != "" {
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil {
			return "", fmt.Errorf("%w: %v", ErrBadFlags, err)
		}
		if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
			return "", fmt.Errorf("%w: trailing data", ErrBadFlags)
		}
	}
	out := struct {
		Coalesce      bool `json:"coalesce"`
		Force         bool `json:"force"`
		KeepOnFailure bool `json:"keepOnFailure"`
		NoDestroy     bool `json:"noDestroy"`
	}{Coalesce: in.Coalesce == nil || *in.Coalesce, Force: in.Force, KeepOnFailure: in.KeepOnFailure, NoDestroy: in.NoDestroy}
	b, err := json.Marshal(out)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrBadFlags, err)
	}
	return string(b), nil
}
