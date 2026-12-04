package port

import (
	"context"
	"errors"
)

// ErrBlobNotFound is returned by BlobStore.Get when the key does not exist.
var ErrBlobNotFound = errors.New("blob not found")

// BlobStore keeps file bytes under slash-separated keys such as original/<attachment_id>.
type BlobStore interface {
	// Put stores data under key, replacing any previous content. The write is atomic:
	// readers see either the old or the new content.
	Put(ctx context.Context, key string, data []byte) error
	// Get returns the bytes under key, or ErrBlobNotFound.
	Get(ctx context.Context, key string) ([]byte, error)
	// Delete removes the key. A missing key is not an error.
	Delete(ctx context.Context, key string) error
}
