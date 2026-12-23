// Package staging：staging ISO 组装（三向不变量：ISO 文件 = manifest 行集 = stage+guest 脚本）、
// 上传后的宿主哈希对账（v3 §8 步骤 10 集群准备：ISO 上传并做宿主侧哈希）。
package staging

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/MisonL/pve-ci/internal/prodpath"
	"github.com/MisonL/pve-ci/internal/pvetransport"
	"github.com/MisonL/pve-ci/internal/schema"
)

type StageEntry struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type BuildRequest struct {
	RunID        string
	RepoDir      string
	StageEntries []StageEntry
	GuestScripts fs.FS
	OutDir       string
	Nonce        string
}

type StagingTree struct {
	Dir      string
	Manifest []byte
}

type ISOInfo struct {
	Path        string
	SHA256      string
	ManifestSHA string // manifest.sha256 字节的 sha256，用于把 identity 绑定到 stage manifest
	Size        int64
	TempDir     string // staging 临时树，供调用方在 teardown 后清理
}

// ISOBuilder 默认为 hdiutil；测试可注入。
type ISOBuilder func(srcDir, outPath string) error

// LinuxBuilder 用支持 UDF 的工具（genisoimage 优先，其次支持 -udf 的 xorriso）产出 UDF+Joliet ISO。
func LinuxBuilder(srcDir, outPath string) error {
	kind, _, err := linuxISOBuilder()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var cmd *exec.Cmd
	if kind == "xorriso" {
		cmd = exec.CommandContext(ctx, "xorriso", "-as", "mkisofs", "-udf", "-joliet", "-o", outPath, srcDir)
	} else {
		cmd = exec.CommandContext(ctx, "genisoimage", "-udf", "-joliet", "-o", outPath, srcDir)
	}
	if b, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s: %w (%s)", kind, err, tailStr(string(b), 400))
	}
	return nil
}

// linuxISOBuilder 选一个真正支持 -udf 的工具：genisoimage（cdrkit）优先；
// 只有 xorriso 时先看它的 mkisofs 仿真是否声明 -udf（Debian 12 的 1.5.4 不支持）。
func linuxISOBuilder() (string, string, error) {
	if p, err := exec.LookPath("genisoimage"); err == nil {
		return "genisoimage", p, nil
	}
	if p, err := exec.LookPath("xorriso"); err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		out, _ := exec.CommandContext(ctx, p, "-as", "mkisofs", "-help").CombinedOutput()
		if strings.Contains(string(out), "-udf") {
			return "xorriso", p, nil
		}
		return "", "", fmt.Errorf("xorriso at %s lacks -udf support; install genisoimage", p)
	}
	return "", "", fmt.Errorf("no ISO builder: need xorriso or genisoimage")
}

// DefaultBuilder 按宿主平台选 ISO 实现；控制器不再假定 macOS。
func DefaultBuilder() ISOBuilder {
	if runtime.GOOS == "linux" {
		return LinuxBuilder
	}
	return HdiutilBuilder
}

func HdiutilBuilder(srcDir, outPath string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "hdiutil", "makehybrid", "-udf", "-iso", "-joliet", "-o", outPath, srcDir)
	if b, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("hdiutil makehybrid: %w (%s)", err, tailStr(string(b), 400))
	}
	return nil
}

func tailStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "..." + s[len(s)-n:]
}

var forbiddenRootFiles = map[string]bool{
	"autounattend.xml": true,
	"sysprep.inf":      true,
	"unattend.txt":     true,
	"unattend.xml":     true,
}

// reservedGuestCIPaths：控制器写入的受信 harness 与工作文件（小写比较）。
// 项目 stage 绝不能覆盖它们：否则项目产物/CIS 能把预检或步骤执行器换掉。
var reservedGuestCIPaths = map[string]bool{
	"pre-checks.ps1":   true,
	"run-step.ps1":     true,
	"stage-verify.ps1": true,
	"watchdog.ps1":     true,
	"evidence":         true,
	"logs":             true,
	"lease":            true,
	"step.seq":         true,
	"hashes.json":      true,
	"hashes.json.tmp":  true,
	// watchdog 用 spare.flag 的存在性切换 spare 行为（忽略 45m 租约、放宽到 24h）：
	// 项目 stage 写到它，就能把普通 VM 变成「永不关机」的 spare。
	"spare.flag": true,
}

