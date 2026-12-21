// Package web 是 pve-ci server 的内嵌只读 UI 资源。
package web

import "embed"

//go:embed index.html login.html static/app.css
var FS embed.FS
