package source

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/MisonL/pve-ci/internal/credential"
	"github.com/MisonL/pve-ci/internal/schema"
	"github.com/MisonL/pve-ci/internal/store"
)

// Store keeps validated tar snapshots on disk and their rows in the database.
type Store struct {
	root string
	st   *store.Store
}

// SnapshotRetentionWindow 是源码快照的最短保留期。它与产物 GC 的 7 天下限一致，
// 让刚上传但尚未被登记或刚删项目的文件有足够时间完成排障和引用收口。
const SnapshotRetentionWindow = 7 * 24 * time.Hour

// NewStore builds a snapshot store rooted at root.
func NewStore(root string, st *store.Store) *Store {
	return &Store{root: root, st: st}
}

// PruneSnapshots 使用该 Store 的状态根和数据库回收源码快照。
func (s *Store) PruneSnapshots(ctx context.Context, window time.Duration, now time.Time) ([]string, error) {
	return PruneSnapshots(ctx, s.root, s.st, window, now)
}

func (s *Store) snapshotPath(tarSHA string) string {
	return filepath.Join(s.root, "sources", tarSHA+".tar")
}

// Path returns the on-disk path for a stored snapshot.
func (s *Store) Path(tarSHA string) (string, error) {
	if !schema.ValidHex64(tarSHA) {
		return "", ErrPathEscape
	}
	p := s.snapshotPath(tarSHA)
	if _, err := os.Stat(p); err != nil {
		return "", err
	}
	return p, nil
}

// Open opens a stored snapshot for reading.
func (s *Store) Open(ctx context.Context, tarSHA string) (*os.File, error) {
	p, err := s.Path(tarSHA)
	if err != nil {
		return nil, err
	}
	return os.Open(p)
}

// PruneSnapshots 删除 sources 目录中没有数据库引用且已超过保留期的快照文件。
// 调用方传入 stateDir 而非 sources 目录，和 Store.snapshotPath 的布局保持一致。
// 文件提交与回收共用 .commit.lock，避免 GC 在上传的“落盘 + 登记”之间删除文件。
func PruneSnapshots(ctx context.Context, stateDir string, st *store.Store, window time.Duration, now time.Time) ([]string, error) {
	sourcesDir := filepath.Join(stateDir, "sources")
	entries, err := os.ReadDir(sourcesDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("source snapshots gc: list: %w", err)
	}
	unlock, err := lockSourcesCommit(sourcesDir)
	if err != nil {
		return nil, fmt.Errorf("source snapshots gc: lock: %w", err)
	}
	defer unlock()

	var removed []string
	var failures []error
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".tar") {
			continue
		}
		tarSHA := strings.TrimSuffix(name, ".tar")
		if !schema.ValidHex64(tarSHA) {
			continue
		}
		info, vanished, ierr := statEntry(entry)
		if ierr != nil {
			failures = append(failures, fmt.Errorf("source snapshots gc: stat %s: %w", name, ierr))
			continue
		}
		if vanished {
			continue // 读目录后已被并发收口删掉：不是失败
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if now.Sub(info.ModTime()) <= window {
			continue
		}
		// 引用看两处：还有非终态 run 在用它（活跃引用）；还有保留期内被登记过
		// （用户上传后可能过几天才提交 run）。登记行本身不算——登记行只在删项目时清理，
		// 拿它当引用计数会让快照文件永远回收不掉（状态目录单调膨胀到磁盘写满）。
		refs, rerr := st.SnapshotActiveRefs(ctx, tarSHA)
		if rerr != nil {
			return removed, fmt.Errorf("source snapshots gc: refs %s: %w", tarSHA, rerr)
		}
		if refs != 0 {
			continue
		}
		fresh, rerr := st.SnapshotFreshRefs(ctx, tarSHA, now.Add(-window))
		if rerr != nil {
			return removed, fmt.Errorf("source snapshots gc: fresh refs %s: %w", tarSHA, rerr)
		}
		if fresh != 0 {
			continue
		}
		if rerr := os.Remove(filepath.Join(sourcesDir, name)); rerr != nil {
			failures = append(failures, fmt.Errorf("source snapshots gc: remove %s: %w", name, rerr))
			continue
		}
		// 文件回收后登记行一起清：留着只会在状态库里继续增长。
		if _, derr := st.DeleteSnapshotRows(ctx, tarSHA); derr != nil {
			failures = append(failures, fmt.Errorf("source snapshots gc: delete rows %s: %w", tarSHA, derr))
			continue
		}
		removed = append(removed, tarSHA)
	}
	if len(failures) > 0 {
		return removed, errors.Join(failures...)
	}
	return removed, nil
}

