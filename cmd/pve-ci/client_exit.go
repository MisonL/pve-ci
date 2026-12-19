package main

import (
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"

	"github.com/MisonL/pve-ci/internal/auth"
	"github.com/MisonL/pve-ci/internal/client"
	"github.com/MisonL/pve-ci/internal/cliexit"
)

// serverErrorExit 把服务端/权限错误映射到退出码。
//
// skill references/errors.md 的口径：30 = 参数/配置/权限校验失败（按 stderr 处置，
// 不应重试）；20 = infra（预算内可重试）。
// 此前所有服务端错误一律 20：缺 --project、角色拼错、资源不存在、无权限这些
// 永久性失败被当成可重试故障，agent 按 errors.md 会反复重投。
//
// 4xx（408/429 除外）= 请求本身不对，重试不会变好 → 30；
// 408/429、5xx 与网络错误 → 20。
func serverErrorExit(err error) int {
	var cerr *client.Error
	if errors.As(err, &cerr) {
		switch cerr.Status {
		case http.StatusRequestTimeout, http.StatusTooManyRequests:
			return cliexit.Infra
		}
		if cerr.Status >= 400 && cerr.Status < 500 {
			return cliexit.SchemaInvalid
		}
	}
	if errors.Is(err, auth.ErrForbidden) {
		return cliexit.SchemaInvalid
	}
	return cliexit.Infra
}

// rejectPositional 拒绝多余的位置参数。命令的输入只走旗标：位置参数被静默忽略时
// 用户会以为提交了自己的文件——实测 `snapshot upload ... /tmp/other.tar` 会丢掉
// 位置参数、改传 stdin（空 body）并打印成功。
func rejectPositional(fs *flag.FlagSet) bool {
	if fs.NArg() == 0 {
		return false
	}
	fmt.Fprintf(os.Stderr, "%s: 不接受位置参数 %q（输入请用旗标）\n", fs.Name(), fs.Arg(0))
	return true
}
