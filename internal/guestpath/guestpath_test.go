package guestpath

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// sharedMatrix 是 Go 谓词与 host wrapper bash 谓词共用的路径矩阵（评审第 4 轮逐项复核）。
// 两侧必须对同一输入给出一致结论：Go 侧 Validate/Normalize，bash 侧 check_guest_ci_path。
var sharedMatrix = []struct {
	in   string
	ok   bool
	norm string // ok 时的规范化结果
}{
	{`C:\ci\logs\ok.log`, true, `C:\ci\logs\ok.log`},
	{`c:/ci/logs/ok.log`, true, `C:\ci\logs\ok.log`},
	{`C:\CI\logs\ok.log`, true, `C:\ci\logs\ok.log`},
	{`C:\ci\logs\a..b.log`, true, `C:\ci\logs\a..b.log`},
	{`C:\ci\logs\a.txt`, true, `C:\ci\logs\a.txt`},
	{`C:\ci\logs\.hidden`, true, `C:\ci\logs\.hidden`},
	{`C:\ci\logs\a+b-1_c.log`, true, `C:\ci\logs\a+b-1_c.log`},
	// 严格 ASCII 白名单（段内 [A-Za-z0-9._+-]）：非 ASCII 段与含空格段一律拒绝，
	// 否则 Go 接受的路径到了 reGuestArg / wrapper 参数元组处会变成另一种错误。
	// 注：这些行不能带前向斜杠——bash 会先命中 "must use backslashes" 而测不到字符白名单。
	{`C:\ci\logs\中文.txt`, false, ""},
	{`C:\ci\logs/ok.log`, true, `C:\ci\logs\ok.log`},
	{`C:\ci\logs\é.txt`, false, ""},
	{`C:\ci\logs\a b.log`, false, ""},
	{`C:\ci\logs\a~b.log`, false, ""},
	{`C:\ci\logs\a:b.log`, false, ""}, // Win32 备用数据流
	{`C:\ci\logs\a%b.log`, false, ""},
	{"C:\\ci\\logs\\a\x80b.log", false, ""},
	{"C:\\ci\\logs\\a\xffb.log", false, ""},
	{"C:\\ci\\logs\\a\x00b.log", false, ""},
	// Unicode 大小写折叠会把非 ASCII 字符折成 ASCII（İ→i、K→k）：校验必须只做 ASCII 折叠，
	// 否则 Go 放行而 wrapper / reGuestArg（按原字节看）拒绝。
	{"C:\\ci\\logs\\İ.txt", false, ""},
	{"C:\\ci\\logs\\\u212a.txt", false, ""},
	{"C:\\ci\\logs\\\u017f.txt", false, ""},
	{"C:\\ci\\İ\\a.log", false, ""},
	{`C:\ci\logs\\a.log`, false, ""},
	{`C:\ci\logs\a\`, false, ""},
	{`C:\ci\`, true, `C:\ci\`},
	{`C:\ci\logs\a.log.`, false, ""},
	{`C:\ci\folder \a.log`, false, ""},
	{`C:\ci\folder.\a.log`, false, ""},
	{`C:\ci\..\Windows\win.ini`, false, ""},
	{`C:\ci\logs\..\a.log`, false, ""},
	{`\\server\share\a.txt`, false, ""},
	{`\\?\C:\ci\a.txt`, false, ""},
	{`\ci\logs\a.txt`, false, ""},
	{`C:\ci\logs\a[1].log`, false, ""},
	{`C:\ci\logs\a*.log`, false, ""},
	{`C:\ci\logs\a?.log`, false, ""},
	{`C:\ci\logs\cost$1.log`, false, ""},
	{`C:\ci\logs\a&b.log`, false, ""},
	{`C:\ci\logs\a;b.log`, false, ""},
	{`C:\ci\logs\a'b.log`, false, ""},
	{"C:\\ci\\logs\\a`b.log", false, ""},
	{`C:\ci\logs\a"b.log`, false, ""},
	{`C:\ci\logs\a|b.log`, false, ""},
	{`C:\ci\logs\a>b.log`, false, ""},
	{`C:\ci\logs\a<b.log`, false, ""},
	{"C:\\ci\\logs\\a\tb.txt", false, ""},
	{"C:\\ci\\logs\\a\nb.txt", false, ""},
	{`C:\ci`, false, ""},
	{``, false, ""},
}

func TestValidateAndNormalizeMatrix(t *testing.T) {
	for _, c := range sharedMatrix {
		err := Validate(c.in)
		if c.ok && err != nil {
			t.Errorf("Validate(%q) = %v, want nil", c.in, err)
		}
		if !c.ok && err == nil {
			t.Errorf("Validate(%q) = nil, want error", c.in)
		}
		norm, nerr := Normalize(c.in)
		if c.ok {
			if nerr != nil || norm != c.norm {
				t.Errorf("Normalize(%q) = (%q, %v), want (%q, nil)", c.in, norm, nerr, c.norm)
			}
		} else if nerr == nil {
			t.Errorf("Normalize(%q) = (%q, nil), want error", c.in, norm)
		}
	}
}

// 宿主 wrapper 的 check_guest_ci_path 必须与 Go 谓词逐项一致：
// Go 接受的输入经 Normalize 后 bash 必接受；Go 拒绝的输入 bash 必拒绝；
// 非规范形式（前向斜杠、大小写变体）bash 一律拒绝（归一化只在 Go 侧做一次）。
func TestBashWrapperParity(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash unavailable")
	}
	src, err := os.ReadFile("../../deploy/pve-host/pve-ci-host")
	if err != nil {
		t.Fatal(err)
	}
	fn := extractBashFunc(t, string(src), "check_guest_ci_path")
	run := func(p string) int {
		// NUL 过不了 exec/env 边界（ssh 参数按 C 字符串传递），bash 变量也存不下 NUL；
		// 而且 bash 的 read 遇到 NUL 是截断行而不是拒绝——若 Go 也放行，wrapper 会读到
		// 另一个被截短的路径。所以 NUL 只能靠 Go 拒绝；这类输入到不了 bash，按“bash 也拒绝”计。
		if strings.ContainsRune(p, 0) {
			return 65
		}
		script := "die() { echo \"$1\" >&2; exit \"${2:-65}\"; }\n" + fn + "\ncheck_guest_ci_path \"$1\"\n"
		cmd := exec.Command("bash", "-c", script, "_", p)
		out, err := cmd.CombinedOutput()
		if err == nil {
			return 0
		}
		if ee, ok := err.(*exec.ExitError); ok {
			if ee.ExitCode() == 65 {
				return 65
			}
		}
		t.Fatalf("bash harness for %q: %v (%s)", p, err, out)
		return -1
	}
	for _, c := range sharedMatrix {
		goOK := Validate(c.in) == nil
		norm := c.in
		if goOK {
			norm = c.norm
		}
		if goOK {
			if code := run(norm); code != 0 {
				t.Errorf("go accepts %q (canonical %q) but bash rejects with %d", c.in, norm, code)
			}
		} else {
			if code := run(c.in); code == 0 {
				t.Errorf("go rejects %q but bash accepts it", c.in)
			}
		}
	}
	for _, nc := range []string{`C:/ci/logs/ok.log`, `C:\CI\logs\ok.log`, `C:\ci\logs/ok.log`} {
		if code := run(nc); code == 0 {
			t.Errorf("bash must reject non-canonical form %q", nc)
		}
	}
}

