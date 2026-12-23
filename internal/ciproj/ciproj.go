// ci.json（schemaVersion 2）加载与校验：未知键、枚举闭集、needs 闭合、超时预算
// 必须落在本文件 allowedTimeouts 表值全集内（预算唯一来源；偏离 exit 30）。
package ciproj

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/MisonL/pve-ci/internal/assert"
	"github.com/MisonL/pve-ci/internal/guestpath"
	"github.com/MisonL/pve-ci/internal/prodpath"
	"github.com/MisonL/pve-ci/internal/schema"
	"github.com/MisonL/pve-ci/internal/staging"
)

// allowedTimeouts 是超时预算表值全集（任何 ci.json 的 timeout 必须命中其一）。
var allowedTimeouts = map[time.Duration]bool{
	60 * time.Second:  true,
	90 * time.Second:  true,
	2 * time.Minute:   true,
	3 * time.Minute:   true,
	5 * time.Minute:   true,
	8 * time.Minute:   true,
	10 * time.Minute:  true,
	90 * time.Minute:  true,
	130 * time.Minute: true,
	2 * time.Hour:     true,
}

func parseDurationField(field, s string) (time.Duration, error) {
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("%s: bad duration %q", field, s)
	}
	if !allowedTimeouts[d] {
		return 0, fmt.Errorf("%s: duration %s outside allowed timeout budget", field, d)
	}
	return d, nil
}

type Project struct {
	SchemaVersion int                  `json:"schemaVersion"`
	Project       string               `json:"project"`
	RepoDir       string               `json:"repoDir"`
	Source        SourceSpec           `json:"source"`
	Build         []BuildSpec          `json:"build"`
	BuildGuards   []assert.GuardSpec   `json:"buildGuards"`
	Stage         []staging.StageEntry `json:"stage"`
	VM            VMSpec               `json:"vm"`
	Policy        PolicySpec           `json:"policy"`
	Steps         []StepSpec           `json:"steps"`
}

type SourceSpec struct {
	RequireClean bool     `json:"requireClean"`
	AllowedDirty []string `json:"allowedDirty"`
}

type BuildSpec struct {
	ID         string            `json:"id"`
	Cmd        string            `json:"cmd"`
	Cwd        string            `json:"cwd,omitempty"`
	Shell      string            `json:"shell,omitempty"`
	TimeoutStr string            `json:"timeout"`
	Env        map[string]string `json:"env,omitempty"`
}

func (b BuildSpec) TimeoutDuration() time.Duration {
	d, _ := time.ParseDuration(b.TimeoutStr)
	return d
}

// RunSpec：string（builtin 脚本路径）或 {shell, command|script} 对象。
type RunSpec struct {
	Shell   string `json:"shell,omitempty"`
	Command string `json:"command,omitempty"`
	Script  string `json:"script,omitempty"`
}

func (r *RunSpec) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		r.Script = s
		return nil
	}
	type alias RunSpec
	var a alias
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil {
		return err
	}
	*r = RunSpec(a)
	return nil
}

type StepSpec struct {
	ID                string             `json:"id"`
	Kind              string             `json:"kind,omitempty"`
	Needs             []string           `json:"needs,omitempty"`
	Run               RunSpec            `json:"run"`
	TimeoutStr        string             `json:"timeout"`
	ExpectedExitCodes []int              `json:"expectedExitCodes,omitempty"`
	StdoutLog         string             `json:"stdoutLog,omitempty"`
	LogPath           string             `json:"logPath,omitempty"`
	FailureKind       string             `json:"failureKind,omitempty"`
	Assert            *assert.AssertSpec `json:"assert,omitempty"`
}

func (s StepSpec) TimeoutDuration() time.Duration {
	d, _ := time.ParseDuration(s.TimeoutStr)
	return d
}

type VMSpec struct {
	Template        int    `json:"template"`
	Clone           string `json:"clone"`
	Network         string `json:"network"`
	CPU             int    `json:"cpu"`
	MemoryMiB       int    `json:"memoryMiB"`
	StartupTimeout  string `json:"startupTimeout"`
	StabilityWindow string `json:"stabilityWindow"`
	VMIDAgeDeadline string `json:"vmAgeDeadline"`
}

