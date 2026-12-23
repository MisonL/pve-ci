// Package assert：Mac 侧构建守卫（ci.json buildGuards 闭集；守卫失败按 v3 §6.4 / §25.5 判 build_failed 不重试）。
// 未知 guard 类型返回错误（上层映射 exit 30）；stringsContains 的每个 pattern 是独立断言。
package assert

import (
	"bytes"
	"crypto/sha256"
	"debug/pe"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

type TextRef struct {
	File  string `json:"file"`
	Regex string `json:"regex"`
}

type GuardSpec struct {
	Type string `json:"type"`
	// Root 指定守卫在哪个树上求值：""/"products" = 构建产物（默认），"source" = 源码快照。
	// 默认产物根防止源码快照里的同名旧文件替产物通过守卫。
	Root     string   `json:"root,omitempty"`
	Paths    []string `json:"paths,omitempty"`
	Manifest string   `json:"manifest,omitempty"`
	File     string   `json:"file,omitempty"`
	Patterns []string `json:"patterns,omitempty"`
	A        TextRef  `json:"a,omitempty"`
	B        TextRef  `json:"b,omitempty"`
	Expect   int      `json:"expect,omitempty"`
}

func safeJoin(repoDir, rel string) (string, error) {
	if filepath.IsAbs(rel) {
		return "", fmt.Errorf("guard path %q must be relative", rel)
	}
	p := filepath.Join(repoDir, rel)
	back, err := filepath.Rel(repoDir, p)
	// 只有「正好是 ..」或以「../」开头才是越界。HasPrefix(back, "..") 会把仓库里的
	// `..foo.exe`、`..bar/` 这类合法文件名一并误拒（Windows 上这类名字很常见）。
	if err != nil || back == ".." || strings.HasPrefix(back, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("guard path %q escapes repo", rel)
	}
	return p, nil
}

// shasumLineRE 是 `shasum -c` / `sha256sum` 的行格式：摘要、一个空格、模式标记
// （文本是空格、二进制是 *）、其后整行都是文件名。用 strings.Fields 解析会把含空格
// 的文件名拆成三段并误判「坏行」，也把二进制标记当成文件名的一部分。
var shasumLineRE = regexp.MustCompile(`^([0-9a-fA-F]{64}) ([ *])(.+)$`)

func Check(spec GuardSpec, repoDir string) error {
	switch spec.Type {
	case "filesExist":
		var missing []string
		for _, rel := range spec.Paths {
			p, err := safeJoin(repoDir, rel)
			if err != nil {
				return err
			}
			if _, err := os.Stat(p); err != nil {
				missing = append(missing, rel)
			}
		}
		if len(missing) > 0 {
			return fmt.Errorf("filesExist: missing %v", missing)
		}
		return nil
	case "shasumCheck":
		p, err := safeJoin(repoDir, spec.Manifest)
		if err != nil {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return fmt.Errorf("shasumCheck: %w", err)
		}
		// 与 `cd <manifest dir> && shasum -c` 一致：manifest 内的相对路径先按 manifest 所在目录解析；
		// 该处不存在时再按仓库根解析（兼容写成 repo 相对路径的 manifest）。
		manifestDir := filepath.Dir(p)
		for _, line := range strings.Split(string(b), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			m := shasumLineRE.FindStringSubmatch(line)
			if m == nil {
				return fmt.Errorf("shasumCheck: bad manifest line %q", line)
			}
			want := strings.ToLower(m[1])
			rel := m[3]
			fp, err := safeJoin(manifestDir, rel)
			if err != nil {
				return err
			}
			if _, statErr := os.Stat(fp); statErr != nil {
				if fp, err = safeJoin(repoDir, rel); err != nil {
					return err
				}
			}
			data, err := os.ReadFile(fp)
			if err != nil {
				return fmt.Errorf("shasumCheck: read %s: %w", rel, err)
			}
			got := sha256.Sum256(data)
			if hex.EncodeToString(got[:]) != want {
				return fmt.Errorf("shasumCheck: %s does not match manifest", rel)
			}
		}
		return nil
	case "stringsContains":
		p, err := safeJoin(repoDir, spec.File)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return fmt.Errorf("stringsContains: %w", err)
		}
		for _, pat := range spec.Patterns {
			if !bytes.Contains(data, []byte(pat)) {
				return fmt.Errorf("stringsContains: %s missing pattern %q", spec.File, pat)
			}
		}
		return nil
	case "textEqualAcross":
		va, err := extract(repoDir, spec.A)
		if err != nil {
			return err
		}
		vb, err := extract(repoDir, spec.B)
		if err != nil {
			return err
		}
		if va != vb {
			return fmt.Errorf("textEqualAcross: %s=%q != %s=%q", spec.A.File, va, spec.B.File, vb)
		}
		return nil
	case "peSubsystem":
		p, err := safeJoin(repoDir, spec.File)
		if err != nil {
			return err
		}
		f, err := pe.Open(p)
		if err != nil {
			return fmt.Errorf("peSubsystem: %w", err)
		}
		defer f.Close()
		var subsystem uint16
		switch oh := f.OptionalHeader.(type) {
		case *pe.OptionalHeader64:
			subsystem = oh.Subsystem
		case *pe.OptionalHeader32:
			subsystem = oh.Subsystem
		default:
			return fmt.Errorf("peSubsystem: no optional header in %s", spec.File)
		}
		if int(subsystem) != spec.Expect {
			return fmt.Errorf("peSubsystem: %s subsystem=%d want %d", spec.File, subsystem, spec.Expect)
		}
		return nil
	}
	return fmt.Errorf("unknown guard type %q", spec.Type)
}

func extract(repoDir string, ref TextRef) (string, error) {
	p, err := safeJoin(repoDir, ref.File)
	if err != nil {
		return "", err
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return "", fmt.Errorf("textEqualAcross: %w", err)
	}
	re, err := regexp.Compile(ref.Regex)
	if err != nil {
		return "", fmt.Errorf("textEqualAcross: bad regex: %w", err)
	}
	m := re.FindSubmatch(b)
	if m == nil || len(m) < 2 {
		return "", fmt.Errorf("textEqualAcross: regex %q not matched in %s", ref.Regex, ref.File)
	}
	return string(m[1]), nil
}
