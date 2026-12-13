// Package version 由 Makefile 经 ldflags 注入 Version；ContractVersion 是 skill/CLI 契约自检位。
package version

var Version = "dev"

const ContractVersion = "1"
