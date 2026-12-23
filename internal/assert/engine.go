// 断言引擎：日志首行见证（nonce/MachineGuid/bootId）是入口条件——不匹配=日志不属于本轮，
// 返回 ErrStaleLog（上层按 infra/aborted 分诊，绝不判 test_failed，也绝不判绿）。
// assert 键闭集：stdoutContains/stdoutNotContains/appLogContains/appLogNotContains/
// appLogContainsOneOf/warningCount/fileExists/fileAbsent/powershell/recordProbe；未知键 ErrUnknownAssertKey（exit 30）。
package assert

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

var (
	ErrStaleLog         = errors.New("log not from this run")
	ErrUnknownAssertKey = errors.New("unknown assert key")
)

type Witness struct {
	Nonce       string
	MachineGUID string
	BootID      string
	StepID      string // 非空时校验日志首行 step=<id>（防共用 LogPath 的跨步串味）
}

type LogSet struct {
	Stdout []byte
	AppLog []byte
	Files  map[string][]byte
}

type WarningCount struct {
	Source  string `json:"source"`
	Pattern string `json:"pattern"`
	Min     int    `json:"min"`
	Max     int    `json:"max"`
}

type PSSpec struct {
	Script     string `json:"script"`
	ExpectExit int    `json:"expectExit"`
}

type AssertSpec struct {
	StdoutContains      []string
	StdoutNotContains   []string
	AppLogContains      []string
	AppLogNotContains   []string
	AppLogContainsOneOf []string
	WarningCount        *WarningCount
	FileExists          []string
	FileAbsent          []string
	Powershell          *PSSpec
	RecordProbe         string
}

// decodeStrict 与顶层 ci.json 解析同口径：嵌套对象里的未知字段也要报错，
// 否则拼错的键（如 expectExitCode）会被静默忽略、断言按默认值跑。
func decodeStrict(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

func strOrArr(raw json.RawMessage) ([]string, error) {
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		return []string{single}, nil
	}
	var arr []string
	if err := json.Unmarshal(raw, &arr); err == nil {
		return arr, nil
	}
	return nil, errors.New("value must be string or []string")
}

func (a *AssertSpec) UnmarshalJSON(b []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	for k, v := range raw {
		var err error
		switch k {
		case "stdoutContains":
			a.StdoutContains, err = strOrArr(v)
		case "stdoutNotContains":
			a.StdoutNotContains, err = strOrArr(v)
		case "appLogContains":
			a.AppLogContains, err = strOrArr(v)
		case "appLogNotContains":
			a.AppLogNotContains, err = strOrArr(v)
		case "appLogContainsOneOf":
			a.AppLogContainsOneOf, err = strOrArr(v)
		case "warningCount":
			a.WarningCount = &WarningCount{}
			err = decodeStrict(v, a.WarningCount)
		case "fileExists":
			a.FileExists, err = strOrArr(v)
		case "fileAbsent":
			a.FileAbsent, err = strOrArr(v)
		case "powershell":
			a.Powershell = &PSSpec{}
			err = decodeStrict(v, a.Powershell)
		case "recordProbe":
			err = json.Unmarshal(v, &a.RecordProbe)
		default:
			return fmt.Errorf("%w: %q", ErrUnknownAssertKey, k)
		}
		if err != nil {
			return fmt.Errorf("assert key %q: %w", k, err)
		}
	}
	return nil
}

type WitnessHeader struct {
	Nonce       string
	StepID      string
	Seq         int
	MachineGUID string
	BootID      string
}

func ParseWitnessHeader(firstLine []byte) (WitnessHeader, bool) {
	fields := strings.Fields(strings.TrimSpace(string(firstLine)))
	if len(fields) < 5 {
		return WitnessHeader{}, false
	}
	h := WitnessHeader{Nonce: fields[0]}
	for _, f := range fields[1:] {
		switch {
		case strings.HasPrefix(f, "step="):
			h.StepID = strings.TrimPrefix(f, "step=")
		case strings.HasPrefix(f, "seq="):
			h.Seq, _ = strconv.Atoi(strings.TrimPrefix(f, "seq="))
		case strings.HasPrefix(f, "machine="):
			h.MachineGUID = strings.TrimPrefix(f, "machine=")
		case strings.HasPrefix(f, "boot="):
			h.BootID = strings.TrimPrefix(f, "boot=")
		}
	}
	return h, h.MachineGUID != "" && h.BootID != ""
}

func firstLine(b []byte) []byte {
	if i := bytes.IndexByte(b, '\n'); i >= 0 {
		return b[:i]
	}
	return b
}

