package main

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

// TestMain 给整个包一个隔离的 HOME。本包的动词会读 `~/.config/pve-ci/client.json`（server
// 会话）与 `~/.local/state/pve-ci/`（v1 ledger/state），开发机上真实登录过 server 时，没显式
// 设 HOME 的用例就把开发机的会话和账本当输入：同一份测试在 CI 上绿、在开发者机器上红，
// 或者更糟——静默读到陈旧 ledger 却判成通过。用例要自己的 HOME 时照常 t.Setenv 覆盖即可。
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "pve-ci-test-home-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "TestMain: 建临时 HOME 失败:", err)
		os.Exit(1)
	}
	os.Setenv("HOME", home)
	for _, k := range []string{"PVE_CI_SERVER", "PVE_CI_TOKEN", "PVE_CI_CACERT", "PVE_CI_STATE_DIR"} {
		os.Unsetenv(k)
	}
	code := m.Run()
	// 只删自己刚建的那个前缀目录，避免任何路径误伤。
	if strings.Contains(home, "pve-ci-test-home-") {
		_ = os.RemoveAll(home)
	}
	os.Exit(code)
}