type FailureRetain struct {
	WorkWindow string `json:"workWindow"`
	WorkRetain string `json:"workRetain"`
	IdleRetain string `json:"idleRetain"`
}

func (f FailureRetain) WorkRetainDuration() time.Duration {
	d, _ := time.ParseDuration(f.WorkRetain)
	return d
}

func (f FailureRetain) IdleRetainDuration() time.Duration {
	d, _ := time.ParseDuration(f.IdleRetain)
	return d
}

var reWindow = regexp.MustCompile(`^([0-2][0-9]):([0-5][0-9])-([0-2][0-9]):([0-5][0-9])$`)

func (f FailureRetain) Validate() error {
	m := reWindow.FindStringSubmatch(f.WorkWindow)
	if m == nil {
		return fmt.Errorf("failureRetain.workWindow %q must be HH:MM-HH:MM", f.WorkWindow)
	}
	h1, _ := strconv.Atoi(m[1])
	h2, _ := strconv.Atoi(m[3])
	if h1 > 23 || h2 > 23 {
		return fmt.Errorf("failureRetain.workWindow %q out of range", f.WorkWindow)
	}
	if _, err := time.ParseDuration(f.WorkRetain); err != nil {
		return fmt.Errorf("failureRetain.workRetain: %w", err)
	}
	if _, err := time.ParseDuration(f.IdleRetain); err != nil {
		return fmt.Errorf("failureRetain.idleRetain: %w", err)
	}
	return nil
}

type ReuseSpec struct {
	ResultCache      bool `json:"resultCache"`
	MaxCacheAgeHours int  `json:"maxCacheAgeHours"`
	WarmSpare        int  `json:"warmSpare"`
	SpareMaxAgeHours int  `json:"spareMaxAgeHours"`
}

type PolicySpec struct {
	MaxParallel   int           `json:"maxParallel"`
	KeepOnFailure bool          `json:"keepOnFailure"`
	FailureRetain FailureRetain `json:"failureRetain"`
	RetainHardTTL string        `json:"retainHardTtl"`
	RunDeadline   string        `json:"runDeadline"`
	ArtifactsDir  string        `json:"artifactsDir"`
	Reuse         ReuseSpec     `json:"reuse"`
}

func (p PolicySpec) RetainHardTTLDuration() time.Duration {
	d, _ := time.ParseDuration(p.RetainHardTTL)
	return d
}

var reStepID = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)
var reEnvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func Load(path string) (*Project, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("open ci.json: %w", err)
	}
	return Parse(b, path)
}