// statEntry 取目录项元信息；文件在 ReadDir 之后被别的收口路径删掉（ENOENT）
// 不算 GC 失败——目标状态已经达成，只是不是我们做的。其它错误（权限、IO）仍上抛。
func statEntry(entry fs.DirEntry) (os.FileInfo, bool, error) {
	info, err := entry.Info()
	if errors.Is(err, fs.ErrNotExist) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	return info, false, nil
}

// UploadTempRetentionWindow 是 `save` 中断留下的 `.upload-*` 临时文件回收阈值。
// 阈值必须远大于一次快照上传的耗时（新鲜 mtime 的正在写的文件绝不删）。
const UploadTempRetentionWindow = 24 * time.Hour

// PruneUploads 回收状态目录根下超过 window 的 `.upload-*` 临时文件。
// save 的 defer 只在正常返回路径清理；进程被 kill/OOM 时会留下整份快照大小的垃圾。
func PruneUploads(ctx context.Context, stateDir string, window time.Duration, now time.Time) ([]string, error) {
	entries, err := os.ReadDir(stateDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("upload temp gc: list: %w", err)
	}
	var removed []string
	var failures []error
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		name := entry.Name()
		if !strings.HasPrefix(name, ".upload-") || entry.IsDir() {
			continue
		}
		info, vanished, ierr := statEntry(entry)
		if ierr != nil {
			failures = append(failures, fmt.Errorf("upload temp gc: stat %s: %w", name, ierr))
			continue
		}
		if vanished {
			continue
		}
		if !info.Mode().IsRegular() || now.Sub(info.ModTime()) <= window {
			continue
		}
		path := filepath.Join(stateDir, name)
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			failures = append(failures, fmt.Errorf("upload temp gc: remove %s: %w", name, err))
			continue
		}
		removed = append(removed, path)
	}
	if len(failures) > 0 {
		return removed, errors.Join(failures...)
	}
	return removed, nil
}

type secretPattern struct {
	kind string
	re   *regexp.Regexp
	// needles 是命中该规则前必须出现的字面串（全小写，任一出现才跑正则）。
	// 16 条 (?i) 正则（且带 (?:^|[^a-z0-9_]) 守卫、没有字面前缀）逐条扫整个 1MiB 窗口
	// 约 1.6s/MiB，256MiB 上传会把请求拖到分钟级；先用便宜的 Contains 预筛后，
	// 干净语料只花 ToLower + 预筛的时间（见 TestSecretScanOnCleanCorpusIsFast）。
	needles []string
	// verify 对命中结果做二次判定（RE2 没有前瞻/后顾，做不了「值必须像凭据」这种断言）。
	// verify 为 nil 时只看正则命中。submatch[0] 是整段命中，submatch[1] 通常是疑似凭据的值。
	verify func(submatch []string) bool
}

