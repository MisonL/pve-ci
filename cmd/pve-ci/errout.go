package main

import (
	"fmt"
	"os"

	"github.com/MisonL/pve-ci/internal/archive"
)

// CLI 的错误输出统一走这里并脱敏：本地传输/配置错误会带出内网地址、用户目录等，
// 终端记录、工单和会话转录都会留下原文。stdout 的数据出口由服务端/归档侧脱敏。
func eprintf(format string, args ...any) {
	fmt.Fprint(os.Stderr, string(archive.Redact([]byte(fmt.Sprintf(format, args...)))))
}

func eprintln(args ...any) {
	fmt.Fprint(os.Stderr, string(archive.Redact([]byte(fmt.Sprintln(args...)))))
}

func eprint(args ...any) {
	fmt.Fprint(os.Stderr, string(archive.Redact([]byte(fmt.Sprint(args...)))))
}
