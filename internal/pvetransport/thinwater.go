package pvetransport

import (
	"fmt"
	"strconv"
	"strings"
)

// ParseThinWater 解析 lvs 的 data_percent/metadata_percent 两列输出。
// 列分隔随 PVE 版本不同：PVE 8 输出逗号，PVE 9.3.1 实测为空格（带前后留白）。
func ParseThinWater(out string) (data, meta float64, err error) {
	fields := strings.FieldsFunc(strings.TrimSpace(out), func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t'
	})
	if len(fields) != 2 {
		return 0, 0, fmt.Errorf("want 2 columns, got %d", len(fields))
	}
	data, err = strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return 0, 0, fmt.Errorf("data_percent: %w", err)
	}
	meta, err = strconv.ParseFloat(fields[1], 64)
	if err != nil {
		return 0, 0, fmt.Errorf("metadata_percent: %w", err)
	}
	return data, meta, nil
}
