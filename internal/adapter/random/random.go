// Package random provides the math/rand implementation of port.Random.
package random

import "math/rand/v2"

// Source draws from the process-wide random generator. It is used for retry jitter only, never
// for secrets.
type Source struct{}

// Float64 returns a number in [0, 1).
func (Source) Float64() float64 { return rand.Float64() } //nolint:gosec // jitter, not security
