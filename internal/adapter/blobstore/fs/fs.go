// Package fs is the file-system implementation of port.BlobStore.
package fs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

const (
	dirMode  = 0o750
	fileMode = 0o640
)

// Store keeps blobs as files below a root directory. Keys are slash-separated relative paths.
type Store struct {
	root string
}

var _ port.BlobStore = (*Store)(nil)

// New creates a Store rooted at dir. The directory is created when missing.
func New(dir string) (*Store, error) {
	if dir == "" {
		return nil, errors.New("blob directory is empty")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve blob directory: %w", err)
	}
	if err := os.MkdirAll(abs, dirMode); err != nil {
		return nil, fmt.Errorf("create blob directory: %w", err)
	}
	return &Store{root: abs}, nil
}

// Put writes data atomically: a temporary file in the target directory is renamed over the key.
func (s *Store) Put(ctx context.Context, key string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	target, err := s.resolve(key)
	if err != nil {
		return err
	}
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return fmt.Errorf("create blob directory: %w", err)
	}
	tmp := filepath.Join(dir, ".tmp-"+randomSuffix())
	if err := os.WriteFile(tmp, data, fileMode); err != nil {
		return fmt.Errorf("write blob: %w", err)
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("publish blob: %w", err)
	}
	return nil
}

// Get returns the bytes of key or port.ErrBlobNotFound.
func (s *Store) Get(ctx context.Context, key string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	target, err := s.resolve(key)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(target)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, port.ErrBlobNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("read blob: %w", err)
	}
	return data, nil
}

// Delete removes key. A missing key is not an error.
func (s *Store) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	target, err := s.resolve(key)
	if err != nil {
		return err
	}
	if err := os.Remove(target); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("delete blob: %w", err)
	}
	return nil
}

// resolve maps a key to a path below the root and rejects keys that could escape it.
func (s *Store) resolve(key string) (string, error) {
	if key == "" || strings.ContainsRune(key, 0) || strings.Contains(key, `\`) ||
		path.IsAbs(key) || path.Clean(key) != key || key == "." || strings.HasPrefix(key, "../") {
		return "", fmt.Errorf("invalid blob key %q", key)
	}
	return filepath.Join(s.root, filepath.FromSlash(key)), nil
}

func randomSuffix() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("blobstore: random suffix: %v", err))
	}
	return hex.EncodeToString(b[:])
}
