// Submit 的服务端入口：身份/归属校验、服务端 pre_key、幂等与请求合并。
package worker

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/MisonL/pve-ci/internal/auth"
	"github.com/MisonL/pve-ci/internal/pipeline"
	"github.com/MisonL/pve-ci/internal/runner"
	"github.com/MisonL/pve-ci/internal/schema"
	"github.com/MisonL/pve-ci/internal/store"
	"github.com/MisonL/pve-ci/internal/version"
)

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
// pre_key 在服务端算（快照内容 + 配置字节 + guest 资产 + 模板摘要），一期 buildEnv 不参与。
func (w *Worker) Submit(ctx context.Context, p SubmitParams) (*store.Run, bool, error) {
	if !schema.ValidProjectSlug(p.Project) {
		return nil, false, fmt.Errorf("worker: bad project %q", p.Project)
	}
	if p.Actor == "" || p.IdempotencyKey == "" || p.RequestHash == "" {
		return nil, false, errors.New("worker: actor/idempotency/request hash required")
	}
	snap, err := w.d.Store.GetSnapshot(ctx, p.Project, p.TarSHA)
	if err != nil {
		return nil, false, err
	}
	if snap.Actor != p.Actor && !w.canUseSnapshot(ctx, p.Actor, p.Project) {
		return nil, false, ErrSnapshotForbidden
	}
	cfgRow, err := w.d.Store.GetCIConfig(ctx, p.Project, p.ConfigSHA)
	if err != nil {
		return nil, false, err
	}
	preKey, err := w.preKey(ctx, p.Project, snap.ContentSHA, cfgRow.Raw)
	if err != nil {
		return nil, false, err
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
			FlagsJSON: p.FlagsJSON, IdempotencyKey: p.IdempotencyKey, RequestHash: p.RequestHash,
			Priority: p.Priority, Deadline: deadline, Auth: p.Auth,
		})
		if !errors.Is(err, store.ErrDuplicateRun) {
			break
		}
	}
	if err != nil {
		return nil, false, err
	}
	if created && coalesceWanted(p.FlagsJSON) {
		run, err = w.attachToLeader(ctx, p.Project, preKey, p.FlagsJSON, run.ID)
		if err != nil {
			return nil, true, err
		}
	}
	return run, created, nil
}

func (w *Worker) preKey(ctx context.Context, project, contentSHA string, cfgRaw []byte) (string, error) {
	guestSHA, err := runner.GuestAssetsSHA()
	if err != nil {
		return "", err
	}
	tpl, err := w.d.Transport.QmConfig(ctx, w.d.Cfg.VMID.Template)
	if err != nil {
		return "", fmt.Errorf("template config: %w", err)
	}
	tplSum := sha256.Sum256(tpl)
	in := pipeline.IdentityInputs{
		Project:          project,
		WorktreeSnapshot: contentSHA,
		CIJSONRaw:        cfgRaw,
		CLIVersion:       version.Version,
		GuestScriptsSHA:  guestSHA,
		TemplateDigest:   hex.EncodeToString(tplSum[:]),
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
