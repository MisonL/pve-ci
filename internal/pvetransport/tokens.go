package pvetransport

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/MisonL/pve-ci/internal/guestpath"
	"github.com/MisonL/pve-ci/internal/schema"
)

// 全部正则都只接受不含 shell 元字符的字符类；任何不匹配都返回 ErrTokenInvalid。
var (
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

// ValidRunID 与 schema.ValidRunID 同口径（单一出处）：服务端 mint 8 个 hex 后缀、
// CLI mint 4 个字符，两边都要放行；不要在这里另写一份正则。
func ValidRunID(s string) error {
	if !schema.ValidRunID(s) {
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

// ValidGuestPath 只放行 C:\ci\ 之内、无 Win32 别名与元字符的路径（v3 §16.2 wrapper 参数白名单 / §25.2）。
// 谓词本体在 internal/guestpath，与宿主 wrapper 的 check_guest_ci_path 同一套规则。
func ValidGuestPath(s string) error {
	if err := guestpath.Validate(s); err != nil {
		return fmt.Errorf("%w: %v", ErrTokenInvalid, err)
	}
	return nil
}

func ValidDescriptionAnchor(s string) error {
	// wrapper 的 qm-set-description/qm-clone 都拒 ".." 子串并限 512 字符（${#desc}）：
	// 控制器先按同一规则拒绝，避免 Go 放行后宿主中途报 65。
	if len(s) > 512 || strings.Contains(s, "..") {
		return fmt.Errorf("%w: description anchor %q", ErrTokenInvalid, s)
	}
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

// ValidVMName 导出 VM 名的契约：worker mint run id 时要保证 "ci-"+runID 能通过它，
// 否则 clone 在控制器侧就被自己拒掉（run 直接失败）。
func ValidVMName(s string) error { return validName(s) }

func validSafeLine(s string) error {
	if !reSafeLine.MatchString(s) {
		return fmt.Errorf("%w: value %q", ErrTokenInvalid, s)
	}
	return nil
}

func validVolid(s string) error {
	// 名字里带 ".." 子串的 volid 在宿主能过 RE_VOLID，却会被 iso-delete/sha256 的
	// check_tail 拒绝（建得出、删不掉）：两侧都按子串拒绝。
	if !reVolid.MatchString(s) || strings.Contains(s, "..") {
		return fmt.Errorf("%w: volid %q", ErrTokenInvalid, s)
	}
	return nil
}
