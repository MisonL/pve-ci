package pvetransport

import (
	"fmt"
	"strings"
	"testing"
)

// run id 的语法只有一份出处（schema.runIDRE）：服务端 mint 的后缀是 8 个 hex 字符
// （worker/queue.go randHexFn(4)），CLI mint 的是 4 个字符。transport 这层若写死 {4}，
// 服务端 id 一旦流到 ISO 名 / volid / 宿主路径的校验里就会被误拒。
func TestValidRunIDAcceptsBothMintedShapes(t *testing.T) {
	for _, ok := range []string{
		"20261213T023000-demoapp-e5f6",     // CLI：4 字符 nonce
		"20261213T023000-demoapp-e5f6a7b8", // server：8 hex 随机后缀
	} {
		if err := ValidRunID(ok); err != nil {
			t.Errorf("ValidRunID(%q) = %v, want accept", ok, err)
		}
	}
	for _, bad := range []string{
		"20261213T023000-demoapp-e5f6a7b8c9d0",                          // 超长后缀
		"20261213T02300-demoapp-e5f6",                                   // 时间戳短一位
		"20261213T023000-demoapp-e5f",                                   // 后缀短一位
		"20261213T023000-demo!pp-e5f6",                                  // 非法字符
		fmt.Sprintf("20261213T023000-%s-e5f6", strings.Repeat("a", 65)), // slug 段超过 64
	} {
		if err := ValidRunID(bad); err == nil {
			t.Errorf("ValidRunID(%q) accepted, want reject", bad)
		}
	}
}
