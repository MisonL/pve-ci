package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/MisonL/pve-ci/internal/pvetransport"
)

// storageVol 只取 volid：storage content 里其余字段与残留判定无关。
type storageVol struct {
	VolID string `json:"volid"`
}

// parseVolIDs 解析 pvesh storage content 的 volid 列表。
// 解析失败必须报错——不能让调用方把「读不懂的响应」当成「没有残留」。
func parseVolIDs(content []byte) ([]string, error) {
	var vols []storageVol
	if err := json.Unmarshal(content, &vols); err != nil {
		return nil, fmt.Errorf("parse storage content: %w", err)
	}
	out := make([]string, 0, len(vols))
	for _, v := range vols {
		out = append(out, v.VolID)
	}
	return out, nil
}

// vmidVolRe 匹配 PVE 按 VM 命名的磁盘卷：块存储 vm-<vmid>-disk-<digits>，
// 目录型存储 <vmid>/vm-<vmid>-disk-<digits>.qcow2（raw 同理）。须整段命中到末尾，
// vm-912-disk-0-import 这类派生名不算，避免子串假阳性。
func vmidVolRe(vmid int) *regexp.Regexp {
	return regexp.MustCompile(fmt.Sprintf(`(^|:)(?:[0-9]+/)?vm-%d-disk-[0-9]+(?:\.(?:qcow2|raw))?$`, vmid))
}

// ThinResidue 在一份 storage content JSON 里查找指定 vmid 的卷残留。
// 显式卷清单（destroy_issued 记录 / config 解析结果）按 volid 精确相等命中；
// 清单为空或不全时按 vm-<vmid>-disk-<digits> 命名兜底——VM 消失后只剩命名可查，
// 空清单不代表存储上没有同 vmid 的孤儿卷（配置无盘、解析缺失、记录丢失都可能让清单为空）。
// content 解析失败返回哨兵值（视为残留），绝不把「读不懂」当「干净」。
// 返回命中的标识；无残留返回 ""。
func ThinResidue(content []byte, vmid int, volids []string) string {
	list, err := parseVolIDs(content)
	if err != nil {
		return "unparseable-storage-content"
	}
	want := make(map[string]bool, len(volids))
	for _, v := range volids {
		if v != "" {
			want[v] = true
		}
	}
	re := vmidVolRe(vmid)
	for _, v := range list {
		if want[v] {
			return v
		}
		if vmid > 0 && re.MatchString(v) {
			return v
		}
	}
	return ""
}

// ResidueProof 核对该 VM 的磁盘卷在所有相关存储上都不存在。
// 只查 thin 存储会漏掉落在别的存储上的卷（storage 被改过 / 模板指定），
// 所以对 volid 前缀 != thin 的条目逐个查其所在存储；volid 缺存储前缀、
// 任一存储查询失败都按「未证实」返回错误。命中残留返回 "residue:<volid>"。
func ResidueProof(ctx context.Context, t pvetransport.Transport, thin string, vmid int, volids []string) error {
	if thin == "" {
		return fmt.Errorf("thin storage not configured for residue check")
	}
	storages := map[string]bool{thin: true}
	for _, v := range volids {
		i := strings.Index(v, ":")
		if i <= 0 || i == len(v)-1 {
			return fmt.Errorf("residue-check: unparseable volid %q", v)
		}
		storages[v[:i]] = true
	}
	for s := range storages {
		content, err := t.PveshGet(ctx, pvetransport.PveshPath{Kind: pvetransport.PStorageContent, Storage: s})
		if err != nil {
			return fmt.Errorf("residue-check %s: %w", s, err)
		}
		if r := ThinResidue(content, vmid, volids); r != "" {
			return fmt.Errorf("residue:%s", r)
		}
	}
	return nil
}
