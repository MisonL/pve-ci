// Guest 步骤执行器（从 cmd 抽取）：run-step.ps1 + QGA 轮询，读回 stdout/app 日志与断言探针。
package runner

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/MisonL/pve-ci/internal/assert"
	"github.com/MisonL/pve-ci/internal/ciproj"
	"github.com/MisonL/pve-ci/internal/pipeline"
	"github.com/MisonL/pve-ci/internal/pvetransport"
	"github.com/MisonL/pve-ci/internal/qga"
)

// RunGuestStep 在 guest 里执行一个步骤并收集证据。
func RunGuestStep(ctx context.Context, tr pvetransport.Transport, vmid int, st ciproj.StepSpec, w assert.Witness) (pipeline.StepOutcome, error) {
	var cmdLine string
	if st.Run.Shell == "ps1" {
		cmdLine = st.Run.Script
	} else {
		cmdLine = st.Run.Command
	}
	b64 := base64.StdEncoding.EncodeToString([]byte(cmdLine))
	args := []string{"powershell", "-NoProfile", "-ExecutionPolicy", "Bypass",
		"-File", `C:\ci\run-step.ps1`,
		"-Id", st.ID, "-Shell", st.Run.Shell, "-CommandB64", b64,
		"-LogDir", `C:\ci\logs`, "-Nonce", w.Nonce}
	if st.LogPath != "" {
		args = append(args, "-AppLog", st.LogPath)
	}
	r := &qga.Runner{T: tr, PollInterval: 2 * time.Second}
	res, err := r.RunStep(ctx, vmid, qga.StepExec{ID: st.ID, Args: args, Timeout: st.TimeoutDuration()})
	if err != nil {
		// 失败路径也尽量收回已产出的日志：verdict.steps[].log 指向 steps/<id>.log，
		// 超时/断言失败的归档若缺它，排障时只看到 404。
		out := pipeline.StepOutcome{}
		if so, rerr := ReadGuestLog(ctx, tr, vmid, `C:\ci\logs\`+st.ID+`.out.log`); rerr == nil {
			out.Stdout = so
		}
		if st.LogPath != "" {
			if al, rerr := ReadGuestLog(ctx, tr, vmid, st.LogPath); rerr == nil {
				out.AppLog = al
			}
		}
		// 只认 qga 的超时哨兵：传输层错误文本里也可能出现 "timeout"（SSH i/o timeout），
		// 子串匹配会把它误判成步骤超时。poisoned 是 infra，不属于步骤超时。
		if errors.Is(err, qga.ErrStepTimeout) {
			return out, fmt.Errorf("%w: %v", pipeline.ErrStepTimeout, err)
		}
		return out, err
	}
	out := pipeline.StepOutcome{ExitCode: res.ExitCode, Files: map[string][]byte{}}
	stdout, err := ReadGuestLog(ctx, tr, vmid, `C:\ci\logs\`+st.ID+`.out.log`)
	if err != nil {
		return pipeline.StepOutcome{}, fmt.Errorf("read stdout log (infra): %w", err)
	}
	out.Stdout = stdout
	if st.LogPath != "" {
		appLog, err := ReadGuestLog(ctx, tr, vmid, st.LogPath)
		if err != nil {
			return pipeline.StepOutcome{}, fmt.Errorf("read app log %s (infra): %w", st.LogPath, err)
		}
		out.AppLog = appLog
	}
	if st.Assert != nil {
		for _, f := range append(append([]string{}, st.Assert.FileExists...), st.Assert.FileAbsent...) {
			if err, found := probeFileExists(ctx, tr, vmid, f); err != nil {
				out.Files["probe-error:"+f] = []byte(err.Error())
			} else if found {
				out.Files[f] = []byte("exists")
			}
		}
		if st.Assert.RecordProbe != "" {
			b, rerr := tr.FileReadAll(ctx, vmid, `C:\ci\evidence\`+st.Assert.RecordProbe)
			if rerr != nil {
				out.Files["probe-error:"+st.Assert.RecordProbe] = []byte(rerr.Error())
			} else {
				out.Files["probe:"+st.Assert.RecordProbe] = b
			}
		}
		if st.Assert.Powershell != nil {
			res, err := tr.GuestExecSync(ctx, vmid, 60, []string{"powershell", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", `C:\ci\` + st.Assert.Powershell.Script})
			if err != nil {
				out.Files["ps-error:"+st.Assert.Powershell.Script] = []byte(err.Error())
			} else {
				out.Files["psresult:"+st.Assert.Powershell.Script] = []byte(fmt.Sprintf("%d", res.ExitCode))
			}
		}
	}
	return out, nil
}

func ReadGuestLog(ctx context.Context, tr pvetransport.Transport, vmid int, path string) ([]byte, error) {
	return tr.FileReadAll(ctx, vmid, path)
}

func probeFileExists(ctx context.Context, tr pvetransport.Transport, vmid int, path string) (error, bool) {
	_, err := tr.FileRead(ctx, vmid, path, 0, 1)
	if err == nil {
		return nil, true
	}
	if strings.Contains(strings.ToLower(err.Error()), "does not exist") || strings.Contains(strings.ToLower(err.Error()), "no such") {
		return nil, false
	}
	return err, false
}
