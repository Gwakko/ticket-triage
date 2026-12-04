package fs_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	blobfs "github.com/Gwakko/ticket-triage/internal/adapter/blobstore/fs"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

func newStore(t *testing.T) (*blobfs.Store, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "blobs")
	s, err := blobfs.New(dir)
	require.NoError(t, err)
	return s, dir
}

func TestStore_PutGetDelete(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t)

	require.NoError(t, s.Put(ctx, "original/abc", []byte("one")))
	got, err := s.Get(ctx, "original/abc")
	require.NoError(t, err)
	require.Equal(t, []byte("one"), got)

	require.NoError(t, s.Put(ctx, "original/abc", []byte("two")), "Put replaces existing content")
	got, err = s.Get(ctx, "original/abc")
	require.NoError(t, err)
	require.Equal(t, []byte("two"), got)

	require.NoError(t, s.Delete(ctx, "original/abc"))
	_, err = s.Get(ctx, "original/abc")
	require.ErrorIs(t, err, port.ErrBlobNotFound)
	require.NoError(t, s.Delete(ctx, "original/abc"), "deleting a missing key is not an error")
}

func TestStore_PutLeavesNoTemporaryFiles(t *testing.T) {
	ctx := context.Background()
	s, dir := newStore(t)
	require.NoError(t, s.Put(ctx, "sanitized/ff00", []byte("x")))

	entries, err := os.ReadDir(filepath.Join(dir, "sanitized"))
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "ff00", entries[0].Name())
}

func TestStore_RejectsKeysOutsideTheRoot(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t)
	for _, key := range []string{"", "/etc/passwd", "../x", "a/../../x", "a/./b", "a//b", `a\b`, ".", "a\x00b"} {
		require.Error(t, s.Put(ctx, key, []byte("x")), "key %q", key)
		_, err := s.Get(ctx, key)
		require.Error(t, err, "key %q", key)
		require.Error(t, s.Delete(ctx, key), "key %q", key)
	}
}

func TestStore_RespectsCancelledContext(t *testing.T) {
	s, _ := newStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.Error(t, s.Put(ctx, "k", []byte("x")))
}

func TestNew_RejectsEmptyDirectory(t *testing.T) {
	_, err := blobfs.New("")
	require.Error(t, err)
}