// ReservedGuestCIFile 判断 C:\ci 下的单段文件名是否是 harness 自己写入的普通文件
// （evidence/logs 是目录，往里写文件属正常用法，不在此列）。
func ReservedGuestCIFile(name string) bool {
	switch strings.ToLower(name) {
	case "pre-checks.ps1", "run-step.ps1", "stage-verify.ps1", "watchdog.ps1",
		"hashes.json", "hashes.json.tmp", "lease", "step.seq", "spare.flag":
		return true
	}
	return false
}

// guestRelLayout 把 guest 目标映射为 ISO 内部布局：C:\ci\X → /layout/ci/X。
// 只允许暂存到 C:\ci\：驱动根下的任意单段文件名（C:\bootmgr 等）此前也能当目标，
// 等于允许覆盖系统盘根目录的任意文件，现已拒绝。
func guestRelLayout(to string) (string, error) {
	n := strings.ReplaceAll(to, "/", `\`)
	lower := strings.ToLower(n)
	var base string
	switch {
	case strings.HasPrefix(lower, `c:\ci\`):
		base = n[len(`c:\ci\`):]
		if base == "" || strings.Contains(base, `\`) {
			return "", fmt.Errorf("stage target %q must be directly under C:\\ci\\", to)
		}
		// Win32 会剥掉尾随的 '.' 和空格：C:\ci\run-step.ps1. 与 run-step.ps1 是同一文件。
		// 这类别名必须直接拒绝，不能只做精确表匹配（否则可覆盖受信 guest harness）。
		// '['/']' 是 PowerShell 通配符字符类：guest 侧按字面路径会找错文件，也一律拒绝。
		if base != strings.TrimRight(base, " .") || strings.ContainsAny(base, `:*?"<>|[]`) {
			return "", fmt.Errorf("stage target %q rejected: trailing dot/space or unsupported char (: * ? \" < > | [ ] not allowed)", to)
		}
		// manifest.sha256 用两个空格分隔摘要与路径，guest 侧 stage-verify.ps1 按
		// `$line -split "  "` 且要求恰好两段：名字里的连续空格把那一行切成三段，配置笔误
		// 会以 exit 3（「缺 manifest」）收场；前导空格同样破坏 Join-Path 之后的比对。
		if strings.HasPrefix(base, " ") || strings.Contains(base, "  ") {
			return "", fmt.Errorf("stage target %q rejected: leading or consecutive spaces break the two-space manifest format", to)
		}
		// guest 侧（PowerShell 5.1，默认 ANSI）按 UTF-8 无 BOM 的 manifest 读路径：
		// 非 ASCII 会因解码不一致找错文件，控制字符会破坏行格式。都必须在配置期拒掉，
		// 而不是等 clone/启动/stage 上传之后以 infra_failed 收场。
		for _, r := range base {
			if r < 0x20 || r > 0x7e {
				return "", fmt.Errorf("stage target %q rejected: only printable ASCII is allowed", to)
			}
		}
		if reservedGuestCIPaths[strings.ToLower(base)] {
			return "", fmt.Errorf("stage target %q conflicts with trusted guest harness", to)
		}
		return "/layout/ci/" + base, nil
	}
	return "", fmt.Errorf("stage target %q must be under C:\\ci\\", to)
}

// CanonicalStageTarget 返回 stage.to 的规范键（ISO 内布局路径，小写）。
// Windows 文件系统大小写不敏感：两个只差大小写的目标会互相覆盖，配置层与组装层必须
// 用同一个键判断，否则「配置说可以、组装时才发现」又回到 infra_failed 的老路。
func CanonicalStageTarget(to string) (string, error) {
	rel, err := guestRelLayout(to)
	if err != nil {
		return "", err
	}
	return strings.ToLower(rel), nil
}

// ValidStageTarget 是配置期校验入口：规则与 guestRelLayout 完全一致（单一事实来源）。
// 让 ci.json 在加载/发布时就拒掉 C:\ci\ 之外的暂存目标，而不是等到组装 ISO 时以
// 可重试的 infra_failed 收场（那会被 CLI 按预算反复重试一个确定性的配置错误）。
func ValidStageTarget(to string) error {
	_, err := guestRelLayout(to)
	return err
}

