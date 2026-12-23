package templateverify

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/MisonL/pve-ci/internal/config"
	"github.com/MisonL/pve-ci/internal/paths"
	"github.com/MisonL/pve-ci/internal/pvetransport"
)

// Result 是 template verify 的检查结果集；任何一项 !OK 上层映射 exit 40。
type Result struct {
	Checks []Check `json:"checks"`
}

type Check struct {
	ID     string `json:"id"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

func (r Result) OK() bool {
	for _, c := range r.Checks {
		if !c.OK {
			return false
		}
	}
	return true
}

// Run 断言模板自检全表（v3 §9.2 模板版本与兼容性）。凭据自查产物取自 stateDir/template-build/ 下最新目录。
func Run(ctx context.Context, t pvetransport.Transport, cfg *config.Config) (Result, error) {
	vmid := cfg.VMID.Template
	var res Result
	add := func(id string, ok bool, detail string) {
		res.Checks = append(res.Checks, Check{ID: id, OK: ok, Detail: detail})
	}

	cfgOut, err := t.QmConfig(ctx, vmid)
	if err != nil {
		return res, fmt.Errorf("template verify: read config: %w", err)
	}
	conf := string(cfgOut)

	has := func(prefix string) bool {
		for _, line := range strings.Split(conf, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), prefix) {
				return true
			}
		}
		return false
	}
	value := func(key string) string {
		for _, line := range strings.Split(conf, "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, key+":") {
				return strings.TrimSpace(strings.TrimPrefix(line, key+":"))
			}
		}
		return ""
	}

	add("template", value("template") == "1", "template: "+value("template"))
	add("protection", value("protection") == "1", "protection: "+value("protection"))

	statusOut, err := t.QmStatus(ctx, vmid)
	if err != nil {
		return res, fmt.Errorf("template verify: status: %w", err)
	}
	add("stopped", strings.Contains(string(statusOut), "stopped"), strings.TrimSpace(string(statusOut)))

	// 三卷齐全 + 存储里能看到 base-vm-<id>-* 薄卷
	volKeys := []string{"sata0", "efidisk0", "tpmstate0"}
	missing := []string{}
	for _, k := range volKeys {
		if !has(k + ":") {
			missing = append(missing, k)
		}
	}
	contentJSON, err := t.PveshGet(ctx, pvetransport.PveshPath{Kind: pvetransport.PStorageContent, Storage: cfg.Storage.Thin})
	if err != nil {
		return res, fmt.Errorf("template verify: storage content: %w", err)
	}
	var vols []struct {
		VolID string `json:"volid"`
	}
	if err := json.Unmarshal(contentJSON, &vols); err != nil {
		return res, fmt.Errorf("template verify: parse storage content: %w", err)
	}
	// PVE 转模板时把 vm-<id>-disk-N 重命名为 base-<id>-disk-N（实测 PVE 8，非 base-vm-<id>-）
	basePrefix := fmt.Sprintf("base-%d-", vmid)
	baseCount := 0
	for _, v := range vols {
		if strings.Contains(v.VolID, basePrefix) {
			baseCount++
		}
	}
	baseOK := len(missing) == 0 && baseCount >= len(volKeys)
	add("base-volumes", baseOK, fmt.Sprintf("missing keys=%v, base volumes=%d", missing, baseCount))

	bridge := strings.TrimSpace(cfg.Network.Bridge)
	if bridge == "" {
		bridge = "vmbr0"
	}
	net0 := value("net0")
	add("net0", strings.Contains(net0, "bridge="+bridge), "net0: "+net0)

	agent := value("agent")
	add("agent", agent == "enabled=1" || agent == "1", "agent: "+agent)

	add("no-cdrom", !strings.Contains(conf, "media=cdrom"), "media=cdrom present")

	boot := value("boot")
	add("boot", strings.HasPrefix(boot, "order=sata0"), "boot: "+boot)

	scPath, scOK, scDetail := latestCredSelfcheck()
	add("cred-selfcheck", scOK, scDetail+" ("+scPath+")")

	return res, nil
}

// latestCredSelfcheck 找 template-build/ 下最新目录中的 cred-selfcheck.json 且要求 "ok": true。
func latestCredSelfcheck() (string, bool, string) {
	root := filepath.Join(paths.StateDir(), "template-build")
	entries, err := os.ReadDir(root)
	if err != nil {
		return root, false, "no template-build archive: " + err.Error()
	}
	var newest string
	for _, e := range entries {
		if e.IsDir() && e.Name() > newest {
			newest = e.Name()
		}
	}
	if newest == "" {
		return root, false, "template-build archive empty"
	}
	p := filepath.Join(root, newest, "cred-selfcheck.json")
	b, err := os.ReadFile(p)
	if err != nil {
		return p, false, "cred-selfcheck missing: " + err.Error()
	}
	var sc struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal(b, &sc); err != nil {
		return p, false, "cred-selfcheck unparsable"
	}
	if !sc.OK {
		return p, false, "cred-selfcheck reports NOT ok"
	}
	return p, true, "cred-selfcheck ok"
}
