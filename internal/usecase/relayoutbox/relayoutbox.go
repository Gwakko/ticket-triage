// Package relayoutbox publishes outbox events (docs/spec/03_pipeline_and_failures.md section 10.1).
// Each poll runs one transaction that locks a batch of due events, publishes them one by one in
// creation order and records the outcome. Delivery is at-least-once: when the transaction fails
// after a successful publication, the event is published again with the same event id.
package relayoutbox

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// Defaults and limits.
const (
	// BatchSize is the number of events locked per transaction (03 section 10.1).
	BatchSize = 50
	// MinBackoff and MaxBackoff bound the retry delay after a failed publication (03 section 7):
	// min(5 s * 2^attempts, 10 min).
	MinBackoff = 5 * time.Second
	MaxBackoff = 10 * time.Minute

	maxErrorBytes = 200
)

// Deps are the collaborators of the use case.
type Deps struct {
	Tx        port.TxRunner
	Publisher port.Publisher
	Clock     port.Clock
	Logger    *slog.Logger
	// After returns a channel that delivers after d. Nil means time.After; tests inject their own.
	After func(d time.Duration) <-chan time.Time
}

// UseCase relays outbox events to a publisher.
type UseCase struct {
	d Deps
}

// New builds the use case.
func New(d Deps) *UseCase {
	if d.Logger == nil {
		d.Logger = slog.New(slog.DiscardHandler)
	}
	if d.After == nil {
		d.After = time.After
	}
	return &UseCase{d: d}
}

// Result counts what one batch did.
type Result struct {
	Published int
	Failed    int
	// Skipped counts events left for a later batch because an earlier event of the same ticket
	// failed in this batch (publication order inside a ticket is kept).
	Skipped int
}

// RunOnce processes one batch in one transaction. The batch is full when Published+Failed+Skipped
// equals BatchSize, which tells the caller to poll again at once.
func (u *UseCase) RunOnce(ctx context.Context) (Result, error) {
	var res Result
	err := u.d.Tx.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		res = Result{}
		now := u.d.Clock.Now().UTC()
		events, err := tx.Outbox.LockPending(ctx, now, BatchSize)
		if err != nil {
			return fmt.Errorf("lock outbox events: %w", err)
		}
		blocked := map[string]struct{}{}
		for _, e := range events {
			if _, stop := blocked[e.AggregateID.String()]; stop {
				res.Skipped++
				continue
			}
			event := port.Event{
				ID: e.ID, Type: e.Type, OccurredAt: e.CreatedAt, TicketID: e.AggregateID, Data: e.Payload,
			}
			var pubErr error
			if tp, ok := u.d.Publisher.(port.TxPublisher); ok {
				pubErr = tp.PublishTx(ctx, tx, event)
			} else {
				pubErr = u.d.Publisher.Publish(ctx, event)
			}
			if pubErr != nil {
				if err := u.recordFailure(ctx, tx, e, now, pubErr); err != nil {
					return err
				}
				blocked[e.AggregateID.String()] = struct{}{}
				res.Failed++
				continue
			}
			if err := tx.Outbox.MarkPublished(ctx, e.ID, now); err != nil {
				return fmt.Errorf("mark event published: %w", err)
			}
			res.Published++
		}
		return nil
	})
	if err != nil {
		return Result{}, err
	}
	return res, nil
}

func (u *UseCase) recordFailure(ctx context.Context, tx port.Tx, e port.PendingEvent, now time.Time, cause error) error {
	next := now.Add(Backoff(e.Attempts))
	u.d.Logger.Warn("outbox publish failed",
		"event_id", e.ID.String(), "event_type", e.Type, "aggregate_id", e.AggregateID.String(),
		"attempts", e.Attempts+1, "next_attempt_at", next.Format(time.RFC3339))
	if err := tx.Outbox.MarkFailed(ctx, e.ID, e.Attempts+1, next, shorten(cause.Error())); err != nil {
		return fmt.Errorf("record failed publication: %w", err)
	}
	return nil
}

// Backoff is the delay before the next attempt after a failure, given the attempts counted so far
// (before this failure): min(5 s * 2^attempts, 10 min).
func Backoff(attempts int) time.Duration {
	d := MinBackoff
	for range max(attempts, 0) {
		d *= 2
		if d >= MaxBackoff {
			return MaxBackoff
		}
	}
	return d
}

func shorten(s string) string {
	if len(s) <= maxErrorBytes {
		return s
	}
	cut := maxErrorBytes
	for cut > 0 && s[cut]&0xC0 == 0x80 { // do not split a UTF-8 sequence
		cut--
	}
	return s[:cut]
}

// Run polls every interval until ctx is cancelled. A full batch is followed by another one at
// once. The batch in progress when ctx is cancelled is finished (03 section 8.4): its transaction
// does not observe the cancellation.
func (u *UseCase) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = time.Second
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-u.d.After(interval):
		}
		for {
			res, err := u.RunOnce(context.WithoutCancel(ctx))
			if err != nil {
				u.d.Logger.Error("outbox relay batch failed", "error", err)
				break
			}
			if res.Published+res.Failed+res.Skipped < BatchSize || ctx.Err() != nil {
				break
			}
		}
	}
}
