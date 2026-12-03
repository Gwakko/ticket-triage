// Package clock provides the system implementation of port.Clock.
package clock

import "time"

// System returns the real current time in UTC.
type System struct{}

// Now returns the current time in UTC.
func (System) Now() time.Time { return time.Now().UTC() }
