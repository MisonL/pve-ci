// Package config 加载 pve-ci 本机默认配置（~/.config/pve-ci/default.json）。
// 全部字段必填、拒绝未知键：宁可启动报错也不带默认值跑销毁类操作。
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/MisonL/pve-ci/internal/buildbackend"
	"github.com/MisonL/pve-ci/internal/source"
)

type Config struct {
	SSHHost string `json:"sshHost"`
	SSHUser string `json:"sshUser"`
	SSHPort int    `json:"sshPort"`
	Node    string `json:"node"`
	VMID    struct {
		Template int `json:"template"`
		CIStart  int `json:"ciStart"`
		CIEnd    int `json:"ciEnd"`
	} `json:"vmid"`
	Storage struct {
		Thin string `json:"thin"`
		ISO  string `json:"iso"`
	} `json:"storage"`
	Thresholds struct {
		ThinWarn   int `json:"thinWarn"`
		ThinRefuse int `json:"thinRefuse"`
		ThinStop   int `json:"thinStop"`
		MetaRefuse int `json:"metaRefuse"`
	} `json:"thresholds"`
	Reuse struct {
		ResultCache      bool `json:"resultCache"`
		MaxCacheAgeHours int  `json:"maxCacheAgeHours"`
		WarmSpare        int  `json:"warmSpare"`
		SpareMaxAgeHours int  `json:"spareMaxAgeHours"`
	} `json:"reuse"`
	// 可选字段（v1 default.json 仍可 Load）：一期 server 与受限通道使用。
	Network struct {
		Bridge string `json:"bridge"`
	} `json:"network"`
	IdentityFile   string        `json:"identityFile"`
	KnownHosts     string        `json:"knownHosts"`
	MirrorRoot     string        `json:"mirrorRoot"`
	MinPVEVersion  string        `json:"minPVEVersion"`
	BackupWindow   string        `json:"backupWindow"`
	Addr           string        `json:"addr"`
	TLSCert        string        `json:"tlsCert"`
	TLSKey         string        `json:"tlsKey"`
	QueueDeadline  time.Duration `json:"-"`
	MaxSourceBytes int64         `json:"-"`
	// Build is optional for CLI-only installs and required in server mode
	// (enforced by the server wiring, not by Load).
	Build struct {
		WindowsCI buildbackend.WindowsCIConfig
	} `json:"-"`
}

var (
	reBackupWindow = regexp.MustCompile(`^[A-Z][a-z]{2} [0-2][0-9]:[0-5][0-9]-[0-2][0-9]:[0-5][0-9]$`)
	rePVEVersion   = regexp.MustCompile(`^[0-9]+\.[0-9]+$`)
)

// jsonConfig 用指针区分“缺失”与零值，保证必填校验可命名到字段。
type jsonConfig struct {
	SSHHost *string `json:"sshHost"`
	SSHUser *string `json:"sshUser"`
	SSHPort *int    `json:"sshPort"`
	Node    *string `json:"node"`
	VMID    *struct {
		Template *int `json:"template"`
		CIStart  *int `json:"ciStart"`
		CIEnd    *int `json:"ciEnd"`
	} `json:"vmid"`
	Storage *struct {
		Thin *string `json:"thin"`
		ISO  *string `json:"iso"`
	} `json:"storage"`
	Thresholds *struct {
		ThinWarn   *int `json:"thinWarn"`
		ThinRefuse *int `json:"thinRefuse"`
		ThinStop   *int `json:"thinStop"`
		MetaRefuse *int `json:"metaRefuse"`
	} `json:"thresholds"`
	Reuse *struct {
		ResultCache      *bool `json:"resultCache"`
		MaxCacheAgeHours *int  `json:"maxCacheAgeHours"`
		WarmSpare        *int  `json:"warmSpare"`
		SpareMaxAgeHours *int  `json:"spareMaxAgeHours"`
	} `json:"reuse"`
	Network *struct {
		Bridge *string `json:"bridge"`
	} `json:"network"`
	IdentityFile   *string `json:"identityFile"`
	KnownHosts     *string `json:"knownHosts"`
	MirrorRoot     *string `json:"mirrorRoot"`
	MinPVEVersion  *string `json:"minPVEVersion"`
	BackupWindow   *string `json:"backupWindow"`
	Addr           *string `json:"addr"`
	TLSCert        *string `json:"tlsCert"`
	TLSKey         *string `json:"tlsKey"`
	QueueDeadline  *string `json:"queueDeadline"`
	MaxSourceBytes *int64  `json:"maxSourceBytes"`
	Build          *struct {
		WindowsCI *struct {
			Host         *string `json:"host"`
			Port         *int    `json:"port"`
			User         *string `json:"user"`
			RemoteRoot   *string `json:"remoteRoot"`
			IdentityFile *string `json:"identityFile"`
			KnownHosts   *string `json:"knownHosts"`
			NetworkMode  *string `json:"networkMode"`
			FirewallMode *string `json:"firewallMode"`
			BuildTimeout *string `json:"buildTimeout"`
			GitBashDir   *string `json:"gitBashDir"`
		} `json:"windowsCI"`
	} `json:"build"`
}

