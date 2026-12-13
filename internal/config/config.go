// Package config 加载 pve-ci 本机默认配置（~/.config/pve-ci/default.json）。
// 全部字段必填、拒绝未知键：宁可启动报错也不带默认值跑销毁类操作。
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

type Config struct {
	SSHHost    string `json:"sshHost"`
	SSHUser    string `json:"sshUser"`
	SSHPort    int    `json:"sshPort"`
	Node       string `json:"node"`
	VMID       struct {
		Template int `json:"template"`
		CIStart  int `json:"ciStart"`
		CIEnd    int `json:"ciEnd"`
	} `json:"vmid"`
	Storage struct {
		Thin string `json:"thin"`
		ISO  string `json:"iso"`
	} `json:"storage"`
	Thresholds struct {
		ThinWarn    int `json:"thinWarn"`
		ThinRefuse  int `json:"thinRefuse"`
		ThinStop    int `json:"thinStop"`
		MetaRefuse  int `json:"metaRefuse"`
	} `json:"thresholds"`
	Reuse struct {
		ResultCache      bool `json:"resultCache"`
		MaxCacheAgeHours int  `json:"maxCacheAgeHours"`
		WarmSpare        int  `json:"warmSpare"`
		SpareMaxAgeHours int  `json:"spareMaxAgeHours"`
	} `json:"reuse"`
}

// jsonConfig 用指针区分“缺失”与零值，保证必填校验可命名到字段。
type jsonConfig struct {
	SSHHost    *string `json:"sshHost"`
	SSHUser    *string `json:"sshUser"`
	SSHPort    *int    `json:"sshPort"`
	Node       *string `json:"node"`
	VMID       *struct {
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
	return cfg, nil
}
