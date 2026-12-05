// Package dispatchwebhooks sends the webhook deliveries that are due
// (docs/spec/03_pipeline_and_failures.md section 10.2). A poll takes a batch of due deliveries in
// one short transaction and leases them, sends them outside any transaction through the
// WebhookSender port (in parallel, up to the configured concurrency) and records every result in
// its own short transaction. A recipient that keeps failing only moves the next_attempt_at of its
// own deliveries; the others are not delayed.
package dispatchwebhooks

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// Limits of 03 section 10.2.
const (
	// BatchSize is the number of deliveries locked per poll.
	BatchSize = 20
	// LeaseMargin is added to the recipient timeout to get the lease of a delivery in flight.
	LeaseMargin = 30 * time.Second
	// MinBackoff and MaxBackoff bound the retry delay: min(5 s * 2^attempts, 1 h), without jitter.
	MinBackoff = 5 * time.Second
	MaxBackoff = time.Hour
)

// Delivery results reported to OnResult (the label values of tt_webhook_deliveries_total).
const (
	ResultDelivered = "delivered"
	ResultRetry     = "retry"
	ResultDead      = "dead"
)

// Recipient is what the dispatcher needs to know about a recipient of webhooks.json.
type Recipient struct {
	ID          string
	Timeout     time.Duration
	MaxAttempts int
	Enabled     bool
}

// Deps are the collaborators of the use case.
type Deps struct {
	Tx         port.TxRunner
	Sender     port.WebhookSender
	Clock      port.Clock
	Recipients []Recipient
	// Concurrency is the number of parallel sends (TT_WEBHOOK_DISPATCH_CONCURRENCY); below 1 means 1.
	Concurrency int
	Logger      *slog.Logger
	// OnResult is called once per recorded outcome with the recipient id and one of the Result*
	// constants (the hook of the metric tt_webhook_deliveries_total). Nil means none.
	OnResult func(recipientID, result string)
	// Tracer starts the span webhook.deliver around every send; nil means none.
	Tracer port.Tracer
	// After returns a channel that delivers after d. Nil means time.After; tests inject their own.
	After func(d time.Duration) <-chan time.Time
}

// UseCase dispatches due webhook deliveries.
type UseCase struct {
	d          Deps
	recipients map[string]Recipient
}

// New builds the use case.
func New(d Deps) *UseCase {
	if d.Logger == nil {
		d.Logger = slog.New(slog.DiscardHandler)
	}
	if d.After == nil {
		d.After = time.After
	}
	if d.Tracer == nil {
		d.Tracer = port.NopTelemetry()
	}
	d.Concurrency = max(d.Concurrency, 1)
	m := make(map[string]Recipient, len(d.Recipients))
	for _, r := range d.Recipients {
		m[r.ID] = r
	}
	return &UseCase{d: d, recipients: m}
}

// Result counts what one poll did.
type Result struct {
	// Taken is the number of deliveries that were due.
	Taken     int
	Delivered int
	Retried   int
	Dead      int
}

// Backoff is the delay before the next attempt after the attempts-th failed attempt
// (attempts >= 1): min(5 s * 2^attempts, 1 h), so 10 s, 20 s, 40 s, ...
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

// RunOnce takes the due deliveries, sends them and records the results.
func (u *UseCase) RunOnce(ctx context.Context) (Result, error) {
	due, res, err := u.take(ctx)
	if err != nil {
		return Result{}, err
	}
	res.Taken = len(due) + res.Dead
	if len(due) == 0 {
		return res, nil
	}

	var (
		mu       sync.Mutex
		wg       sync.WaitGroup
		firstErr error
		sem      = make(chan struct{}, u.d.Concurrency)
	)
	for _, delivery := range due {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			outcome, err := u.deliver(ctx, delivery)
			mu.Lock()
			defer mu.Unlock()
			if err != nil && firstErr == nil {
				firstErr = err
			}
			switch outcome {
			case ResultDelivered:
				res.Delivered++
			case ResultRetry:
				res.Retried++
			case ResultDead:
				res.Dead++
			}
		})
	}
	wg.Wait()
	return res, firstErr
}

