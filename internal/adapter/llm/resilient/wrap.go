// Package resilient is the transport decorator of an analyzer route (03 section 6): per-attempt
// timeout, retries inside the call, the route and provider circuit breakers, the route and
// provider semaphores and the route token budget. It wraps any port.TextAnalyzer or
// port.ImageAnalyzer by interface and imports no provider adapter.
package resilient

import (
	"context"
	"errors"
	"time"

	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// Retry pause constants (03 section 6.1, 6.2).
const (
	jitterCap         = 8 * time.Second
	jitterBase        = time.Second
	retryAfterCap     = 30 * time.Second
	leaseMargin       = 30 * time.Second
	defaultJitterUnit = 0.5
)

// Option customizes a decorator.
type Option func(*decorator)

// WithRandom sets the jitter source (port.Random). Without it the jitter factor is fixed at 0.5.
func WithRandom(r port.Random) Option { return func(d *decorator) { d.rand = r } }

// WithSleep replaces the pause between attempts. The function must return early with the context
// error when the context ends. Tests pass a recorder that advances the fake clock.
func WithSleep(f func(ctx context.Context, d time.Duration) error) Option {
	return func(d *decorator) { d.sleep = f }
}

// WithAttemptContext replaces the creation of the per-attempt context (default: context.WithTimeout).
func WithAttemptContext(f func(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc)) Option {
	return func(d *decorator) { d.attemptCtx = f }
}

type decorator struct {
	route      *RouteGuard
	provider   *ProviderGuard
	clock      port.Clock
	rand       port.Random
	sleep      func(ctx context.Context, d time.Duration) error
	attemptCtx func(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc)
}

func newDecorator(route *RouteGuard, provider *ProviderGuard, clock port.Clock, opts []Option) *decorator {
	d := &decorator{route: route, provider: provider, clock: clock, sleep: timerSleep, attemptCtx: context.WithTimeout}
	for _, o := range opts {
		o(d)
	}
	return d
}

func timerSleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type textAnalyzer struct {
	next port.TextAnalyzer
	d    *decorator
}

type imageAnalyzer struct {
	next port.ImageAnalyzer
	d    *decorator
}

// WrapText decorates a text analyzer with the guards of its route and provider.
func WrapText(next port.TextAnalyzer, route *RouteGuard, provider *ProviderGuard, clock port.Clock, opts ...Option) port.TextAnalyzer {
	return &textAnalyzer{next: next, d: newDecorator(route, provider, clock, opts)}
}

// WrapImage decorates an image analyzer with the guards of its route and provider.
func WrapImage(next port.ImageAnalyzer, route *RouteGuard, provider *ProviderGuard, clock port.Clock, opts ...Option) port.ImageAnalyzer {
	return &imageAnalyzer{next: next, d: newDecorator(route, provider, clock, opts)}
}

// AnalyzeText implements port.TextAnalyzer.
func (a *textAnalyzer) AnalyzeText(ctx context.Context, req port.TextRequest) (port.ModelResponse, error) {
	return a.d.run(ctx, req.Trace.Log, a.d.estimate(req, nil), func(c context.Context) (port.ModelResponse, error) {
		return a.next.AnalyzeText(c, req)
	})
}

// AnalyzeImage implements port.ImageAnalyzer.
func (a *imageAnalyzer) AnalyzeImage(ctx context.Context, req port.ImageRequest) (port.ModelResponse, error) {
	return a.d.run(ctx, req.Trace.Log, a.d.estimate(req.TextRequest, &req.Image), func(c context.Context) (port.ModelResponse, error) {
		return a.next.AnalyzeImage(c, req)
	})
}

// estimate is the token estimate of one attempt (03 section 6.5).
func (d *decorator) estimate(req port.TextRequest, img *port.ImageInput) int {
	out := req.MaxOutputTokens
	if out == 0 {
		out = d.route.route.Params.MaxTokens
	}
	return EstimateTokens(len(req.SystemPrompt)+len(req.UserText), img, out)
}

// EstimateTokens is ceil(bytes/3) + ceil(w/28)*ceil(h/28) + 64 + maxOutputTokens.
func EstimateTokens(textBytes int, img *port.ImageInput, maxOutputTokens int) int {
	n := (textBytes+2)/3 + 64 + maxOutputTokens
	if img != nil {
		n += ((img.Width + 27) / 28) * ((img.Height + 27) / 28)
	}
	return n
}

func (d *decorator) run(ctx context.Context, log *port.CallLog, estimate int, call func(context.Context) (port.ModelResponse, error)) (port.ModelResponse, error) {
	rt := d.route.route
	base := port.CallEvent{Route: rt.ID, Provider: d.provider.name, Model: rt.Model}
	emit := func(e port.CallEvent) {
		if log != nil {
			log.Add(e)
		}
	}

	if rt.TokenBudget > 0 && estimate > rt.TokenBudget {
		e := base
		e.Attempt, e.Outcome, e.StartedAt = 1, port.OutcomeRouteBudgetExceeded, d.clock.Now()
		emit(e)
		return port.ModelResponse{}, &port.LLMError{Kind: port.KindRouteBudgetExceeded, Err: port.ErrRouteBudgetExceeded}
	}

	attempts := max(rt.Retries, 1)
	var last error
	for i := 1; i <= attempts; i++ {
		if err := ctx.Err(); err != nil {
			return port.ModelResponse{}, cancelled(err)
		}
		ev := base
		ev.Attempt, ev.StartedAt = i, d.clock.Now()

		resp, err := d.attempt(ctx, &ev, call)
		if err == nil {
			emit(ev)
			return resp, nil
		}
		var le *port.LLMError
		isLLM := errors.As(err, &le)
		if isLLM && le.Kind == port.KindCancelled {
			return port.ModelResponse{}, err // no row: the attempt has no outcome
		}
		emit(ev)
		last = err

		if !isLLM || !retryable(le.Kind) || i == attempts {
			return port.ModelResponse{}, err
		}
		pause := d.pause(i, le)
		if dl, ok := ctx.Deadline(); ok && d.clock.Now().Add(pause).After(dl.Add(-leaseMargin)) {
			return port.ModelResponse{}, last
		}
		if err := d.sleep(ctx, pause); err != nil {
			return port.ModelResponse{}, cancelled(err)
		}
	}
	return port.ModelResponse{}, last
}

// attempt makes one attempt: breakers, semaphores, timeout, call, verdict. It fills ev.
func (d *decorator) attempt(ctx context.Context, ev *port.CallEvent, call func(context.Context) (port.ModelResponse, error)) (port.ModelResponse, error) {
	pProbe, retryAt, ok := d.provider.br.acquire()
	if !ok {
		ev.Outcome, ev.Scope = port.OutcomeCircuitOpen, port.ScopeProvider
		return port.ModelResponse{}, port.ErrCircuitOpen{Scope: port.ScopeProvider, RetryAt: retryAt}
	}
	rProbe, retryAt, ok := d.route.br.acquire()
	if !ok {
		// A half-open provider trial must not slip past an open route breaker.
		d.provider.br.report(pProbe, resultAbandoned)
		ev.Outcome, ev.Scope = port.OutcomeCircuitOpen, port.ScopeRoute
		return port.ModelResponse{}, port.ErrCircuitOpen{Scope: port.ScopeRoute, RetryAt: retryAt}
	}
	verdict := func(p, r result) {
		d.provider.br.report(pProbe, p)
		d.route.br.report(rProbe, r)
	}

	if err := d.route.sem.acquire(ctx); err != nil {
		verdict(resultAbandoned, resultAbandoned)
		return port.ModelResponse{}, cancelled(err)
	}
	defer d.route.sem.release()
	if err := d.provider.sem.acquire(ctx); err != nil {
		verdict(resultAbandoned, resultAbandoned)
		return port.ModelResponse{}, cancelled(err)
	}
	defer d.provider.sem.release()

	actx, cancel := ctx, context.CancelFunc(func() {})
	if t := d.route.route.Timeout; t > 0 {
		actx, cancel = d.attemptCtx(ctx, t)
	}
	defer cancel()

	start := d.clock.Now()
	resp, err := call(actx)
	ev.Duration = d.clock.Now().Sub(start)

	if err == nil {
		ev.Outcome = successOutcome(resp.StopReason)
		ev.Usage, ev.StopReason, ev.ModelID, ev.ProviderRequestID = resp.Usage, resp.StopReason, resp.ModelID, resp.ProviderRequestID
		verdict(resultSuccess, resultSuccess)
		return resp, nil
	}

	le := d.classify(ctx, actx, err)
	if le.Kind == port.KindCancelled {
		verdict(resultAbandoned, resultAbandoned)
		return port.ModelResponse{}, le
	}
	ev.Outcome, ev.HTTPStatus = outcomeOf(le.Kind), le.HTTPStatus
	// The scope is read as the adapter set it; no scope means the error counts nowhere.
	switch le.Scope {
	case port.ScopeBoth:
		verdict(resultFailure, resultFailure)
	case port.ScopeProvider:
		verdict(resultFailure, resultNeutral)
	case port.ScopeRoute:
		verdict(resultNeutral, resultFailure)
	default:
		verdict(resultNeutral, resultNeutral)
	}
	return port.ModelResponse{}, le
}

// classify turns any error of the wrapped analyzer into an *port.LLMError.
func (d *decorator) classify(parent, attempt context.Context, err error) *port.LLMError {
	var le *port.LLMError
	switch {
	case errors.As(err, &le) && le.Kind.Valid():
		// A finished context wins over an adapter that reported the cancellation as such.
		if le.Kind == port.KindCancelled && parent.Err() == nil && errors.Is(attempt.Err(), context.DeadlineExceeded) {
			return &port.LLMError{Kind: port.KindTimeout, Scope: port.ScopeBoth, Err: attempt.Err()}
		}
		return le
	case errors.Is(err, port.ErrCapabilityUnsupported):
		return &port.LLMError{Kind: port.KindCapabilityUnsupported, Err: err}
	case parent.Err() != nil:
		return &port.LLMError{Kind: port.KindCancelled, Err: parent.Err()}
	case errors.Is(attempt.Err(), context.DeadlineExceeded):
		return &port.LLMError{Kind: port.KindTimeout, Scope: port.ScopeBoth, Err: err}
	default:
		// 03 section 6.1: an unknown error is a server error.
		return &port.LLMError{Kind: port.KindServerError, Scope: port.ScopeBoth, Err: err}
	}
}

func cancelled(err error) error { return &port.LLMError{Kind: port.KindCancelled, Err: err} }

func retryable(k port.LLMErrorKind) bool {
	switch k {
	case port.KindTimeout, port.KindNetworkError, port.KindRateLimited, port.KindServerError, port.KindOverloaded:
		return true
	}
	return false
}

// pause is the wait after failed attempt i (1-based): min(retry-after, 30 s) for a 429 with
// retry-after, otherwise full jitter rand(0, min(8 s, 1 s * 2^i)).
func (d *decorator) pause(i int, le *port.LLMError) time.Duration {
	if le.Kind == port.KindRateLimited && le.RetryAfter > 0 {
		return min(le.RetryAfter, retryAfterCap)
	}
	upper := min(jitterCap, jitterBase<<uint(i))
	f := defaultJitterUnit
	if d.rand != nil {
		f = d.rand.Float64()
	}
	return time.Duration(f * float64(upper))
}

func successOutcome(s port.StopReason) port.CallOutcome {
	switch s {
	case port.StopRefusal:
		return port.OutcomeRefusal
	case port.StopMaxTokens:
		return port.OutcomeMaxTokens
	}
	return port.OutcomeOK
}

func outcomeOf(k port.LLMErrorKind) port.CallOutcome {
	switch k {
	case port.KindTimeout:
		return port.OutcomeTimeout
	case port.KindNetworkError:
		return port.OutcomeNetworkError
	case port.KindRateLimited:
		return port.OutcomeRateLimited
	case port.KindOverloaded:
		return port.OutcomeOverloaded
	case port.KindAuthError:
		return port.OutcomeAuthError
	case port.KindClientError:
		return port.OutcomeClientError
	case port.KindCapabilityUnsupported:
		return port.OutcomeCapabilityUnsupported
	case port.KindRouteBudgetExceeded:
		return port.OutcomeRouteBudgetExceeded
	}
	return port.OutcomeServerError
}