func Load(path string) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open config: %w", err)
	}
	defer f.Close()

	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	var j jsonConfig
	if err := dec.Decode(&j); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}

	var missing []string
	req := func(name string, set bool) {
		if !set {
			missing = append(missing, name)
		}
	}
	cfg := &Config{}
	req("sshHost", j.SSHHost != nil)
	req("sshUser", j.SSHUser != nil)
	req("sshPort", j.SSHPort != nil)
	req("node", j.Node != nil)
	if j.SSHHost != nil {
		cfg.SSHHost = *j.SSHHost
	}
	if j.SSHUser != nil {
		cfg.SSHUser = *j.SSHUser
	}
	if j.SSHPort != nil {
		cfg.SSHPort = *j.SSHPort
	}
	if j.Node != nil {
		cfg.Node = *j.Node
	}

	req("vmid.template", j.VMID != nil && j.VMID.Template != nil)
	req("vmid.ciStart", j.VMID != nil && j.VMID.CIStart != nil)
	req("vmid.ciEnd", j.VMID != nil && j.VMID.CIEnd != nil)
	if j.VMID != nil {
		if j.VMID.Template != nil {
			cfg.VMID.Template = *j.VMID.Template
		}
		if j.VMID.CIStart != nil {
			cfg.VMID.CIStart = *j.VMID.CIStart
		}
		if j.VMID.CIEnd != nil {
			cfg.VMID.CIEnd = *j.VMID.CIEnd
		}
	}

	req("storage.thin", j.Storage != nil && j.Storage.Thin != nil)
	req("storage.iso", j.Storage != nil && j.Storage.ISO != nil)
	if j.Storage != nil {
		if j.Storage.Thin != nil {
			cfg.Storage.Thin = *j.Storage.Thin
		}
		if j.Storage.ISO != nil {
			cfg.Storage.ISO = *j.Storage.ISO
		}
	}

	req("thresholds.thinWarn", j.Thresholds != nil && j.Thresholds.ThinWarn != nil)
	req("thresholds.thinRefuse", j.Thresholds != nil && j.Thresholds.ThinRefuse != nil)
	req("thresholds.thinStop", j.Thresholds != nil && j.Thresholds.ThinStop != nil)
	req("thresholds.metaRefuse", j.Thresholds != nil && j.Thresholds.MetaRefuse != nil)
	if j.Thresholds != nil {
		if j.Thresholds.ThinWarn != nil {
			cfg.Thresholds.ThinWarn = *j.Thresholds.ThinWarn
		}
		if j.Thresholds.ThinRefuse != nil {
			cfg.Thresholds.ThinRefuse = *j.Thresholds.ThinRefuse
		}
		if j.Thresholds.ThinStop != nil {
			cfg.Thresholds.ThinStop = *j.Thresholds.ThinStop
		}
		if j.Thresholds.MetaRefuse != nil {
			cfg.Thresholds.MetaRefuse = *j.Thresholds.MetaRefuse
		}
	}

	req("reuse.resultCache", j.Reuse != nil && j.Reuse.ResultCache != nil)
	req("reuse.maxCacheAgeHours", j.Reuse != nil && j.Reuse.MaxCacheAgeHours != nil)
	req("reuse.warmSpare", j.Reuse != nil && j.Reuse.WarmSpare != nil)
	req("reuse.spareMaxAgeHours", j.Reuse != nil && j.Reuse.SpareMaxAgeHours != nil)
	if j.Reuse != nil {
		if j.Reuse.ResultCache != nil {
			cfg.Reuse.ResultCache = *j.Reuse.ResultCache
		}
		if j.Reuse.MaxCacheAgeHours != nil {
			cfg.Reuse.MaxCacheAgeHours = *j.Reuse.MaxCacheAgeHours
		}
		if j.Reuse.WarmSpare != nil {
			cfg.Reuse.WarmSpare = *j.Reuse.WarmSpare
		}
		if j.Reuse.SpareMaxAgeHours != nil {
			cfg.Reuse.SpareMaxAgeHours = *j.Reuse.SpareMaxAgeHours
		}
	}

	if len(missing) > 0 {
		return nil, fmt.Errorf("config %s missing required fields: %s", path, strings.Join(missing, ", "))
	}

	if j.BackupWindow != nil {
		for _, spec := range strings.Split(*j.BackupWindow, ",") {
			spec = strings.TrimSpace(spec)
			if spec == "" {
				continue
			}
			if !reBackupWindow.MatchString(spec) {
				return nil, fmt.Errorf("config %s: backupWindow entry %q must look like \"Sun 04:30-05:30\"", path, spec)
			}
		}
	}
	if j.MinPVEVersion != nil && !rePVEVersion.MatchString(*j.MinPVEVersion) {
		return nil, fmt.Errorf("config %s: minPVEVersion %q must look like \"9.3\"", path, *j.MinPVEVersion)
	}

	if j.Network != nil && j.Network.Bridge != nil {
		cfg.Network.Bridge = *j.Network.Bridge
	}
	if j.IdentityFile != nil {
		cfg.IdentityFile = *j.IdentityFile
	}
	if j.KnownHosts != nil {
		cfg.KnownHosts = *j.KnownHosts
	}
	if j.MirrorRoot != nil {
		cfg.MirrorRoot = *j.MirrorRoot
	}
	if j.MinPVEVersion != nil {
		cfg.MinPVEVersion = *j.MinPVEVersion
	}
	if j.BackupWindow != nil {
		cfg.BackupWindow = *j.BackupWindow
	}
	if j.Addr != nil {
		cfg.Addr = *j.Addr
	}
	if j.TLSCert != nil {
		cfg.TLSCert = *j.TLSCert
	}
	if j.TLSKey != nil {
		cfg.TLSKey = *j.TLSKey
	}
	// queueDeadline 口径与 --queue-deadline 一致：0 = 不限排队上限，负值非法。
	// （此前配置写不了 0、flag 写负值却静默变成「不限」，两个面互相打架。）
	cfg.QueueDeadline = 30 * time.Minute
	if j.QueueDeadline != nil {
		d, derr := time.ParseDuration(*j.QueueDeadline)
		if derr != nil || d < 0 {
			return nil, fmt.Errorf("config %s: queueDeadline %q invalid (0 = unlimited, negative not allowed)", path, *j.QueueDeadline)
		}
		cfg.QueueDeadline = d
	}
	// maxSourceBytes 不得超过快照解包的硬上限：否则上传能收下、到 worker 端解包才炸成
	// infra 失败，配置的承诺兑现不了。
	cfg.MaxSourceBytes = 256 << 20
	if j.MaxSourceBytes != nil {
		limit := source.DefaultLimits().MaxTotalBytes
		if *j.MaxSourceBytes < 1<<20 || *j.MaxSourceBytes > limit {
			return nil, fmt.Errorf("config %s: maxSourceBytes %d out of range (1MiB..%d)", path, *j.MaxSourceBytes, limit)
		}
		cfg.MaxSourceBytes = *j.MaxSourceBytes
	}

	if j.Build != nil && j.Build.WindowsCI != nil {
		w := j.Build.WindowsCI
		var bm []string
		bu := func(name string, set bool) {
			if !set {
				bm = append(bm, "build.windowsCI."+name)
			}
		}
		bu("host", w.Host != nil)
		bu("port", w.Port != nil)
		bu("user", w.User != nil)
		bu("remoteRoot", w.RemoteRoot != nil)
		if len(bm) > 0 {
			return nil, fmt.Errorf("config %s missing required fields: %s", path, strings.Join(bm, ", "))
		}
		cfg.Build.WindowsCI = buildbackend.WindowsCIConfig{
			Host:         *w.Host,
			Port:         *w.Port,
			User:         *w.User,
			RemoteRoot:   *w.RemoteRoot,
			BuildTimeout: 20 * time.Minute,
		}
		if w.IdentityFile != nil {
			cfg.Build.WindowsCI.IdentityFile = *w.IdentityFile
		}
		if w.KnownHosts != nil {
			cfg.Build.WindowsCI.KnownHosts = *w.KnownHosts
		}
		if w.NetworkMode != nil {
			switch *w.NetworkMode {
			case "lan", "nat":
				cfg.Build.WindowsCI.NetworkMode = *w.NetworkMode
			default:
				return nil, fmt.Errorf("config %s: build.windowsCI.networkMode %q must be lan or nat", path, *w.NetworkMode)
			}
		}
		if w.FirewallMode != nil {
			switch *w.FirewallMode {
			case "off", "allowlist":
				cfg.Build.WindowsCI.FirewallMode = *w.FirewallMode
			default:
				return nil, fmt.Errorf("config %s: build.windowsCI.firewallMode %q must be off or allowlist", path, *w.FirewallMode)
			}
		}
		if w.BuildTimeout != nil {
			d, err := time.ParseDuration(*w.BuildTimeout)
			if err != nil || d <= 0 {
				return nil, fmt.Errorf("config %s: build.windowsCI.buildTimeout %q invalid", path, *w.BuildTimeout)
			}
			cfg.Build.WindowsCI.BuildTimeout = d
		}
		if w.GitBashDir != nil {
			cfg.Build.WindowsCI.GitBashDir = *w.GitBashDir
		}
	}
	return cfg, nil
}