func extractBashFunc(t *testing.T, src, name string) string {
	t.Helper()
	lines := strings.Split(src, "\n")
	start := -1
	for i, l := range lines {
		if l == name+"() {" {
			start = i
			break
		}
	}
	if start < 0 {
		t.Fatalf("bash function %s not found in wrapper", name)
	}
	for i := start + 1; i < len(lines); i++ {
		if lines[i] == "}" {
			return strings.Join(lines[start:i+1], "\n")
		}
	}
	t.Fatalf("bash function %s not terminated", name)
	return ""
}

// 路径长度必须与传输层单行上限一致（pvetransport maxPayloadLine = 4096）：
// 否则 Go 侧放行、发送时被 readLines 截成另一类错误，wrapper 也无同口径上限。
func TestValidateLengthCap(t *testing.T) {
	// 上限是整条路径 4096 字节（与传输层单行上限一致）：`C:\ci\` 占 5 字节。
	atLimit := `C:\ci\` + strings.Repeat("a", 4096-len(`C:\ci\`))
	if len(atLimit) != 4096 {
		t.Fatalf("fixture length = %d, want 4096", len(atLimit))
	}
	if err := Validate(atLimit); err != nil {
		t.Fatalf("path at the line limit rejected: %v", err)
	}
	overLimit := atLimit + "a"
	if err := Validate(overLimit); err == nil {
		t.Fatal("path one byte over the transport line cap accepted")
	}
	if err := Validate(`C:\ci\` + strings.Repeat("a", 5000)); err == nil {
		t.Fatal("path longer than the transport line cap accepted")
	}
}

// 边界必须在两侧一致：4096 放行、4097 拒绝。
func TestBashWrapperLengthBoundary(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash unavailable")
	}
	src, err := os.ReadFile("../../deploy/pve-host/pve-ci-host")
	if err != nil {
		t.Fatal(err)
	}
	fn := extractBashFunc(t, string(src), "check_guest_ci_path")
	script := "die() { echo \"$1\" >&2; exit \"${2:-65}\"; }\n" + fn + "\ncheck_guest_ci_path \"$1\"\n"
	run := func(p string) int {
		cmd := exec.Command("bash", "-c", script, "_", p)
		out, rerr := cmd.CombinedOutput()
		if rerr == nil {
			return 0
		}
		if ee, ok := rerr.(*exec.ExitError); ok && ee.ExitCode() == 65 {
			return 65
		}
		t.Fatalf("bash harness for %d-byte path: %v (%s)", len(p), rerr, out)
		return -1
	}
	atLimit := `C:\ci\` + strings.Repeat("a", 4096-len(`C:\ci\`))
	if code := run(atLimit); code != 0 {
		t.Errorf("bash rejected the 4096-byte path: exit %d", code)
	}
	if code := run(atLimit + "a"); code != 65 {
		t.Errorf("bash accepted the 4097-byte path: exit %d", code)
	}
}
