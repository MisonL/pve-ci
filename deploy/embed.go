// Package deploy 内嵌部署模板：装到 /usr/local/bin 的二进制在仓库外也要能完成
// `pve-ci supervisor install`（它需要 launchd 的 plist 模板）。
// 内嵌副本与磁盘上的 deploy/ 文件必须逐字节一致，由 cmd/pve-ci 的测试固定。
package deploy

import "embed"

//go:embed launchd/dev.pve-ci-supervisor.plist.tmpl
var FS embed.FS