// Parse 校验 ci.json 原始字节；source 仅用于错误信息。
func Parse(raw []byte, source string) (*Project, error) {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	var p Project
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("parse ci.json %s: %w", source, err)
	}
	if p.SchemaVersion != 2 {
		return nil, fmt.Errorf("ci.json schemaVersion = %d, want 2", p.SchemaVersion)
	}
	if p.Project == "" || p.RepoDir == "" {
		return nil, fmt.Errorf("ci.json project/repoDir must be set")
	}
	// project 会成为归档路径的第一段（<project>/<YYYY>/<MM>/<DD>/<runID>）：必须是合法
	// 项目 slug，否则 "../" 之类的值会让归档写出状态目录。
	if !schema.ValidProjectSlug(p.Project) {
		return nil, fmt.Errorf("ci.json project %q is not a valid project slug ([a-z0-9][a-z0-9-]{0,63})", p.Project)
	}
	for _, b := range p.Build {
		if b.Shell != "" && b.Shell != "bash" {
			return nil, fmt.Errorf("build step %s: shell must be bash", b.ID)
		}
		if _, err := parseDurationField("build."+b.ID+".timeout", b.TimeoutStr); err != nil {
			return nil, err
		}
		for k := range b.Env {
			if !reEnvName.MatchString(k) {
				return nil, fmt.Errorf("build step %s: invalid env name %q", b.ID, k)
			}
		}
	}
	// 0/负数的模板 VMID 会让 clone 在 wrapper 前被拒：ISO 已构建、重试也白跑。
	if p.VM.Template <= 0 {
		return nil, fmt.Errorf("ci.json vm.template must be a positive VMID")
	}
	if _, err := parseDurationField("vm.startupTimeout", p.VM.StartupTimeout); err != nil {
		return nil, err
	}
	if _, err := parseDurationField("vm.stabilityWindow", p.VM.StabilityWindow); err != nil {
		return nil, err
	}
	if _, err := parseDurationField("vm.vmAgeDeadline", p.VM.VMIDAgeDeadline); err != nil {
		return nil, err
	}
	if _, err := parseDurationField("policy.retainHardTtl", p.Policy.RetainHardTTL); err != nil {
		return nil, err
	}
	if _, err := parseDurationField("policy.runDeadline", p.Policy.RunDeadline); err != nil {
		return nil, err
	}
	if err := p.Policy.FailureRetain.Validate(); err != nil {
		return nil, err
	}
	seen := map[string]int{}
	for i := range p.Steps {
		st := &p.Steps[i]
		if !reStepID.MatchString(st.ID) {
			return nil, fmt.Errorf("step id %q invalid", st.ID)
		}
		if _, dup := seen[st.ID]; dup {
			return nil, fmt.Errorf("duplicate step id %q", st.ID)
		}
		if _, err := parseDurationField("steps."+st.ID+".timeout", st.TimeoutStr); err != nil {
			return nil, err
		}
		switch st.Kind {
		case "":
		case "builtin":
			if st.ID != "pre-checks" {
				return nil, fmt.Errorf("kind=builtin only allowed for pre-checks, got %q", st.ID)
			}
		default:
			return nil, fmt.Errorf("step %s: unknown kind %q", st.ID, st.Kind)
		}
		if st.Kind != "builtin" {
			// run.shell 只有 cmd|ps1（run-step.ps1 的 ValidateSet）；写错的 shell 会等到
			// guest 里才以「参数校验失败」收场，白烧一次 VM 准备。
			switch st.Run.Shell {
			case "cmd":
				if strings.TrimSpace(st.Run.Command) == "" {
					return nil, fmt.Errorf("step %s: run.command required for shell=cmd", st.ID)
				}
			case "ps1":
				if strings.TrimSpace(st.Run.Script) == "" {
					return nil, fmt.Errorf("step %s: run.script required for shell=ps1", st.ID)
				}
			default:
				return nil, fmt.Errorf("step %s: run.shell %q invalid (want cmd|ps1)", st.ID, st.Run.Shell)
			}
			// 空的 expectedExitCodes 会让每一步都判失败（退出码闭集为空）。
			if len(st.ExpectedExitCodes) == 0 {
				return nil, fmt.Errorf("step %s: expectedExitCodes must list at least one code", st.ID)
			}
		}
		if st.FailureKind != "" && st.FailureKind != "infra" {
			return nil, fmt.Errorf("step %s: failureKind %q invalid", st.ID, st.FailureKind)
		}
		if st.FailureKind == "infra" && !strings.HasSuffix(st.ID, "-setup") {
			return nil, fmt.Errorf("step %s: failureKind=infra only for setup steps", st.ID)
		}
		for _, lp := range []*string{&st.LogPath, &st.StdoutLog} {
			if *lp == "" {
				continue
			}
			// 与 guest 读路径同一谓词：.. 段、尾随 '.'/' '、通配符/元字符、控制字符都拒绝，
			// 并归一成规范形式（反斜杠、C:\ci\）。否则 guest 侧能写到 C:\ci 之外。
			norm, err := guestpath.Normalize(*lp)
			if err != nil {
				return nil, fmt.Errorf("step %s: log path %q rejected: %v", st.ID, *lp, err)
			}
			if strings.EqualFold(norm, `C:\ci`) {
				return nil, fmt.Errorf("step %s: log path %q must name a file, not C:\\ci itself", st.ID, *lp)
			}
			// 直接落在 C:\ci\ 下的 harness 文件（run-step.ps1、step.seq 等）被项目
			// 日志覆盖后，后续步骤会在运行期神秘失败。
			if rest := strings.TrimPrefix(norm, `C:\ci\`); rest != norm && !strings.Contains(rest, `\`) && staging.ReservedGuestCIFile(rest) {
				return nil, fmt.Errorf("step %s: log path %q would overwrite trusted guest harness", st.ID, *lp)
			}
			*lp = norm
		}
		if st.Assert != nil {
			// assert 里落进 guest 的路径也在配置期用同一套 guestpath 谓词校验并归一：
			// fileExists/fileAbsent 直接作为 file-read 路径；recordProbe 拼到 C:\ci\evidence\ 下；
			// powershell.script 拼到 C:\ci\ 下。否则提交能过，VM 拉起来、步骤跑完才在 probe
			// 阶段报 infra（消耗一次真机 run）。
			a := st.Assert
			for _, list := range [][]string{a.FileExists, a.FileAbsent} {
				for j, gp := range list {
					norm, err := guestpath.Normalize(gp)
					if err != nil {
						return nil, fmt.Errorf("step %s: assert path %q rejected: %v", st.ID, gp, err)
					}
					list[j] = norm
				}
			}
			if a.RecordProbe != "" {
				const probeBase = `C:\ci\evidence\`
				norm, err := guestpath.Normalize(probeBase + a.RecordProbe)
				if err != nil {
					return nil, fmt.Errorf("step %s: assert.recordProbe %q rejected: %v", st.ID, a.RecordProbe, err)
				}
				a.RecordProbe = strings.TrimPrefix(norm, probeBase)
			}
			if a.Powershell != nil && strings.TrimSpace(a.Powershell.Script) == "" {
				return nil, fmt.Errorf("step %s: assert.powershell.script must not be empty", st.ID)
			}
			if a.Powershell != nil && a.Powershell.Script != "" {
				const scriptBase = `C:\ci\`
				norm, err := guestpath.Normalize(scriptBase + a.Powershell.Script)
				if err != nil {
					return nil, fmt.Errorf("step %s: assert.powershell.script %q rejected: %v", st.ID, a.Powershell.Script, err)
				}
				a.Powershell.Script = strings.TrimPrefix(norm, scriptBase)
			}
		}
		for _, need := range st.Needs {
			idx, ok := seen[need]
			if !ok || idx >= i {
				return nil, fmt.Errorf("step %s: needs %q must reference an earlier step", st.ID, need)
			}
		}
		seen[st.ID] = i
	}
	seenTarget := map[string]string{}
	for _, se := range p.Stage {
		if se.From == "" || se.To == "" {
			return nil, fmt.Errorf("stage entry incomplete: %+v", se)
		}
		// stage.from 与远端构建后端、ISO 组装层共用 prodpath 谓词：宽窄不一致时，配置期
		// 放行的写法要一路走到远端才失败，并被归成可重试的 infra_failed。
		if err := prodpath.ValidateRepoRel(se.From); err != nil {
			return nil, fmt.Errorf("stage.from: %v", err)
		}
		// stage.to 与 ISO 组装用同一套规则：C:\ci\ 之外的目标在配置期就拒绝。
		if err := staging.ValidStageTarget(se.To); err != nil {
			return nil, fmt.Errorf("stage.to: %v", err)
		}
		// 大小写碰撞也在配置期查：Windows 上 C:\ci\App.exe 与 C:\ci\app.exe 是同一个文件，
		// 放到组装 ISO 时才发现就变成一次可重试的 infra 失败。
		key, kerr := staging.CanonicalStageTarget(se.To)
		if kerr != nil {
			return nil, fmt.Errorf("stage.to: %v", kerr)
		}
		if prev, dup := seenTarget[key]; dup {
			return nil, fmt.Errorf("stage.to %q collides with %q on Windows (case-insensitive)", se.To, prev)
		}
		seenTarget[key] = se.To
	}
	for _, g := range p.BuildGuards {
		switch g.Root {
		case "", "products", "source":
		default:
			return nil, fmt.Errorf("buildGuard %s: root %q must be products or source", g.Type, g.Root)
		}
	}
	return &p, nil
}
