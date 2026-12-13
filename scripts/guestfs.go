// Package scripts 只做嵌入：guest 脚本随二进制发布（scripts/guest/*.ps1，UTF-8 BOM）。
package scripts

import "embed"

//go:embed guest/*.ps1
var FS embed.FS
