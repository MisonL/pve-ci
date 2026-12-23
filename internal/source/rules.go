package source

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strings"
	"unicode/utf8"
)

var (
	ErrPathEscape       = errors.New("source: path escape")
	ErrUnsupportedEntry = errors.New("source: unsupported entry")
	ErrArchiveTooLarge  = errors.New("source: archive too large")
	// ErrBodyTooLarge 是请求体超过 MaxSourceBytes（spec §25.1 的 413）；
	// ErrArchiveTooLarge 是 tar 结构超限（单条目/总量/条目数，spec §25.1 的 400 archive_too_large）。
	ErrBodyTooLarge   = errors.New("source: upload body exceeds max bytes")
	ErrTarSHAMismatch = errors.New("source: tar sha mismatch")
	ErrSecretDetected = errors.New("source: secret detected")
)

// Limits bounds a snapshot.
type Limits struct {
	MaxEntryBytes int64
	MaxTotalBytes int64
	MaxEntries    int
}

// DefaultLimits returns the phase-1 limits.
func DefaultLimits() Limits {
	return Limits{MaxEntryBytes: 64 << 20, MaxTotalBytes: 512 << 20, MaxEntries: 20000}
}

// Manifest is the unpacked file inventory.
type Manifest struct {
	Files      map[string]string
	TotalBytes int64
}

// maxPathBytes 是规范化后的整条相对路径长度上限。Linux PATH_MAX 是 4096，但要给
// 解包前缀（<StateDir>/work/<runID>/，约 30-60 字节，见 worker.prepareSource）留余量，
// 否则 4090 字节的合法成员会在 os.OpenFile 处变成 ENAMETOOLONG（infra 失败）。
const maxPathBytes = 4096 - 256

var reservedNames = map[string]bool{
	"CON": true, "PRN": true, "AUX": true, "NUL": true,
	"COM1": true, "COM2": true, "COM3": true, "COM4": true, "COM5": true,
	"COM6": true, "COM7": true, "COM8": true, "COM9": true,
	"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true,
	"LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true,
}

// cleanPath normalizes a tar member name for Windows and returns its segments.
//
// "." 段（`tar -C dir -cf x.tar .` 产出的 "./file"）是常见的相对根写法，
// 归一化后丢弃而不是报错：它不改变落盘路径，也不带任何越权含义。
// 空结果表示成员指向归档根目录本身（"./"），只对目录成员合法。
func cleanPath(name string) ([]string, error) {
	if name == "" {
		return nil, ErrUnsupportedEntry
	}
	s := strings.ReplaceAll(name, `\`, "/")
	if strings.HasPrefix(s, "/") {
		return nil, ErrPathEscape
	}
	if len(s) >= 2 && s[1] == ':' {
		return nil, ErrUnsupportedEntry
	}
	if i := strings.LastIndex(s, "/"); i == len(s)-1 {
		s = s[:i]
	}
	raw := strings.Split(s, "/")
	segs := make([]string, 0, len(raw))
	for _, seg := range raw {
		if seg == "." {
			continue
		}
		segs = append(segs, seg)
	}
	// 单段有 255 字节上限，整条路径此前没有：深路径会超出下游文件系统限制
	// （Linux PATH_MAX 4096），或让按路径处理的位置撑爆。这里按拼好的相对路径限长。
	if total := len(joinSegs(segs)); total > maxPathBytes {
		return nil, ErrUnsupportedEntry
	}
	for _, seg := range segs {
		if seg == "" {
			return nil, ErrUnsupportedEntry
		}
		if seg == ".." {
			return nil, ErrPathEscape
		}
		// Win32 strips trailing spaces AND dots, so a segment that trims to
		// ".." is still a traversal, and any segment with a trailing dot or
		// space aliases a different name ("x " lands as "x", "CON " lands as
		// the device CON). Trimming only spaces let the alias through.
		// 先判穿越再判别名：`.. ` 剥掉尾随空格就是 `..`，若先按「剥完点与空格」比较，
		// 它会退化成空串而被归成 unsupported entry，把目录穿越报成普通坏名字。
		if strings.TrimRight(seg, " ") == ".." {
			return nil, ErrPathEscape
		}
		trimmed := strings.TrimRight(seg, " .")
		if trimmed == "" || trimmed != seg {
			return nil, ErrUnsupportedEntry
		}
		if len(seg) > 255 {
			return nil, ErrUnsupportedEntry
		}
		if !utf8.ValidString(seg) {
			return nil, ErrUnsupportedEntry
		}
		for _, r := range seg {
			if r < 0x20 || r == 0x7f || strings.ContainsRune(`<>:"|?*`, r) {
				return nil, ErrUnsupportedEntry
			}
		}
		// 保留名按剥完尾随点/空格的样子比：Win32 认为 "CON "、"NUL..." 与 CON/NUL 同名。
		base := trimmed
		if i := strings.IndexByte(base, '.'); i >= 0 {
			base = base[:i]
		}
		if reservedNames[strings.ToUpper(base)] {
			return nil, ErrUnsupportedEntry
		}
	}
	return segs, nil
}

