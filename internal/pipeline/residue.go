package pipeline

import (
	"fmt"
	"strings"
)

// ThinResidue 在 thin 存储内容（pvesh storage content JSON）里查找指定 vmid 的卷残留。
// 显式卷清单（destroy_issued 记录 / config 解析结果）命中即返回该卷；
// 清单为空或不全时仍按 PVE 的 vm-<vmid>-disk-* 命名兜底——VM 消失后只剩命名可查，
// 空清单不代表存储上没有同 vmid 的孤儿卷（配置无盘、解析缺失、记录丢失都可能让清单为空）。
// 返回命中的标识；无残留返回 ""。
func ThinResidue(content []byte, vmid int, volids []string) string {
	body := string(content)
	for _, v := range volids {
		if v != "" && strings.Contains(body, v) {
			return v
		}
	}
	if vmid > 0 {
		pat := fmt.Sprintf("vm-%d-disk-", vmid)
		if strings.Contains(body, pat) {
			return pat + "*"
		}
	}
	return ""
}
