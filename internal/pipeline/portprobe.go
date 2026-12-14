package pipeline

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
)

// exposedPorts 是 guest 对外必须“连不上”的端口：SMB、RPC 端点映射、RDP。
// 探测在 PVE 宿主上执行（与 guest 同网段）；controller 自身所在网段可能有 SYN 代理，
// 任何端口看起来都通，不能作为观察点。
var exposedPorts = []int{445, 135, 3389}

// trimJSONBOM 去掉 PowerShell Set-Content 在 UTF-8 前写入的 BOM（Go 的 json 不接受）。
func trimJSONBOM(b []byte) []byte {
	return bytes.TrimPrefix(bytes.TrimSpace(b), []byte{0xEF, 0xBB, 0xBF})
}

// guestIPv4 从 prechecks 证据里取 guest 的 IPv4。
func guestIPv4(b []byte) string {
	var ev struct {
		IP string `json:"ip"`
	}
	if err := json.Unmarshal(trimJSONBOM(b), &ev); err != nil {
		return ""
	}
	return strings.TrimSpace(ev.IP)
}

// openPortsFromProbe 解析 SExposureProbe 输出（每行 "<port> OPEN"），只收预期端口。
func openPortsFromProbe(out []byte) []int {
	var open []int
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(strings.TrimSpace(line))
		if len(f) != 2 || f[1] != "OPEN" {
			continue
		}
		p, err := strconv.Atoi(f[0])
		if err != nil {
			continue
		}
		for _, want := range exposedPorts {
			if p == want {
				open = append(open, p)
			}
		}
	}
	return open
}
