// Package port declares the interfaces that use cases need from the outside world.
package port

import (
	"time"

	"github.com/google/uuid"
)

// Clock is the only source of current time in the code base.
type Clock interface {
	Now() time.Time
}

// IDGen generates entity identifiers (UUIDv7).
type IDGen interface {
	NewID() (uuid.UUID, error)
}