// take is the first short transaction: it locks the due deliveries and leases them. A delivery of a
// recipient that is no longer configured (or is disabled) goes to the dead letters here, without a
// request. The returned list holds the deliveries to send.
func (u *UseCase) take(ctx context.Context) ([]port.DueWebhookDelivery, Result, error) {
	var (
		send []port.DueWebhookDelivery
		res  Result
		dead []string
	)
	err := u.d.Tx.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		send, res, dead = nil, Result{}, nil
		now := u.d.Clock.Now().UTC()
		due, err := tx.Webhooks.LockDue(ctx, now, BatchSize)
		if err != nil {
			return fmt.Errorf("lock due webhook deliveries: %w", err)
		}
		for _, d := range due {
			rec, ok := u.recipients[d.RecipientID]
			if !ok || !rec.Enabled {
				if err := u.markDead(ctx, tx, d, now, d.Attempts, port.DeadRecipientRemoved, 0, port.WebhookErrUnknownRecipient); err != nil {
					return err
				}
				res.Dead++
				dead = append(dead, d.RecipientID)
				continue
			}
			if err := tx.Webhooks.Lease(ctx, d.ID, now.Add(rec.Timeout+LeaseMargin), now); err != nil {
				return fmt.Errorf("lease webhook delivery: %w", err)
			}
			send = append(send, d)
		}
		return nil
	})
	if err != nil {
		return nil, Result{}, err
	}
	for _, id := range dead {
		u.report(id, ResultDead)
	}
	return send, res, nil
}

// deliver sends one delivery (no transaction is open) and records the outcome in its own
// transaction. It returns the outcome label.
func (u *UseCase) deliver(ctx context.Context, d port.DueWebhookDelivery) (string, error) {
	sctx, sp := u.d.Tracer.Start(ctx, "webhook.deliver",
		port.StringAttr("recipient", d.RecipientID), port.IntAttr("attempt", d.Attempts+1))
	result := u.d.Sender.Send(sctx, port.WebhookRequest{
		RecipientID: d.RecipientID, DeliveryID: d.ID, Event: d.Event, Timestamp: u.d.Clock.Now().UTC(),
	})
	sp.SetAttributes(port.IntAttr("http_status", result.HTTPStatus))
	sp.End()
	rec := u.recipients[d.RecipientID]
	var outcome string
	err := u.d.Tx.InTx(context.WithoutCancel(ctx), func(ctx context.Context, tx port.Tx) error {
		now := u.d.Clock.Now().UTC()
		var err error
		outcome, err = u.record(ctx, tx, d, rec, result, now)
		return err
	})
	if err != nil {
		return "", fmt.Errorf("record webhook delivery %s: %w", d.ID, err)
	}
	if outcome != "" {
		u.report(d.RecipientID, outcome)
	}
	attrs := []any{"delivery_id", d.ID.String(), "recipient_id", d.RecipientID, "event_id", d.Event.ID.String(),
		"http_status", result.HTTPStatus, "result", outcome}
	if result.ErrorCode != "" {
		attrs = append(attrs, "error_code", result.ErrorCode)
	}
	u.d.Logger.InfoContext(ctx, "webhook delivery attempt", attrs...)
	return outcome, nil
}