// secretPatterns 是源码快照扫描规则的唯一出处。规则只记录类型和正则，
// 命中时不保留或回显匹配到的凭据内容。
var secretPatterns = []secretPattern{
	{kind: "pem-private-key", re: regexp.MustCompile(`(?i)-----begin (?:openssh |rsa |ec |dsa |encrypted )?private key-----|-----begin pgp private key block-----`),
		needles: []string{"private key"}},
	// 赋值型规则（token / bearer）要求「值像凭据」：散文（"bearer tokens for
	// authentication"）与普通代码（"access_token = get_token()"）此前被判成泄密，
	// 合法源码整包被 400 拒掉。值的判定交给 verify（RE2 无前瞻，断言写在代码里）。
	{kind: "pve-token-assignment",
		re:      regexp.MustCompile(`(?i)\b(?:pveapitoken|pve_ci_token)\s*[:=]\s*["']?([^\s"',;]{8,})`),
		needles: []string{"pveapitoken", "pve_ci_token"},
		verify:  verifyCredentialValue},
	{kind: "token-assignment",
		re:      regexp.MustCompile(`(?i)\b(?:github_token|access_token)\s*[:=]\s*["']?([^\s"',;]{8,})`),
		needles: []string{"github_token", "access_token"},
		verify:  verifyCredentialValue},
	{kind: "bearer-token",
		// 不在 bearer 前要求词边界：日志/源码里常见 "...xxxbearer <token>" 这类形态，
		// 词边界会把真凭据放过。是否算凭据交给 verify（值长度 + 形态）。
		re:      regexp.MustCompile(`(?i)(?:authorization\s*:\s*)?bearer\s+([^\s"',;]{6,})`),
		needles: []string{"bearer"},
		verify:  verifyCredentialValue},
	{kind: "aws-access-key-id", re: regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(?:akia|asia)[a-z0-9]{16}(?:$|[^a-z0-9])`),
		needles: []string{"akia", "asia"}},
	{kind: "github-token", re: regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])(?:ghp_[a-z0-9]{20,}|github_pat_[a-z0-9_]{20,})(?:$|[^a-z0-9_])`),
		needles: []string{"ghp_", "github_pat_"}},
	{kind: "gitlab-token", re: regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])glpat-[a-z0-9_-]{20,}(?:$|[^a-z0-9_-])`),
		needles: []string{"glpat-"}},
	{kind: "npm-token", re: regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])npm_[a-z0-9]{20,}(?:$|[^a-z0-9])`),
		needles: []string{"npm_"}},
	{kind: "slack-token", re: regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])xox[abpr]-[a-z0-9-]{10,}(?:$|[^a-z0-9-])`),
		needles: []string{"xox"}},
	{kind: "anthropic-or-openai-key", re: regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])sk-(?:ant|proj)-[a-z0-9_-]{8,}(?:$|[^a-z0-9_-])`),
		needles: []string{"sk-ant-", "sk-proj-"}},
	{kind: "stripe-key", re: regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])(?:sk|rk)_live_[a-z0-9]{16,}(?:$|[^a-z0-9])`),
		needles: []string{"sk_live_", "rk_live_"}},
	{kind: "digitalocean-token", re: regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])dop_v1_[a-z0-9]{20,}(?:$|[^a-z0-9])`),
		needles: []string{"dop_v1_"}},
	{kind: "google-api-key", re: regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])AIza[a-z0-9_-]{35}(?:$|[^a-z0-9_-])`),
		needles: []string{"aiza"}},
	{kind: "aws-secret-access-key", re: regexp.MustCompile(`(?i)\b(?:aws[_-]?secret(?:[_-]?access)?[_-]?key|secret[_-]?access[_-]?key)\s*[:=]\s*["']?[a-z0-9+/]{40}(?:={0,2})?(?:$|[^a-z0-9+/=])`),
		needles: []string{"aws_secret", "aws-secret", "awssecret", "secret_access", "secret-access", "secretaccess"}},
	{kind: "jwt", re: regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])eyj[a-z0-9_-]+\.[a-z0-9_-]+\.[a-z0-9_-]+(?:$|[^a-z0-9_-])`),
		needles: []string{"eyj"}},
	{kind: "database-connection-string", re: regexp.MustCompile(`(?i)\b(?:postgres(?:ql)?|mysql|mariadb|mongodb(?:\+srv)?|redis|rediss|amqp|amqps|mssql|sqlserver|cassandra|memcached|nats|kafka):\/\/(?:[^\/\s:@]+:[^\/\s@]*|:[^\/\s@]*)@[^\/\s?#]+`),
		needles: []string{"postgres://", "postgresql://", "mysql://", "mariadb://", "mongodb://", "mongodb+srv://", "redis://", "rediss://", "amqp://", "amqps://", "mssql://", "sqlserver://", "cassandra://", "memcached://", "nats://", "kafka://"}},
}

