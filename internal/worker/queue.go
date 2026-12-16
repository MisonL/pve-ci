// Submit 的服务端入口：身份/归属校验、服务端 pre_key、幂等与请求合并。
package worker

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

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
	if snap.Actor != p.Actor && !w.isOrgAdmin(ctx, p.Actor) {
		return nil, false, ErrSnapshotForbidden
	}
	cfgRow, err := w.d.Store.GetCIConfig(ctx, p.Project, p.ConfigSHA)
	if err != nil {
		return nil, false, err
	}
	preKey, err := w.preKey(ctx, snap.ContentSHA, cfgRow.Raw)
	if err != nil {
		return nil, false, err
	}
	now := w.d.Now()
	runID := fmt.Sprintf("%s-%s-%s", now.UTC().Format("20060102T150405"), p.Project, randHex(2))
	deadline := time.Time{}
	if w.cfg.QueueDeadline > 0 {
		deadline = now.Add(w.cfg.QueueDeadline)
	}
	run, created, err := w.d.Store.CreateRun(ctx, store.CreateRunParams{
		ID: runID, Project: p.Project, Actor: p.Actor, Cluster: w.cfg.Cluster,
		PreKey: preKey, TarSHA: p.TarSHA, ContentSHA: snap.ContentSHA, ConfigSHA: p.ConfigSHA,
		FlagsJSON: p.FlagsJSON, IdempotencyKey: p.IdempotencyKey, RequestHash: p.RequestHash,
		Priority: p.Priority, Deadline: deadline,
	})
	if err != nil {
		return nil, false, err
	}
	if created {
		run, err = w.attachToLeader(ctx, p.Project, preKey, p.FlagsJSON, run.ID)
		if err != nil {
			return nil, true, err
		}
	}
	return run, created, nil
}

func (w *Worker) preKey(ctx context.Context, contentSHA string, cfgRaw []byte) (string, error) {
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

func (w *Worker) isOrgAdmin(ctx context.Context, actor string) bool {
	u, err := w.d.Store.GetUserByID(ctx, actor)
	return err == nil && u.OrgRole == "admin"
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		// 随机源失败时退化为时间戳低 4 位，仍满足 run id 语法（不与并发冲突保证，仅兜底）。
		return fmt.Sprintf("%04x", time.Now().UnixNano()&0xffff)
	}
	return hex.EncodeToString(b)
}
