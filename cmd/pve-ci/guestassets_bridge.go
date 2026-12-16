package main

import "github.com/MisonL/pve-ci/internal/guestassets"

// guestassetsSHA 暴露脚本摘要集给身份计算（避免 cmd 直接依赖 embed 细节）。
func guestassetsSHA() (map[string]string, error) { return guestassets.SHA256Set() }
