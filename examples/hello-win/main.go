//go:build windows

// hello-win 是 pve-ci 的最小示例程序：它只能在 Windows 上构建和运行，
// 用 RtlGetVersion 读真实内核版本（GetVersionEx 在 Win8.1+ 上不写 manifest 会撒谎），
// 退出码 0 表示版本满足 -min-build，1 表示不满足，2 表示调用失败。
// 用它跑通"构建 -> 克隆 VM -> guest 执行 -> 断言 -> 销毁"整条链。
package main

import (
	"flag"
	"fmt"
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

// osVersionInfoEx 与 RTL_OSVERSIONINFOEXW 同布局，字段顺序不能改。
type osVersionInfoEx struct {
	OSVersionInfoSize uint32
	MajorVersion      uint32
	MinorVersion      uint32
	BuildNumber       uint32
	PlatformID        uint32
	CSDVersion        [128]uint16
	ServicePackMajor  uint16
	ServicePackMinor  uint16
	SuiteMask         uint16
	ProductType       byte
	Reserved          byte
}

func rtlGetVersion() (major, minor, build uint32, err error) {
	proc := syscall.NewLazyDLL("ntdll.dll").NewProc("RtlGetVersion")
	info := osVersionInfoEx{OSVersionInfoSize: uint32(unsafe.Sizeof(osVersionInfoEx{}))}
	status, _, _ := proc.Call(uintptr(unsafe.Pointer(&info)))
	if status != 0 {
		return 0, 0, 0, fmt.Errorf("RtlGetVersion returned NTSTATUS 0x%x", status)
	}
	return info.MajorVersion, info.MinorVersion, info.BuildNumber, nil
}

func main() {
	minBuild := flag.Uint("min-build", 19041, "exit 1 when the Windows build number is lower")
	flag.Parse()

	major, minor, build, err := rtlGetVersion()
	if err != nil {
		fmt.Printf("hello-win fail: %v\n", err)
		os.Exit(2)
	}

	fmt.Printf("hello-win ok: %d.%d.%d arch=%s\n", major, minor, build, runtime.GOARCH)

	if build < uint32(*minBuild) {
		fmt.Printf("hello-win fail: build %d < required %d\n", build, *minBuild)
		os.Exit(1)
	}
}
