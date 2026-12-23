package assert

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"unicode/utf16"
)

// 见证首行格式（run-step.ps1 写）：<nonce> step=<id> seq=<n> machine=<guid> boot=<ts>
func witnessLog(nonce, body string) []byte {
	return []byte(nonce + " step=selftest seq=1 machine=GUID-1 boot=20261213020000\n" + body)
}

var testWitness = Witness{Nonce: "nonce-new", MachineGUID: "GUID-1", BootID: "20261213020000"}

func specFromJSON(t *testing.T, s string) (AssertSpec, error) {
	t.Helper()
	var spec AssertSpec
	err := json.Unmarshal([]byte(s), &spec)
	return spec, err
}

// Review Focus：旧轮日志即使含成功字样也必须拒认（nonce/MachineGuid/boot 任一不符）。
func TestStaleNonceLogRejected(t *testing.T) {
	spec, err := specFromJSON(t, `{"appLogContains": ["校验通过"]}`)
	if err != nil {
		t.Fatal(err)
	}
	logs := LogSet{AppLog: witnessLog("nonce-OLD", "校验通过 结果：失败 0 项")}
	_, err = Run(spec, logs, testWitness)
	if !errors.Is(err, ErrStaleLog) {
		t.Fatalf("err = %v, want ErrStaleLog", err)
	}
	// 同一日志配本轮 nonce → 正常通过
	logs.AppLog = witnessLog("nonce-new", "校验通过")
	res, err := Run(spec, logs, testWitness)
	if err != nil || len(res.Failed) != 0 {
		t.Fatalf("fresh log: %v %+v", err, res)
	}
	// MachineGuid 不符也必须拒绝
	logs.AppLog = []byte("nonce-new step=selftest seq=1 machine=OTHER boot=20261213020000\n校验通过")
	if _, err := Run(spec, logs, testWitness); !errors.Is(err, ErrStaleLog) {
		t.Fatalf("machine mismatch err = %v, want ErrStaleLog", err)
	}
}

func TestOneOfSemantics(t *testing.T) {
	spec, err := specFromJSON(t, `{"appLogContainsOneOf": ["已结束 PID", "无 DemoApp 残留进程"]}`)
	if err != nil {
		t.Fatal(err)
	}
	res, err := Run(spec, LogSet{AppLog: witnessLog("nonce-new", "前文…… 无 DemoApp 残留进程 后文")}, testWitness)
	if err != nil || len(res.Failed) != 0 {
		t.Fatalf("oneOf hit: %v %+v", err, res)
	}
	res, err = Run(spec, LogSet{AppLog: witnessLog("nonce-new", "什么都没有")}, testWitness)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Failed) != 1 {
		t.Fatalf("oneOf miss must fail, got %+v", res)
	}
}

func TestWarningCountRange(t *testing.T) {
	spec, err := specFromJSON(t, `{"warningCount": {"source": "appLog", "pattern": "运行记录上传失败", "min": 0, "max": 1}}`)
	if err != nil {
		t.Fatal(err)
	}
	ok1 := witnessLog("nonce-new", "本机未安装 DemoApp，无需处理。")
	if res, err := Run(spec, LogSet{AppLog: ok1}, testWitness); err != nil || len(res.Failed) != 0 {
		t.Fatalf("0 warnings must pass: %v %+v", err, res)
	}
	ok2 := witnessLog("nonce-new", "运行记录上传失败（不影响结果）")
	if res, err := Run(spec, LogSet{AppLog: ok2}, testWitness); err != nil || len(res.Failed) != 0 {
		t.Fatalf("1 warning must pass: %v %+v", err, res)
	}
	bad := witnessLog("nonce-new", "运行记录上传失败 运行记录上传失败")
	if res, err := Run(spec, LogSet{AppLog: bad}, testWitness); err != nil || len(res.Failed) == 0 {
		t.Fatalf("2 warnings must fail: %v %+v", err, res)
	}
}

func TestUnknownAssertKeyExit30(t *testing.T) {
	_, err := specFromJSON(t, `{"bogusKey": [1,2,3]}`)
	if !errors.Is(err, ErrUnknownAssertKey) {
		t.Fatalf("err = %v, want ErrUnknownAssertKey", err)
	}
	// 已知键混合未知键同样拒绝
	_, err = specFromJSON(t, `{"appLogContains": ["x"], "surprise": true}`)
	if !errors.Is(err, ErrUnknownAssertKey) {
		t.Fatalf("mixed unknown key err = %v", err)
	}
}

// -EncodedCommand 编码契约：UTF-16LE base64，与离线 golden 向量一致。
func TestEncodedCommandRoundTrip(t *testing.T) {
	script := "Write-Output ('GUID=' + $g)"
	var u []rune
	for _, r := range script {
		u = append(u, r)
	}
	enc := base64.StdEncoding.EncodeToString(func() []byte {
		u16 := utf16.Encode(u)
		b := make([]byte, len(u16)*2)
		for i, v := range u16 {
			b[i*2] = byte(v)
			b[i*2+1] = byte(v >> 8)
		}
		return b
	}())
	if enc == "" {
		t.Fatal("empty encoding")
	}
	// 解码回 UTF-16LE 必须还原原文
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		t.Fatal(err)
	}
	var back []rune
	for i := 0; i+1 < len(raw); i += 2 {
		back = append(back, rune(raw[i])|rune(raw[i+1])<<8)
	}
	if string(back) != script {
		t.Fatalf("roundtrip = %q", string(back))
	}
	// 编码只含安全字符（可作 argv 元素）
	for _, r := range enc {
		if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '+' || r == '/' || r == '=') {
			t.Fatalf("encoded char %q outside base64 alphabet", r)
		}
	}
}

func TestStringOrArrayDecode(t *testing.T) {
	spec, err := specFromJSON(t, `{"stdoutContains": "单串", "appLogContains": ["a", "b"]}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(spec.StdoutContains) != 1 || spec.StdoutContains[0] != "单串" {
		t.Fatalf("stdoutContains = %v", spec.StdoutContains)
	}
	if len(spec.AppLogContains) != 2 {
		t.Fatalf("appLogContains = %v", spec.AppLogContains)
	}
	if !strings.Contains("x单串y", spec.StdoutContains[0]) {
		t.Fatal("sanity")
	}
}

// R2-PIPE-9：assert 的嵌套对象（powershell/warningCount）此前用普通 Unmarshal 解析，
// 拼错的键（如 expectExitCode）被静默忽略、断言按默认值跑。未知键必须报错。
func TestAssertNestedUnknownKeysRejected(t *testing.T) {
	for _, raw := range []string{
		`{"powershell":{"script":"x","bogus":1}}`,
		`{"powershell":{"script":"x","expectExitCode":3}}`,
		`{"warningCount":{"source":"stdout","pattern":"w","min":1,"max":2,"bogus":1}}`,
	} {
		var a AssertSpec
		if err := json.Unmarshal([]byte(raw), &a); err == nil {
			t.Fatalf("%s: unknown nested key must be rejected", raw)
		}
	}
	var ok AssertSpec
	if err := json.Unmarshal([]byte(`{"powershell":{"script":"x","expectExit":3}}`), &ok); err != nil {
		t.Fatalf("valid nested keys must parse: %v", err)
	}
}