func joinSegs(segs []string) string { return strings.Join(segs, "/") }

// Validate checks structure and returns the file manifest.
func Validate(archivePath string, lim Limits) (*Manifest, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	tr := tar.NewReader(f)
	m := &Manifest{Files: map[string]string{}}
	var total int64
	seen := map[string]bool{}
	var dirs []string
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrUnsupportedEntry, err)
		}
		segs, err := cleanPath(hdr.Name)
		if err != nil {
			return nil, err
		}
		p := joinSegs(segs)
		switch hdr.Typeflag {
		case tar.TypeReg:
			if p == "" {
				return nil, ErrUnsupportedEntry
			}
			if hdr.Mode&0o4000 != 0 || hdr.Mode&0o2000 != 0 {
				return nil, ErrUnsupportedEntry
			}
		case tar.TypeDir:
			dirs = append(dirs, p)
		default:
			return nil, ErrUnsupportedEntry
		}
		if hdr.Size > lim.MaxEntryBytes {
			return nil, ErrArchiveTooLarge
		}
		total += hdr.Size
		if total > lim.MaxTotalBytes {
			return nil, ErrArchiveTooLarge
		}
		if len(m.Files)+len(dirs)+1 > lim.MaxEntries {
			return nil, ErrArchiveTooLarge
		}
		if seen[p] {
			return nil, ErrUnsupportedEntry
		}
		if hdr.Typeflag == tar.TypeReg {
			h := sha256.New()
			if _, err := io.Copy(h, tr); err != nil {
				return nil, err
			}
			m.Files[p] = hex.EncodeToString(h.Sum(nil))
		}
		seen[p] = true
	}
	// A file may not also be used as a directory: "a" as a regular file and
	// "a/b" as anything else is ambiguous and, once unpacked, collides.
	// A *directory* entry that is a prefix of a file is the ordinary shape of
	// a recursive tar and is allowed.
	filePaths := make(map[string]bool, len(m.Files))
	for p := range m.Files {
		filePaths[p] = true
	}
	for p := range m.Files {
		parts := strings.Split(p, "/")
		for i := 1; i < len(parts); i++ {
			if filePaths[joinSegs(parts[:i])] {
				return nil, ErrUnsupportedEntry
			}
		}
	}
	for _, d := range dirs {
		parts := strings.Split(d, "/")
		for i := 1; i < len(parts); i++ {
			if filePaths[joinSegs(parts[:i])] {
				return nil, ErrUnsupportedEntry
			}
		}
	}
	m.TotalBytes = total
	// Case-insensitive collision check on the cleaned names.
	lower := make([]string, 0, len(seen))
	for p := range seen {
		lower = append(lower, strings.ToLower(p))
	}
	sort.Strings(lower)
	for i := 1; i < len(lower); i++ {
		if lower[i] == lower[i-1] {
			return nil, ErrUnsupportedEntry
		}
	}
	return m, nil
}

// ContentSHA hashes the canonical manifest serialization.
func ContentSHA(m *Manifest) (string, error) {
	paths := make([]string, 0, len(m.Files))
	for p := range m.Files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	h := sha256.New()
	for _, p := range paths {
		if _, err := io.WriteString(h, p+"\x00"+m.Files[p]+"\n"); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Unpack re-validates archive integrity and extracts it under dst.
func Unpack(archivePath, dst, wantTarSHA string, lim Limits) (*Manifest, error) {
	m, err := Validate(archivePath, lim)
	if err != nil {
		return nil, err
	}
	if wantTarSHA != "" {
		got, err := fileSHA256(archivePath)
		if err != nil {
			return nil, err
		}
		if got != wantTarSHA {
			return nil, ErrTarSHAMismatch
		}
	}
	f, err := os.Open(archivePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	tr := tar.NewReader(f)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		segs, err := cleanPath(hdr.Name)
		if err != nil {
			return nil, err
		}
		target := path.Join(append([]string{dst}, segs...)...)
		if hdr.Typeflag == tar.TypeDir {
			if err := os.MkdirAll(target, 0o700); err != nil {
				return nil, err
			}
			continue
		}
		if err := os.MkdirAll(path.Dir(target), 0o700); err != nil {
			return nil, err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, err
		}
		if _, err := io.Copy(out, tr); err != nil {
			out.Close()
			return nil, err
		}
		if err := out.Close(); err != nil {
			return nil, err
		}
	}
	return m, nil
}

// CleanPath normalizes a member name with the same rules as Validate and
// returns the "/"-joined relative path.
func CleanPath(name string) (string, error) {
	segs, err := cleanPath(name)
	if err != nil {
		return "", err
	}
	return joinSegs(segs), nil
}
