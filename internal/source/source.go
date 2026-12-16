package source

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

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

var secretPatterns = []string{
	"-----begin openssh private key-----",
	"-----begin rsa private key-----",
	"-----begin private key-----",
	"pveapitoken=",
	"bearer ",
	"akia",
}

func scanSecrets(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := strings.ToLower(sc.Text())
		for _, p := range secretPatterns {
			if strings.Contains(line, p) {
				return true, nil
			}
		}
	}
	return false, sc.Err()
}

// Save validates, deduplicates and stores a tar snapshot.
func (s *Store) Save(ctx context.Context, project, actor string, r io.Reader, maxBytes int64) (*store.SnapshotRow, error) {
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
	final := s.snapshotPath(tarSHA)
	if _, statErr := os.Stat(final); errors.Is(statErr, os.ErrNotExist) {
		if err := os.Rename(tmpPath, final); err != nil {
			return nil, fmt.Errorf("source: commit: %w", err)
		}
	}
	row := &store.SnapshotRow{Project: project, TarSHA: tarSHA, ContentSHA: contentSHA, Actor: actor, Size: size}
	if err := s.st.PutSnapshot(ctx, *row); err != nil {
		return nil, err
	}
	return row, nil
}