// record applies the table of 03 section 10.2 to the result of one attempt.
func (u *UseCase) record(ctx context.Context, tx port.Tx, d port.DueWebhookDelivery, rec Recipient, r port.WebhookResult, now time.Time) (string, error) {
	attempts := d.Attempts + 1
	status := r.HTTPStatus
	switch {
	case r.ErrorCode == port.WebhookErrUnknownRecipient:
		return u.dead(ctx, tx, d, now, d.Attempts, port.DeadRecipientRemoved, 0, r.ErrorCode)
	case r.ErrorCode == port.WebhookErrBlockedAddress:
		return u.dead(ctx, tx, d, now, attempts, port.DeadBlockedAddress, 0, r.ErrorCode)
	case r.ErrorCode == port.WebhookErrPayloadTooLarge:
		// The request was never sent: the attempt is not counted.
		return u.dead(ctx, tx, d, now, d.Attempts, port.DeadPayloadTooLarge, 0, r.ErrorCode)
	case status >= 200 && status < 300:
		ok, err := tx.Webhooks.MarkDelivered(ctx, d.ID, attempts, status, now)
		if err != nil {
			return "", fmt.Errorf("mark delivered: %w", err)
		}
		if !ok {
			return "", nil
		}
		return ResultDelivered, nil
	case status >= 300 && status < 400:
		return u.dead(ctx, tx, d, now, attempts, port.DeadRejected, status, port.WebhookErrRedirect)
	case status == 0 || status == 408 || status == 429 || status >= 500:
		code := r.ErrorCode
		if code == "" {
			code = port.WebhookErrHTTPStatus
			if status == 0 {
				code = port.WebhookErrNetwork
			}
		}
		if attempts >= rec.MaxAttempts {
			return u.dead(ctx, tx, d, now, attempts, port.DeadMaxAttempts, status, code)
		}
		ok, err := tx.Webhooks.MarkRetry(ctx, d.ID, attempts, now.Add(Backoff(attempts)), status, code, now)
		if err != nil {
			return "", fmt.Errorf("mark retry: %w", err)
		}
		if !ok {
			return "", nil
		}
		return ResultRetry, nil
	default: // other 4xx, and 1xx
		return u.dead(ctx, tx, d, now, attempts, port.DeadRejected, status, port.WebhookErrHTTPStatus)
	}
}

func (u *UseCase) dead(ctx context.Context, tx port.Tx, d port.DueWebhookDelivery, now time.Time, attempts int, reason string, status int, code string) (string, error) {
	if err := u.markDead(ctx, tx, d, now, attempts, reason, status, code); err != nil {
		return "", err
	}
	return ResultDead, nil
}

// markDead moves the delivery to dead, stores its dead letter and writes the audit record, in the
// caller's transaction. Nothing is written when the delivery is no longer pending.
func (u *UseCase) markDead(ctx context.Context, tx port.Tx, d port.DueWebhookDelivery, now time.Time, attempts int, reason string, status int, code string) error {
	ok, err := tx.Webhooks.MarkDead(ctx, port.DeadLetter{
		DeliveryID: d.ID, EventID: d.Event.ID, RecipientID: d.RecipientID, Reason: reason,
		Attempts: attempts, HTTPStatus: status, ErrorCode: code,
	}, now)
	if err != nil {
		return fmt.Errorf("mark dead: %w", err)
	}
	if !ok {
		return nil
	}
	ticket := d.Event.TicketID
	if err := tx.Audit.Append(ctx, port.AuditEntry{
		OccurredAt: now, ActorType: port.ActorTypeSystem, ActorID: port.ActorIDSystem,
		Action: port.AuditWebhookDeadLettered, TicketID: &ticket,
		Details: map[string]string{
			"event_id": d.Event.ID.String(), "event_type": d.Event.Type, "recipient_id": d.RecipientID,
			"reason": reason, "attempts": fmt.Sprint(attempts),
		},
	}); err != nil {
		return fmt.Errorf("audit dead letter: %w", err)
	}
	u.d.Logger.Warn("webhook delivery dead-lettered",
		"delivery_id", d.ID.String(), "recipient_id", d.RecipientID, "reason", reason, "attempts", attempts)
	return nil
}

func (u *UseCase) report(recipientID, result string) {
	if u.d.OnResult != nil {
		u.d.OnResult(recipientID, result)
	}
}

// Run polls every interval until ctx is cancelled. A full batch is followed by another poll at
// once. The batch in progress when ctx is cancelled is finished: its requests are bounded by the
// recipient timeouts and its results are recorded.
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
				u.d.Logger.Error("webhook dispatch batch failed", "error", err)
				break
			}
			if res.Taken < BatchSize || ctx.Err() != nil {
				break
			}
		}
	}
}