func checkStreamWitness(stream []byte, w Witness, source string) error {
	// PS 5.1 日志带 UTF-8 BOM；controller 读回层统一剥离（v1 读回层规则沿用，v3 §16.4）
	if bytes.HasPrefix(stream, []byte{0xEF, 0xBB, 0xBF}) {
		stream = stream[3:]
	}
	h, ok := ParseWitnessHeader(firstLine(stream))
	if !ok {
		return fmt.Errorf("%w: %s missing witness header", ErrStaleLog, source)
	}
	if h.Nonce != w.Nonce || h.MachineGUID != w.MachineGUID || h.BootID != w.BootID {
		return fmt.Errorf("%w: %s witness mismatch (nonce=%q machine=%q boot=%q)", ErrStaleLog, source, h.Nonce, h.MachineGUID, h.BootID)
	}
	if w.StepID != "" && h.StepID != w.StepID {
		return fmt.Errorf("%w: %s step id %q != expected %q (log crossed steps)", ErrStaleLog, source, h.StepID, w.StepID)
	}
	return nil
}

type Result struct {
	AssertsPassed int      `json:"assertsPassed"`
	Failed        []string `json:"failed,omitempty"`
}

func containsAll(hay []byte, needles []string) (missing []string) {
	for _, n := range needles {
		if !bytes.Contains(hay, []byte(n)) {
			missing = append(missing, n)
		}
	}
	return missing
}

// Run 先验见证，再评估断言闭集。recordProbe 只作证据，不参与判定。
func Run(spec AssertSpec, logs LogSet, w Witness) (Result, error) {
	if len(logs.AppLog) > 0 {
		if err := checkStreamWitness(logs.AppLog, w, "appLog"); err != nil {
			return Result{}, err
		}
	}
	if len(logs.Stdout) > 0 {
		if err := checkStreamWitness(logs.Stdout, w, "stdout"); err != nil {
			return Result{}, err
		}
	}
	// 探测错误必须上浮（infra），不得让 fileAbsent 方向假绿
	for _, f := range append(append([]string{}, spec.FileExists...), spec.FileAbsent...) {
		if _, bad := logs.Files["probe-error:"+f]; bad {
			return Result{}, fmt.Errorf("file probe failed for %s (infra)", f)
		}
	}
	var res Result
	pass := func(cond bool, desc string) {
		if cond {
			res.AssertsPassed++
		} else {
			res.Failed = append(res.Failed, desc)
		}
	}
	if miss := containsAll(logs.Stdout, spec.StdoutContains); len(miss) == 0 {
		pass(true, "")
	} else {
		pass(false, fmt.Sprintf("stdout missing %v", miss))
	}
	for _, n := range spec.StdoutNotContains {
		pass(!bytes.Contains(logs.Stdout, []byte(n)), fmt.Sprintf("stdout contains forbidden %q", n))
	}
	if miss := containsAll(logs.AppLog, spec.AppLogContains); len(miss) == 0 {
		pass(true, "")
	} else {
		pass(false, fmt.Sprintf("appLog missing %v", miss))
	}
	for _, n := range spec.AppLogNotContains {
		pass(!bytes.Contains(logs.AppLog, []byte(n)), fmt.Sprintf("appLog contains forbidden %q", n))
	}
	if len(spec.AppLogContainsOneOf) > 0 {
		hit := false
		for _, n := range spec.AppLogContainsOneOf {
			if bytes.Contains(logs.AppLog, []byte(n)) {
				hit = true
				break
			}
		}
		pass(hit, fmt.Sprintf("appLog contains none of %v", spec.AppLogContainsOneOf))
	}
	if wc := spec.WarningCount; wc != nil {
		var src []byte
		switch wc.Source {
		case "appLog":
			src = logs.AppLog
		case "stdout":
			src = logs.Stdout
		default:
			pass(false, fmt.Sprintf("warningCount bad source %q", wc.Source))
			src = nil
		}
		if src != nil {
			n := bytes.Count(src, []byte(wc.Pattern))
			pass(n >= wc.Min && n <= wc.Max, fmt.Sprintf("warningCount %d outside [%d,%d]", n, wc.Min, wc.Max))
		}
	}
	for _, f := range spec.FileExists {
		_, ok := logs.Files[f]
		pass(ok, fmt.Sprintf("fileExists %s", f))
	}
	for _, f := range spec.FileAbsent {
		_, ok := logs.Files[f]
		pass(!ok, fmt.Sprintf("fileAbsent %s", f))
	}
	if ps := spec.Powershell; ps != nil {
		if _, bad := logs.Files["ps-error:"+ps.Script]; bad {
			return Result{}, fmt.Errorf("powershell assertion %s transport error (infra)", ps.Script)
		}
		v, ok := logs.Files["psresult:"+ps.Script]
		if !ok {
			pass(false, fmt.Sprintf("powershell %s: no result", ps.Script))
		} else {
			code, _ := strconv.Atoi(strings.TrimSpace(string(v)))
			pass(code == ps.ExpectExit, fmt.Sprintf("powershell %s exit %d want %d", ps.Script, code, ps.ExpectExit))
		}
	}
	return res, nil
}