type secretMatch struct {
	kind   string
	offset int64
}

func (m *secretMatch) Error() string {
	return fmt.Sprintf("%s: %s at offset %d", ErrSecretDetected, m.kind, m.offset)
}

func (m *secretMatch) Unwrap() error { return ErrSecretDetected }

// findSecret 按块扫描整个 tar 流。二进制快照可能整份没有换行，
// 不能按行切分；块之间保留固定重叠，避免规则跨块漏检。
func findSecret(ctx context.Context, path string) (*secretMatch, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	const chunk = 1 << 20
	const overlap = 1 << 16
	buf := make([]byte, chunk)
	win := make([]byte, 0, chunk+overlap)
	lower := make([]byte, chunk+overlap)
	var windowOffset int64
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, rerr := f.Read(buf)
		if n > 0 {
			win = append(win, buf[:n]...)
			hayLower := asciiLower(lower[:len(win)], win)
			hay := string(win)
			for _, p := range secretPatterns {
				if !hasNeedle(hayLower, p.needles) {
					continue
				}
				// verify 存在时要逐个候选看：同一规则可能先撞上不成立的形态
				// （散文里的 bearer），再撞上真凭据。
				for _, loc := range p.re.FindAllStringSubmatchIndex(hay, -1) {
					if p.verify != nil && !p.verify(submatchOf(hay, loc)) {
						continue
					}
					return &secretMatch{kind: p.kind, offset: windowOffset + int64(loc[0])}, nil
				}
			}
			if len(win) > overlap {
				drop := len(win) - overlap
				windowOffset += int64(drop)
				win = win[drop:]
			}
		}
		if errors.Is(rerr, io.EOF) {
			return nil, nil
		}
		if rerr != nil {
			return nil, rerr
		}
	}
}

// verifyCredentialValue 判定命中的「值」是否像真凭据：长度够、含大写或数字、
// 且不是明显占位符。散文与普通标识符不算。
func verifyCredentialValue(submatch []string) bool {
	if len(submatch) < 2 {
		return false
	}
	return credential.LooksLikeCredential(submatch[1])
}

// submatchOf 把 FindAllStringSubmatchIndex 的位置对还原成子串列表。
func submatchOf(hay string, loc []int) []string {
	out := make([]string, len(loc)/2)
	for i := range out {
		if loc[2*i] >= 0 {
			out[i] = hay[loc[2*i]:loc[2*i+1]]
		}
	}
	return out
}

// PrefixSamples 是扫描器认的 token 前缀与最小样本长度。
// 脱敏词表（internal/credential）必须覆盖它们：扫描器拦下的凭据，读回侧不能放过。
var PrefixSamples = []struct {
	Prefix string
	Tail   int
}{
	{"ghp_", 20}, {"github_pat_", 20}, {"glpat-", 20}, {"npm_", 20},
	{"xoxa-", 10}, {"xoxb-", 10}, {"xoxp-", 10}, {"xoxr-", 10},
	{"sk-ant-", 8}, {"sk-proj-", 8}, {"sk_live_", 16}, {"rk_live_", 16},
	{"dop_v1_", 20}, {"AIza", 35},
}

// asciiLower 把 src 按 ASCII 小写写入 dst 并返回用到的切片（dst 长度须 >= len(src)）。
func asciiLower(dst, src []byte) string {
	dst = dst[:len(src)]
	for i, c := range src {
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		dst[i] = c
	}
	return string(dst)
}

// hasNeedle 判断 hay（已小写）是否含有任一 needle（小写）；needles 为空表示不预筛。
func hasNeedle(hay string, needles []string) bool {
	if len(needles) == 0 {
		return true
	}
	for _, nd := range needles {
		if strings.Contains(hay, nd) {
			return true
		}
	}
	return false
}

