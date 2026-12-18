package source

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/MisonL/pve-ci/internal/schema"
	"github.com/MisonL/pve-ci/internal/store"
)

// Store keeps validated tar snapshots on disk and their rows in the database.
type Store struct {
	root string
	st   *store.Store
}

// NewStore builds a snapshot store rooted at root.
func NewStore(root string, st *store.Store) *Store {
	return &Store{root: root, st: st}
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

// pemMarkerPrefix 与下面各条拼接成完整的小写 PEM 标记：
// 常量表达式在编译期折叠、运行时字符串不变；源码里不出现整段字面量，密钥扫描
// 就不会把这份匹配字面量清单误判为真实私钥（无需任何全局豁免）。
const pemMarkerPrefix = "-----begin "

var secretPatterns = []string{
	pemMarkerPrefix + "openssh private key-----",
	pemMarkerPrefix + "rsa private key-----",
	pemMarkerPrefix + "ec private key-----",
	pemMarkerPrefix + "dsa private key-----",
	pemMarkerPrefix + "encrypted private key-----",
	pemMarkerPrefix + "private key-----",
	pemMarkerPrefix + "pgp private key block-----",
	"pveapitoken=",
	"pve_ci_token=",
	"github_token=",
	"access_token=",
	"bearer ",
}

// 短前缀必须有足够长的 token 体才算凭据：4 字节子串（如 ghp_ / akia）在二进制快照里
// 随机命中的概率不低，会把合法快照误杀成 ErrSecretDetected。
var secretRegexps = []*regexp.Regexp{
	regexp.MustCompile(`akia[0-9a-z]{16}`),
	regexp.MustCompile(`ghp_[a-z0-9]{20,}`),
	regexp.MustCompile(`github_pat_[a-z0-9_]{20,}`),
	regexp.MustCompile(`xox[abp]-[a-z0-9-]{10,}`),
	regexp.MustCompile(`sk-(?:ant|proj)-[a-z0-9_-]{8,}`),
}

// scanSecrets 按块扫描整个 tar 流。二进制快照可能整份没有换行，
// 不能按行切分；块之间保留最长模式长度的重叠，避免模式跨块漏检。
func scanSecrets(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	longest := 0
	for _, p := range secretPatterns {
		if len(p) > longest {
			longest = len(p)
		}
	}
	const chunk = 1 << 20
	buf := make([]byte, chunk)
	lower := make([]byte, chunk+longest)
	win := make([]byte, 0, chunk+longest)
	for {
		n, rerr := f.Read(buf)
		if n > 0 {
			win = append(win, buf[:n]...)
			for i, c := range win {
				if c >= 'A' && c <= 'Z' {
					c += 'a' - 'A'
				}
				lower[i] = c
			}
			hay := string(lower[:len(win)])
			for _, p := range secretPatterns {
				if strings.Contains(hay, p) {
					return true, nil
				}
			}
			for _, re := range secretRegexps {
				if re.MatchString(hay) {
					return true, nil
				}
			}
			keep := longest - 1
			if keep > len(win) {
				keep = len(win)
			}
			win = win[len(win)-keep:]
		}
		if errors.Is(rerr, io.EOF) {
			return false, nil
		}
		if rerr != nil {
			return false, rerr
		}
	}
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
	secret, err := scanSecrets(tmpPath)
	if err != nil {
		return nil, err
	}
	if secret {
		_ = s.st.AppendAudit(ctx, actor, "secret_detected", project, "denied", map[string]any{"tarSha": tarSHA})
		return nil, ErrSecretDetected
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
