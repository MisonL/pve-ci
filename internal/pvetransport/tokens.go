package pvetransport

import (
	"fmt"
	"regexp"
	"strings"
)

// 全部正则都只接受不含 shell 元字符的字符类；任何不匹配都返回 ErrTokenInvalid。
var (
	reRunID     = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}-[a-z0-9]+-[a-z0-9]{4}$`)
	reStepID    = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)
	reStorage   = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)
	reUPID      = regexp.MustCompile(`^UPID:[A-Za-z0-9._@%+-]+(:[A-Za-z0-9._@%+-]*){3,8}:?$`)
	reAnchor    = regexp.MustCompile(`^pve-ci( [A-Za-z0-9=._:-]{1,96}){1,8}$`)
	reName      = regexp.MustCompile(`^ci-[A-Za-z0-9-]{1,64}$`)
	reGuestArg  = regexp.MustCompile(`^[A-Za-z0-9._:\\/+=,-]+$`)
	reVolid     = regexp.MustCompile(`^[a-z0-9-]{1,32}:iso/ci-[A-Za-z0-9._-]{1,128}\.iso$`)
	reSCSIVolid = regexp.MustCompile(`^[a-z0-9-]{1,32}:iso/ci-[A-Za-z0-9._-]{1,128}\.iso,media=cdrom$`)
	reDigest    = regexp.MustCompile(`^[0-9a-f]{40}$`)
	reTags      = regexp.MustCompile(`^[A-Za-z0-9.,_-]{1,64}$`)
	reSafeLine  = regexp.MustCompile(`^[A-Za-z0-9._:/@%+=,-]{1,256}$`)
)

func ValidRunID(s string) error {
	if !reRunID.MatchString(s) {
		return fmt.Errorf("%w: run id %q", ErrTokenInvalid, s)
	}
	return nil
}

func ValidStepID(s string) error {
	if !reStepID.MatchString(s) {
		return fmt.Errorf("%w: step id %q", ErrTokenInvalid, s)
	}
	return nil
}

// ValidGuestPath 只放行 C:\ci\ 前缀（大小写归一、拒绝 ..）——spec §5.6-B。
func ValidGuestPath(s string) error {
	n := strings.ToLower(strings.ReplaceAll(s, "/", `\`))
	if !strings.HasPrefix(n, `c:\ci\`) {
		return fmt.Errorf("%w: guest path %q outside C:\\ci\\", ErrTokenInvalid, s)
	}
	for _, seg := range strings.Split(n, `\`) {
		if seg == ".." {
			return fmt.Errorf("%w: guest path %q contains ..", ErrTokenInvalid, s)
		}
		// Win32 会剥掉段尾的 '.'/' '（C:\ci\a.ps1. 与 a.ps1 是同一文件），别名一律拒绝。
		if seg != strings.TrimRight(seg, " .") {
			return fmt.Errorf("%w: guest path %q has trailing dot/space", ErrTokenInvalid, s)
		}
	}
	for _, r := range s {
		if r == '\n' || r == '\r' || r == '"' || r == '\'' || r == ';' || r == '$' ||
			r == '&' || r == '|' || r == '<' || r == '>' || r == '`' || r == '*' ||
			r == '[' || r == ']' || r == 0 {
			return fmt.Errorf("%w: guest path %q has forbidden char %q", ErrTokenInvalid, s, r)
		}
	}
	return nil
}

func ValidDescriptionAnchor(s string) error {
	if !reAnchor.MatchString(s) {
		return fmt.Errorf("%w: description anchor %q", ErrTokenInvalid, s)
	}
	return nil
}

func validGuestArg(s string) error {
	if len(s) == 0 || len(s) > 8192 || !reGuestArg.MatchString(s) {
		return fmt.Errorf("%w: guest argv element %q", ErrTokenInvalid, s)
	}
	return nil
}

func validStorageName(s string) error {
	if !reStorage.MatchString(s) {
		return fmt.Errorf("%w: storage name %q", ErrTokenInvalid, s)
	}
	return nil
}

func validUPIDToken(s string) error {
	if !reUPID.MatchString(s) {
		return fmt.Errorf("%w: upid %q", ErrTokenInvalid, s)
	}
	return nil
}

func validName(s string) error {
	if !reName.MatchString(s) {
		return fmt.Errorf("%w: vm name %q", ErrTokenInvalid, s)
	}
	return nil
}

func validSafeLine(s string) error {
	if !reSafeLine.MatchString(s) {
		return fmt.Errorf("%w: value %q", ErrTokenInvalid, s)
	}
	return nil
}

func validVolid(s string) error {
	if !reVolid.MatchString(s) {
		return fmt.Errorf("%w: volid %q", ErrTokenInvalid, s)
	}
	return nil
}
