package prodpath

import "testing"

// WIN-P2-5：stage.from 此前只在配置层查「绝对路径 + .. 段」，比构建后端的产物名谓词宽
// 得多：反斜杠、%、尾随点/空格、控制字符、盘符都能通过配置，直到组装 ISO 或远端构建
// 之后才失败，并被归成可重试的 infra_failed —— 一个确定性配置错误被按预算反复重试。
// 谓词收敛到本包一份，ciproj 与 buildbackend 都指过来（单一事实来源）。
func TestValidStageSourceRejectsNamesTheBackendsCannotUse(t *testing.T) {
	rejected := []string{
		"",
		"/abs/app.exe",
		"bin/../app.exe",
		"bin/./app.exe",
		"bin//app.exe",
		"./bin/app.exe",
		`bin\app.exe`,
		`..\app.exe`,
		"C:app.exe",
		"C:/win/app.exe",
		"bin/%TEMP%.exe",
		"bin/app.exe ",
		"bin/app.exe.",
		"bin/app. ",
		"bin/ap\tp.exe",
		"bin/a\x00b.exe",
		"bin/a<p>.exe",
		"bin/a|b.exe",
		"bin/a*b.exe",
		"bin/a?b.exe",
		`bin/a"b.exe`,
		"bin/a:b.exe",
	}
	for _, from := range rejected {
		if err := ValidateRepoRel(from); err == nil {
			t.Errorf("stage.from %q must be rejected at config time", from)
		}
	}
	// 这些是构建后端确实支持的形状：谓词收紧不能把它们一起拒了（Windows 上 `..foo.dll`
	// 是合法文件名，$ 与反引号在产物名里也真实存在）。
	for _, from := range []string{"bin/app.exe", "..foo.exe", "bin/my app.exe",
		"bin/$(x).exe", "bin/a`b.exe", "fixture/fx64.reg", "..hidden/readme"} {
		if err := ValidateRepoRel(from); err != nil {
			t.Errorf("stage.from %q must be accepted: %v", from, err)
		}
	}
}
