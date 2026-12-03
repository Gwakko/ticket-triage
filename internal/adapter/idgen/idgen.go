// Package idgen provides the UUIDv7 implementation of port.IDGen.
package idgen

import "github.com/google/uuid"

// UUIDv7 generates time-ordered UUIDv7 identifiers.
type UUIDv7 struct{}

// NewID returns a new UUIDv7.
func (UUIDv7) NewID() (uuid.UUID, error) { return uuid.NewV7() }
