// 水位连续门禁（spec D5）：每步前、重试前、spare 预建前、teardown 后各测一次。
// 分级：data<70 ok；70-80 warn（放行+告警）；80-90 refuse（停止新建 VM，含重试/spare）；
// ≥90 或 meta≥50 stop（本轮中止）。
package pipeline

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"example.local/pve-ci/internal/pvetransport"
)

// waterState 返回 ok|warn|refuse|stop 与原始百分比文本。
func waterState(pct string, warn, refuse, stop, metaRefuse int) (string, string) {
	parts := strings.Split(strings.TrimSpace(pct), ",")
	if len(parts) != 2 {
		return "refuse", "unparsable lvs output: " + pct
	}
	data, err1 := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
	meta, err2 := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
	if err1 != nil || err2 != nil {
		return "refuse", "bad percentages: " + pct
	}
	switch {
	case meta >= float64(metaRefuse):
		return "stop", fmt.Sprintf("meta %.2f%% >= %d%%", meta, metaRefuse)
	case data >= float64(stop):
		return "stop", fmt.Sprintf("data %.2f%% >= stop %d%%", data, stop)
	case data >= float64(refuse):
		return "refuse", fmt.Sprintf("data %.2f%% >= refuse %d%%", data, refuse)
	case data >= float64(warn):
		return "warn", fmt.Sprintf("data %.2f%% >= warn %d%%", data, warn)
	}
	return "ok", ""
}

// probeWater 取当前水位；失败按 refuse（fail-closed，不新建）。
func probeWater(ctx context.Context, d Deps) (string, string) {
	out, err := d.T.HostSh(ctx, pvetransport.SProbeThinWater, nil)
	if err != nil {
		return "refuse", "probe error: " + err.Error()
	}
	return waterState(string(out), d.Cfg.Thresholds.ThinWarn, d.Cfg.Thresholds.ThinRefuse, d.Cfg.Thresholds.ThinStop, d.Cfg.Thresholds.MetaRefuse)
}
