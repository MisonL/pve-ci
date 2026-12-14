package pipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"strconv"
	"strings"
	"time"
)

// exposedPorts 是 controller 侧必须“连不上”的端口：SMB、RPC 端点映射、RDP。
// guest 内部自连会绕过 Windows 防火墙（含本机地址），只有从外部探测才能证明网络侧无入口。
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

// probeReachablePorts 从 controller 侧 TCP 探测，返回连通的端口。
func probeReachablePorts(ctx context.Context, host string, ports []int, timeout time.Duration) []int {
	var reachable []int
	d := net.Dialer{Timeout: timeout}
	for _, p := range ports {
		addr := net.JoinHostPort(host, strconv.Itoa(p))
		c, err := d.DialContext(ctx, "tcp", addr)
		if err != nil {
			continue
		}
		_ = c.Close()
		reachable = append(reachable, p)
	}
	return reachable
}