func scanSecrets(ctx context.Context, path string) (bool, error) {
	match, err := findSecret(ctx, path)
	if err != nil {
		return false, err
	}
	return match != nil, nil
}

// Save validates, deduplicates and stores a tar snapshot.
func (s *Store) Save(ctx context.Context, project, actor string, r io.Reader, maxBytes int64) (*store.SnapshotRow, error) {
	return s.save(ctx, project, actor, r, maxBytes, nil)
}

// SaveAuthorized 同 Save，但在读入任何字节之前先复核上传者仍是该项目 runner+
// （项目存在、账号 active、成员角色够格），登记快照行时再在事务内复核一次（防落盘期间被移除/降权）。
func (s *Store) SaveAuthorized(ctx context.Context, a store.ProjectActor, r io.Reader, maxBytes int64) (*store.SnapshotRow, error) {
	if err := s.st.CheckProjectActor(ctx, a, "runner"); err != nil {
		return nil, err
	}
	return s.save(ctx, a.ProjectID, a.ActorID, r, maxBytes, &a)
}

func (s *Store) save(ctx context.Context, project, actor string, r io.Reader, maxBytes int64, auth *store.ProjectActor) (*store.SnapshotRow, error) {
	if err := os.MkdirAll(s.root, 0o700); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(s.root, ".upload-*")
	if err != nil {
		return nil, err
	}
	tmpPath := tmp.Name()
	defer func() {
		tmp.Close()
		_ = os.Remove(tmpPath)
	}()
	h := sha256.New()
	var size int64
	buf := make([]byte, 1<<20)
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			size += int64(n)
			if size > maxBytes {
				return nil, ErrArchiveTooLarge
			}
			if _, err := tmp.Write(buf[:n]); err != nil {
				return nil, err
			}
			h.Write(buf[:n])
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return nil, rerr
		}
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	tarSHA := hex.EncodeToString(h.Sum(nil))
	manifest, err := Validate(tmpPath, DefaultLimits())
	if err != nil {
		return nil, err
	}
	match, err := findSecret(ctx, tmpPath)
	if err != nil {
		return nil, err
	}
	if match != nil {
		_ = s.st.AppendAudit(ctx, actor, "secret_detected", project, "denied", map[string]any{
			"tarSha": tarSHA, "kind": match.kind, "offset": match.offset,
		})
		return nil, match
	}
	contentSHA, err := ContentSHA(manifest)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(s.root, "sources"), 0o700); err != nil {
		return nil, err
	}
	unlock, err := lockSourcesCommit(filepath.Join(s.root, "sources"))
	if err != nil {
		return nil, fmt.Errorf("source: commit lock: %w", err)
	}
	defer unlock()
	final := s.snapshotPath(tarSHA)
	committed := false
	if _, statErr := os.Stat(final); errors.Is(statErr, os.ErrNotExist) {
		if err := os.Rename(tmpPath, final); err != nil {
			return nil, fmt.Errorf("source: commit: %w", err)
		}
		committed = true
	}
	row := &store.SnapshotRow{Project: project, TarSHA: tarSHA, ContentSHA: contentSHA, Actor: actor, Size: size}
	var perr error
	if auth != nil {
		perr = s.st.PutSnapshotChecked(ctx, *row, *auth)
	} else {
		perr = s.st.PutSnapshot(ctx, *row)
	}
	if perr != nil {
		if committed {
			// 本次刚把文件落盘而登记失败（落盘期间被降权/移除、DB 出错）：回收文件，
			// 不留无行孤儿。提交段被 flock 串行化，持锁期间不存在别的上传方已登记
			// 同一 tarSHA 却引用到这份刚落的文件。
			_ = os.Remove(final)
		}
		return nil, perr
	}
	return row, nil
}

// lockSourcesCommit 串行化“快照文件落盘 + 登记行”：并发上传同一 tarSHA 时，一个失败方
// 删文件与另一方登记引用它的行若交错会留下悬空引用；持锁后两段不再交错。
func lockSourcesCommit(dir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, ".commit.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}
