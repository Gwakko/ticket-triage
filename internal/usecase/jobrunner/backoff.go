package jobrunner

import (
	"time"

	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

const (
	backoffBase   = 30 * time.Second
	backoffFactor = 4
	backoffCap    = 30 * time.Minute

	// MaxRetryJitter is the upper bound of the jitter added to a breaker-driven retry time.
	MaxRetryJitter = 5 * time.Second
)

// Backoff is the delay before the next try of a job that failed on its attempts-th counted attempt
// (docs/spec/03_pipeline_and_failures.md section 5.3): min(30s * 4^(attempts-1), 30min) multiplied
// by a random factor in [0.8, 1.2). Without jitter the delays are 30s, 2min, 8min, 30min.
func Backoff(attempts int, rnd port.Random) time.Duration {
	d := backoffBase
	for i := 1; i < attempts && d < backoffCap; i++ {
		d *= backoffFactor
	}
	d = min(d, backoffCap)
	factor := 0.8 + 0.4*rnd.Float64()
	return time.Duration(float64(d) * factor)
}

// Jitter returns a random duration in [0, MaxRetryJitter).
func Jitter(rnd port.Random) time.Duration {
	return time.Duration(rnd.Float64() * float64(MaxRetryJitter))
}