func sha256File(p string) (string, error) {
	f, err := os.Open(p)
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

func copyFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// AssembleTree 生成 staging 目录与 manifest（不含 ISO 打包）。
// 目录名前缀带 runID：owner 崩溃后本地残留无从归属，Reconcile 就无法安全清理。
func AssembleTree(req BuildRequest) (tree *StagingTree, err error) {
	prefix := "staging-"
	if schema.ValidRunID(req.RunID) {
		prefix = "staging-" + req.RunID + "-"
	}
	dir, err := os.MkdirTemp(req.OutDir, prefix)
	if err != nil {
		return nil, err
	}
	// 中途失败必须连树一起删掉：调用方只在成功时拿到 TempDir，此前每个失败路径都在
	// OutDir 里留下一整份 staging 树（含源码副本），跑一整晚能把临时盘写满。
	defer func() {
		if err != nil {
			_ = os.RemoveAll(dir)
			tree = nil
		}
	}()
	manifestLines := map[string]string{} // isoRel -> local file

	// guest 脚本注入 /guest/
	scripts, err := fs.ReadDir(req.GuestScripts, ".")
	if err != nil {
		return nil, fmt.Errorf("read guest scripts: %w", err)
	}
	for _, e := range scripts {
		if e.IsDir() {
			return nil, fmt.Errorf("guest scripts must be flat, found dir %q", e.Name())
		}
		name := e.Name()
		if forbiddenRootFiles[strings.ToLower(name)] {
			return nil, fmt.Errorf("staging set must never contain %q at root (Windows answer replay)", name)
		}
		data, err := fs.ReadFile(req.GuestScripts, name)
		if err != nil {
			return nil, err
		}
		base := filepath.Join(dir, "guest", name)
		if err := os.MkdirAll(filepath.Dir(base), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(base, data, 0o644); err != nil {
			return nil, err
		}
		manifestLines["/guest/"+name] = base
	}

	// stage 文件
	seenTarget := map[string]string{}
	for _, se := range req.StageEntries {
		if verr := prodpath.ValidateRepoRel(se.From); verr != nil {
			return nil, verr
		}
		local := filepath.Join(req.RepoDir, se.From)
		info, serr := os.Stat(local)
		if serr != nil {
			return nil, fmt.Errorf("stage source %q: %w", se.From, serr)
		}
		// 目录不是产物：它会在 ISO 里落成一个空目录、不进 manifest，guest 侧对目录执行
		// Get-FileHash 抛错 —— 一次配置写错被读成镜像损坏。
		if info.IsDir() {
			return nil, fmt.Errorf("stage source %q is a directory, not a file", se.From)
		}
		isoRel, err := guestRelLayout(se.To)
		if err != nil {
			return nil, err
		}
		// 与配置层同一个键（CanonicalStageTarget）：只差大小写的目标在 Windows 上会互相覆盖。
		key, kerr := CanonicalStageTarget(se.To)
		if kerr != nil {
			return nil, kerr
		}
		if prev, dup := seenTarget[key]; dup {
			return nil, fmt.Errorf("stage targets %q and %q collide on Windows (case-insensitive)", prev, se.To)
		}
		seenTarget[key] = se.To
		dst := filepath.Join(dir, strings.TrimPrefix(isoRel, "/"))
		if err := copyFile(local, dst); err != nil {
			return nil, err
		}
		manifestLines[isoRel] = dst
	}

	// manifest.sha256：`<64hex><SP><SP>/<iso 相对路径>`，按键排序，UTF-8 无 BOM、LF
	keys := make([]string, 0, len(manifestLines))
	for k := range manifestLines {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var mb strings.Builder
	for _, k := range keys {
		sum, err := sha256File(manifestLines[k])
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(&mb, "%s  %s\n", sum, k)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.sha256"), []byte(mb.String()), 0o644); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "nonce.txt"), []byte(req.Nonce+"\n"), 0o644); err != nil {
		return nil, err
	}
	return &StagingTree{Dir: dir, Manifest: []byte(mb.String())}, nil
}

// CheckInvariant 校验 staging 目录实际文件集 = manifest 行集 + {manifest.sha256, nonce.txt}，
// 且每个 manifest 条目哈希与磁盘一致。
func CheckInvariant(tree *StagingTree) error {
	// 磁盘实际文件
	onDisk := map[string]bool{}
	err := filepath.Walk(tree.Dir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(tree.Dir, p)
		if err != nil {
			return err
		}
		onDisk["/"+filepath.ToSlash(rel)] = true
		return nil
	})
	if err != nil {
		return err
	}
	manifestSet := map[string]bool{"/manifest.sha256": true, "/nonce.txt": true}
	for _, line := range strings.Split(strings.TrimSpace(string(tree.Manifest)), "\n") {
		if line == "" {
			continue
		}
		parts := strings.Split(line, "  ")
		if len(parts) != 2 || len(parts[0]) != 64 || !strings.HasPrefix(parts[1], "/") {
			return fmt.Errorf("manifest line malformed: %q", line)
		}
		manifestSet[parts[1]] = true
		sum, err := sha256File(filepath.Join(tree.Dir, filepath.FromSlash(strings.TrimPrefix(parts[1], "/"))))
		if err != nil {
			return fmt.Errorf("manifest entry %s missing on disk: %w", parts[1], err)
		}
		if sum != parts[0] {
			return fmt.Errorf("manifest hash mismatch for %s", parts[1])
		}
	}
	for f := range onDisk {
		if !manifestSet[f] {
			return fmt.Errorf("staging surface mismatch: %s not in manifest (three-way invariant)", f)
		}
	}
	for f := range manifestSet {
		if !onDisk[f] {
			return fmt.Errorf("manifest lists %s but file missing", f)
		}
	}
	return nil
}

// Build 组装 + 打包 ISO；builder 为 nil 时用平台默认实现。返回 ISO 的 SHA-256 与大小。
func Build(req BuildRequest, builder ISOBuilder) (info ISOInfo, err error) {
	if builder == nil {
		builder = DefaultBuilder()
	}
	tree, err := AssembleTree(req)
	if err != nil {
		return ISOInfo{}, err
	}
	// AssembleTree 之后还有三向不变量与打包：任一步失败都要把树删掉，调用方拿不到
	// TempDir，就没有人来清。
	defer func() {
		if err != nil {
			_ = os.RemoveAll(tree.Dir)
			info = ISOInfo{}
		}
	}()
	if err := CheckInvariant(tree); err != nil {
		return ISOInfo{}, fmt.Errorf("staging invariant: %w", err)
	}
	outPath := filepath.Join(req.OutDir, "ci-"+req.RunID+".iso")
	// 同一 run 的 infra 重试会复用 runID；上一次的本地 ISO 可能还在，hdiutil 不覆盖已有输出
	if err := os.Remove(outPath); err != nil && !os.IsNotExist(err) {
		return ISOInfo{}, err
	}
	if err := builder(tree.Dir, outPath); err != nil {
		_ = os.Remove(outPath) // 半成品不能挡住下一次重试
		return ISOInfo{}, err
	}
	sum, err := sha256File(outPath)
	if err != nil {
		return ISOInfo{}, err
	}
	fi, err := os.Stat(outPath)
	if err != nil {
		return ISOInfo{}, err
	}
	msum := sha256.Sum256(tree.Manifest)
	return ISOInfo{Path: outPath, SHA256: sum, ManifestSHA: hex.EncodeToString(msum[:]), Size: fi.Size(), TempDir: tree.Dir}, nil
}

// UploadAndVerify：解析完整 volid → scp 唯一形态上传 → 宿主 sha256sum 对账（三向第一环）。
func UploadAndVerify(ctx context.Context, t pvetransport.Transport, isoStorage string, iso ISOInfo) error {
	base := path.Base(filepath.ToSlash(iso.Path))
	volid := isoStorage + ":iso/" + base
	resolvedOut, err := t.ISOPath(ctx, volid)
	if err != nil {
		return fmt.Errorf("upload resolve: %w", err)
	}
	resolved := strings.TrimSpace(string(resolvedOut))
	if err := t.IsoPut(ctx, iso.Path, volid); err != nil {
		return err
	}
	hostOut, err := t.Sha256(ctx, resolved)
	if err != nil {
		return fmt.Errorf("host sha256: %w", err)
	}
	fields := strings.Fields(strings.TrimSpace(string(hostOut)))
	if len(fields) < 1 || !strings.EqualFold(fields[0], iso.SHA256) {
		return fmt.Errorf("host sha mismatch: host=%v want=%s", fields, iso.SHA256)
	}
	return nil
}
