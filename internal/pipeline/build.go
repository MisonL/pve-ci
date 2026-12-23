// Build 执行器：按序跑构建步骤，单步超时 + 进程组击杀（防孙子进程残留），
// 失败即中止后续步骤（v3 §6.4 构建 runner / §25.5 构建失败分类）。
package pipeline

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type BuildStep struct {
	ID      string            `json:"id"`
	Cmd     string            `json:"cmd"`
	Cwd     string            `json:"cwd,omitempty"`
	Shell   string            `json:"shell,omitempty"`
	Timeout time.Duration     `json:"-"`
	Env     map[string]string `json:"env,omitempty"`
}

func RunBuild(ctx context.Context, repoDir string, steps []BuildStep) error {
	for _, st := range steps {
		if st.Timeout <= 0 {
			return fmt.Errorf("build step %s: missing timeout", st.ID)
		}
		shell := st.Shell
		if shell == "" {
			shell = "bash"
		}
		if shell != "bash" {
			return fmt.Errorf("build step %s: unsupported shell %q", st.ID, shell)
		}
		cctx, cancel := context.WithTimeout(ctx, st.Timeout)
		cmd := exec.CommandContext(cctx, "bash", "-c", st.Cmd)
		cwd := st.Cwd
		if cwd == "" {
			cwd = "."
		}
		cmd.Dir = filepath.Join(repoDir, cwd)
		env := os.Environ()
		for k, v := range st.Env {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		var out bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &out

		if err := cmd.Start(); err != nil {
			cancel()
			return fmt.Errorf("build step %s: start: %w", st.ID, err)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case err := <-done:
			cancel()
			if cctx.Err() == context.DeadlineExceeded {
				return fmt.Errorf("build step %s: timeout after %s", st.ID, st.Timeout)
			}
			if err != nil {
				return fmt.Errorf("build step %s: %w (output: %s)", st.ID, err, tail(out.String(), 500))
			}
		case <-cctx.Done():
			// 杀整个进程组，防止后台子进程存活
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-done
			cancel()
			return fmt.Errorf("build step %s: timeout after %s", st.ID, st.Timeout)
		}
	}
	return nil
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "..." + s[len(s)-n:]
}

// CheckDirty 校验脏文件是否全部在 allowedDirty 白名单（前缀匹配）内。
func CheckDirty(allowed, dirty []string) error {
	var bad []string
	for _, d := range dirty {
		ok := false
		for _, a := range allowed {
			if strings.HasPrefix(d, a) {
				ok = true
				break
			}
		}
		if !ok {
			bad = append(bad, d)
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("dirty files outside allowedDirty: %v", bad)
	}
	return nil
}
