package client

import (
	"strings"
	"testing"
)

// 响应超过上限时必须显式报错：此前 LimitReader 静默截断，截断的 JSON 以
// "unexpected end of JSON" 报出去，误导排障。
func TestReadCappedRejectsOversize(t *testing.T) {
	if _, err := readCapped(strings.NewReader(strings.Repeat("x", 11)), 10); err == nil {
		t.Fatal("oversize body must error")
	}
	b, err := readCapped(strings.NewReader(strings.Repeat("x", 10)), 10)
	if err != nil || len(b) != 10 {
		t.Fatalf("exact-size body: %d %v", len(b), err)
	}
}
