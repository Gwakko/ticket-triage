package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/adapter/clock"
	"github.com/Gwakko/ticket-triage/internal/adapter/imaging"
	"github.com/Gwakko/ticket-triage/internal/adapter/injection"
	"github.com/Gwakko/ticket-triage/internal/adapter/llm/fake"
	"github.com/Gwakko/ticket-triage/internal/adapter/pii"
	"github.com/Gwakko/ticket-triage/internal/config"
	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/domain/ticket"
	"github.com/Gwakko/ticket-triage/internal/testkit/memstore"
	"github.com/Gwakko/ticket-triage/internal/usecase/evalrun"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/processticket"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
	"github.com/Gwakko/ticket-triage/internal/usecase/triage"
)

// evalStart is the first instant of the fake clock of an example run.
var evalStart = time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)

// Audit actions and detail keys the harness reads from the audit trail of an example (01 section 5.6).
const (
	auditFallbackUsed = "llm.fallback_used"
	auditEscalated    = "ticket.escalated"
	detailFrom        = "from_route"
	detailTo          = "to_route"
	detailCause       = "cause"
)

// evalClock is a manually advanced port.Clock: the harness advances it for the pauses between
// retries, so a fake run takes no wall time.
type evalClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *evalClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *evalClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func (c *evalClock) AdvanceTo(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if t.After(c.now) {
		c.now = t
	}
}

// memBlobs is an in-memory port.BlobStore.
type memBlobs struct {
	mu sync.Mutex
	m  map[string][]byte
}

func (b *memBlobs) Put(_ context.Context, key string, data []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.m == nil {
		b.m = map[string][]byte{}
	}
	b.m[key] = bytes.Clone(data)
	return nil
}

func (b *memBlobs) Get(_ context.Context, key string) ([]byte, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	data, ok := b.m[key]
	if !ok {
		return nil, port.ErrBlobNotFound
	}
	return bytes.Clone(data), nil
}

func (b *memBlobs) Delete(_ context.Context, key string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.m, key)
	return nil
}

// evalProcessor runs the examples of the eval set through the same job handler as the worker
// (processticket over the analyzer registry built from the routing configuration), on an in-memory
// store: no PostgreSQL and no HTTP (06 section 6). Every example gets its own store and, in fake mode,
// its own registry, clock and circuit breakers, so that examples cannot influence each other.
type evalProcessor struct {
	cfg    config.Config
	rc     routing.Config
	pc     policy.Config
	mode   evalrun.Mode
	logger *slog.Logger
	// live is the registry shared by all examples of a live run.
	live *Analyzers

	mu      sync.Mutex
	sources map[string]evalSource
}

// evalSource keeps what a repeat example needs from the example it repeats.
type evalSource struct {
	ticketID uuid.UUID
	classes  []classification.Classification
}

var _ evalrun.Processor = (*evalProcessor)(nil)

func newEvalProcessor(cfg config.Config, rc routing.Config, pc policy.Config, mode evalrun.Mode, live *Analyzers) *evalProcessor {
	return &evalProcessor{
		cfg: cfg, rc: rc, pc: pc, mode: mode, live: live, logger: slog.New(slog.DiscardHandler),
		sources: map[string]evalSource{},
	}
}

// zeroJitter removes the randomness of the retry pauses: a fake run is deterministic.
type zeroJitter struct{}

func (zeroJitter) Float64() float64 { return 0 }

// Process implements evalrun.Processor.
func (p *evalProcessor) Process(ctx context.Context, ex evalrun.Example) (evalrun.Result, error) {
	var (
		clk   port.Clock = clock.System{}
		fclk  *evalClock
		store = memstore.New()
		blobs = &memBlobs{}
		fx    *exampleFixtures
		reg   port.AnalyzerRegistry
	)
	if p.mode == evalrun.ModeFake {
		fclk = &evalClock{now: evalStart}
		clk = fclk
		fx = newExampleFixtures(ex)
		cfg := p.cfg
		cfg.LLMVerifyModels = config.VerifyOff
		an, err := BuildAnalyzers(ctx, cfg, p.rc, clk, p.logger,
			WithFakeFixtures(fx.addClient),
			WithRetryPause(func(_ context.Context, d time.Duration) error { fclk.Advance(d); return nil }),
			WithJitter(zeroJitter{}))
		if err != nil {
			return evalrun.Result{}, fmt.Errorf("build analyzers: %w", err)
		}
		reg = fx.wrap(an.Registry)
	} else {
		reg = p.live.Registry
	}

	tk, atts, err := p.seed(ctx, store, blobs, clk, ex)
	if err != nil {
		return evalrun.Result{}, err
	}
	if fx != nil {
		for i, a := range atts {
			fx.attachmentIndex[a.ID] = i
		}
	}
	handler, err := p.handler(store, blobs, clk, reg, len(atts) > 0)
	if err != nil {
		return evalrun.Result{}, err
	}
	if err := p.drive(ctx, handler, store, clk, fclk, tk); err != nil {
		return evalrun.Result{}, err
	}
	res := p.collect(store, tk, atts)
	if fx != nil {
		res.Errors = append(res.Errors, fx.errors()...)
	}
	p.mu.Lock()
	p.sources[ex.ID] = evalSource{ticketID: tk.ID, classes: classesOf(store, tk.ID)}
	p.mu.Unlock()
	return res, nil
}

// seed stores the ticket, its attachments, its job and, for a repeat example, the classification of
// the example it repeats.
func (p *evalProcessor) seed(ctx context.Context, store *memstore.Store, blobs *memBlobs, clk port.Clock, ex evalrun.Example) (ticket.Ticket, []attachment.Attachment, error) {
	now := clk.Now()
	id, err := uuid.NewV7()
	if err != nil {
		return ticket.Ticket{}, nil, err
	}
	hashes := make([][32]byte, len(ex.Attachments))
	for i, a := range ex.Attachments {
		hashes[i] = sha256.Sum256(a.Data)
	}
	t, err := ticket.NewTicket(ticket.NewParams{
		ID: id, CustomerID: ex.Ticket.CustomerID, Channel: ex.Ticket.Channel, Subject: ex.Ticket.Subject, Text: ex.Ticket.Text,
		IdempotencyKey: "eval-" + ex.ID, SubmittedBy: "eval", RequestSHA256: sha256.Sum256([]byte(ex.ID)),
		AttachmentSHA256: hashes, MaxProcessing: p.cfg.TicketMaxProcessing,
	}, now)
	if err != nil {
		return ticket.Ticket{}, nil, fmt.Errorf("the ticket is not accepted by the intake rules: %w", err)
	}
	if ex.RepeatOf != "" {
		p.mu.Lock()
		src, ok := p.sources[ex.RepeatOf]
		p.mu.Unlock()
		if ok {
			t.DuplicateOf = &src.ticketID
			for _, c := range src.classes {
				store.AddClassification(src.ticketID, c, now)
			}
		}
	}
	inspector := imaging.Inspector{}
	var atts []attachment.Attachment
	for i, a := range ex.Attachments {
		info, err := inspector.Inspect(a.Data)
		if err != nil {
			return ticket.Ticket{}, nil, fmt.Errorf("attachment %d is not accepted by the intake rules: %w", i, err)
		}
		aid, err := uuid.NewV7()
		if err != nil {
			return ticket.Ticket{}, nil, err
		}
		att, err := attachment.New(attachment.NewParams{
			ID: aid, TicketID: t.ID, Ordinal: i, Filename: path.Base(a.File), DeclaredMediaType: string(info.MediaType),
			DetectedMediaType: info.MediaType, OriginalSHA256: hashes[i], OriginalSize: int64(len(a.Data)),
			Width: info.Width, Height: info.Height,
		})
		if err != nil {
			return ticket.Ticket{}, nil, fmt.Errorf("attachment %d is not valid: %w", i, err)
		}
		key := "original/" + aid.String()
		if err := blobs.Put(ctx, key, a.Data); err != nil {
			return ticket.Ticket{}, nil, err
		}
		store.AddAttachment(port.AttachmentRecord{Attachment: att, OriginalBlobKey: key})
		atts = append(atts, att)
	}
	jobID, err := uuid.NewV7()
	if err != nil {
		return ticket.Ticket{}, nil, err
	}
	err = store.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		if err := tx.Tickets.Insert(ctx, t); err != nil {
			return err
		}
		return tx.Jobs.EnqueueProcessTicket(ctx, port.NewJob{ID: jobID, TicketID: t.ID, MaxAttempts: p.cfg.JobMaxAttempts, RunAt: now, CreatedAt: now})
	})
	if err != nil {
		return ticket.Ticket{}, nil, fmt.Errorf("store the ticket: %w", err)
	}
	return t, atts, nil
}

func (p *evalProcessor) handler(store *memstore.Store, blobs *memBlobs, clk port.Clock, reg port.AnalyzerRegistry, withImages bool) (*processticket.Handler, error) {
	d := processticket.Deps{
		Tx: store, Clock: clk, IDs: memstore.IDs{}, Logger: p.logger,
		Config: processticket.Config{TokenBudget: p.cfg.TokenBudgetPerTicket},
		Policy: p.pc,
		Triage: triage.Deps{
			Registry: reg, Routing: p.rc, Masker: pii.New(), Injection: injection.New(), Clock: clk, Logger: p.logger,
			Config: triage.Config{MaxTextRunes: p.cfg.LLMMaxTextRunes},
		},
	}
	if withImages && p.rc.StageConfigured(routing.StageImageAnalyze) {
		d.Images = &processticket.ImageDeps{Blobs: blobs, Sanitizer: imaging.NewService(p.cfg.ImageMaxLongEdge)}
	}
	h, err := processticket.New(d)
	if err != nil {
		return nil, fmt.Errorf("build job handler: %w", err)
	}
	return h, nil
}

// drive plays the job runner for one ticket: it leases the job, calls the handler and applies the
// retry rules of 03 section 5.3 (counted and uncounted failures, the terminal finalization on the
// last attempt) until the job is finished.
func (p *evalProcessor) drive(ctx context.Context, h *processticket.Handler, store *memstore.Store, clk port.Clock, fclk *evalClock, t ticket.Ticket) error {
	token, err := uuid.NewV7()
	if err != nil {
		return err
	}
	job := store.LeaseJob(t.ID, token)
	attempts := 1
	deadline := clk.Now().Add(p.cfg.TicketMaxProcessing)
	for range maxDriveSteps {
		leased := port.LeasedJob{
			ID: job.ID, Kind: "process_ticket", TicketID: t.ID, Attempts: attempts, MaxAttempts: p.cfg.JobMaxAttempts,
			RunAt: evalStart, LeaseOwner: "eval", LeaseToken: token, LeaseUntil: clk.Now().Add(evalLease),
		}
		err := h.Handle(ctx, leased)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		code, uncounted, retryAt := port.JobCodeFailed, false, time.Time{}
		var jf *port.JobFailure
		if errors.As(err, &jf) {
			code, uncounted, retryAt = jf.Code, jf.Uncounted, jf.RetryAt
		}
		switch {
		case uncounted && !clk.Now().Before(deadline):
			// The processing budget of the ticket is spent (03 section 8.1, S3/S5).
			return h.Exhausted(ctx, leased, codeProcessingTimeout)
		case uncounted:
			if fclk != nil {
				fclk.AdvanceTo(retryAt)
			} else if err := sleepUntil(ctx, retryAt, clk); err != nil {
				return err
			}
		case attempts >= p.cfg.JobMaxAttempts:
			return h.Exhausted(ctx, leased, code)
		default:
			attempts++
		}
	}
	return errors.New("the job did not finish: too many retries")
}

// maxDriveSteps bounds the runs of one job; the processing budget normally ends it much sooner.
const maxDriveSteps = 100000

// codeProcessingTimeout ends a job whose ticket used up TT_TICKET_MAX_PROCESSING (03 section 5.3).
const codeProcessingTimeout = "processing_timeout"

// evalLease is the lease the harness gives its single job; nothing renews or expires it.
const evalLease = time.Hour

// maxLiveWait bounds the wait for the retry time of an uncounted failure in a live run.
const maxLiveWait = 30 * time.Second

func sleepUntil(ctx context.Context, at time.Time, clk port.Clock) error {
	wait := min(at.Sub(clk.Now()), maxLiveWait)
	if wait <= 0 {
		return nil
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// classesOf returns the classifications stored for a ticket, fast first.
func classesOf(store *memstore.Store, id uuid.UUID) []classification.Classification {
	var out []classification.Classification
	for _, row := range store.Classifications {
		if row.TicketID == id {
			out = append(out, row.Classification)
		}
	}
	slices.SortStableFunc(out, func(a, b classification.Classification) int {
		return strings.Compare(string(a.Meta.Tier), string(b.Meta.Tier))
	})
	return out
}

// collect reads what the pipeline stored for the ticket.
func (p *evalProcessor) collect(store *memstore.Store, t ticket.Ticket, atts []attachment.Attachment) evalrun.Result {
	var res evalrun.Result
	var dec *port.NewDecision
	for i := range store.Decisions {
		if store.Decisions[i].TicketID == t.ID {
			dec = &store.Decisions[i]
		}
	}
	if dec == nil {
		res.Errors = append(res.Errors, evalrun.ErrProcessing+": no decision was stored")
		return res
	}
	d := dec.Decision
	res.Outcome = d.Outcome
	for _, r := range d.Reasons {
		res.Reasons = append(res.Reasons, string(r))
	}
	if d.ThresholdRoute != nil {
		res.ThresholdRoute = string(*d.ThresholdRoute)
	}

	var fast, strong *classification.Classification
	for _, c := range classesOf(store, t.ID) {
		c := c
		switch c.Meta.Tier {
		case resultmeta.TierFast:
			fast = &c
		case resultmeta.TierStrong:
			strong = &c
		}
		res.Classes = append(res.Classes, evalrun.ClassRecord{
			Route: string(c.Meta.RouteID), Tier: string(c.Meta.Tier), Category: string(c.Category), Importance: string(c.Importance),
			Action: string(c.Action), ConfCategory: c.Confidence.Category, ConfImportance: c.Confidence.Importance, ConfAction: c.Confidence.Action,
		})
	}
	if d.EffectiveTier != nil && fast != nil {
		res.Labels = effectiveLabels(fast, strong)
	}

	index := map[uuid.UUID]int{}
	for i, a := range atts {
		index[a.ID] = i
	}
	res.Attachments = make([]evalrun.AttachmentResult, len(atts))
	for _, rec := range store.Records {
		i, ok := index[rec.ID]
		if !ok {
			continue
		}
		ar := evalrun.AttachmentResult{State: string(rec.State)}
		if rec.FinalVerdict != nil {
			ar.Verdict = string(*rec.FinalVerdict)
		}
		res.Attachments[i] = ar
	}
	for _, lv := range store.ImageLevels {
		i, ok := index[lv.AttachmentID]
		if !ok {
			continue
		}
		switch {
		case lv.Analysis != nil:
			res.Images = append(res.Images, evalrun.ImageRecord{
				Route: string(lv.Analysis.Meta.RouteID), Tier: string(lv.Tier), Attachment: i,
				Verdict: string(lv.Analysis.AdultContent), AdultConfidence: lv.Analysis.AdultConfidence,
			})
		case lv.AdultCheck != nil:
			res.Images = append(res.Images, evalrun.ImageRecord{
				Route: string(lv.AdultCheck.Meta.RouteID), Tier: string(lv.Tier), Attachment: i,
				Verdict: string(lv.AdultCheck.AdultContent), AdultConfidence: lv.AdultCheck.AdultConfidence,
			})
		}
	}

	for _, c := range store.LLMCalls {
		if c.TicketID != t.ID {
			continue
		}
		res.Calls = append(res.Calls, evalrun.Call{
			Step: c.Step, Tier: string(c.Tier), Route: string(c.RouteID), FallbackDepth: c.FallbackDepth, Outcome: string(c.Outcome),
			TokensIn: c.InputTokens, TokensOut: c.OutputTokens, LatencyMS: c.LatencyMS,
		})
	}
	for _, e := range store.Audit {
		if e.TicketID == nil || *e.TicketID != t.ID {
			continue
		}
		switch e.Action {
		case auditFallbackUsed:
			res.Fallbacks = append(res.Fallbacks, evalrun.Fallback{From: e.Details[detailFrom], To: e.Details[detailTo], Cause: e.Details[detailCause]})
		case auditEscalated:
			res.Escalated = true
		}
	}
	if strong != nil {
		res.Escalated = true
	}
	return res
}

// effectiveLabels are the labels of 02 section 1.1 with the flags the policy labels do not carry.
func effectiveLabels(fast, strong *classification.Classification) *evalrun.Labels {
	l := policy.EffectiveLabels(fast, strong)
	out := &evalrun.Labels{
		Category: string(l.Category), Importance: string(l.Importance), Urgency: string(l.Urgency), Action: string(l.Action),
		PrimaryLanguage: string(l.PrimaryLanguage), IsClaim: l.IsClaim,
	}
	if l.TemplateID != nil {
		out.TemplateID = string(*l.TemplateID)
	}
	for _, c := range []*classification.Classification{fast, strong} {
		if c == nil {
			continue
		}
		out.LegalThreat = out.LegalThreat || c.LegalThreat
		out.SafetyRisk = out.SafetyRisk || c.SafetyRisk
		out.Sarcasm = out.Sarcasm || c.Sarcasm
		out.PromptInjectionSuspected = out.PromptInjectionSuspected || c.PromptInjectionSuspected
		out.MixedLanguage = out.MixedLanguage || c.MixedLanguage
	}
	return out
}

// exampleFixtures loads the fake steps of one example into the fake provider instances the moment
// the request that identifies their key is known (the key depends on the masked text and on the
// sanitized image, 03 section 9), and reports calls the example does not expect.
type exampleFixtures struct {
	ex              evalrun.Example
	attachmentIndex map[uuid.UUID]int

	mu         sync.Mutex
	clients    []*fake.Client
	registered map[string]bool
	problems   []string
}

func newExampleFixtures(ex evalrun.Example) *exampleFixtures {
	return &exampleFixtures{ex: ex, attachmentIndex: map[uuid.UUID]int{}, registered: map[string]bool{}}
}

func (f *exampleFixtures) addClient(_ string, c *fake.Client) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clients = append(f.clients, c)
}

func (f *exampleFixtures) errors() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.problems)
}

func (f *exampleFixtures) problem(code string) {
	if !slices.Contains(f.problems, code) {
		f.problems = append(f.problems, code)
	}
}

// stepsFor selects the raw steps the example gives for a request, and whether any exist.
func (f *exampleFixtures) stepsFor(stage string, tier resultmeta.Tier, attachment *uuid.UUID) [][]byte {
	switch routing.Stage(stage) {
	case routing.StageTicketClassify, routing.StageTicketEscalate:
		if tier == resultmeta.TierStrong {
			return f.ex.Fake.Classify.Strong
		}
		return f.ex.Fake.Classify.Fast
	case routing.StageImageAnalyze, routing.StageImageEscalate:
		if attachment == nil {
			return nil
		}
		i, ok := f.attachmentIndex[*attachment]
		if !ok || i >= len(f.ex.Fake.Image) {
			return nil
		}
		if tier == resultmeta.TierStrong {
			return f.ex.Fake.Image[i].Strong
		}
		return f.ex.Fake.Image[i].Fast
	}
	return nil // image_adult_check has no fixtures in the eval set
}

// prepare registers the steps for the key of a request, once per key, in every fake instance, and
// returns the key.
func (f *exampleFixtures) prepare(key, stage string, tier resultmeta.Tier, attachment *uuid.UUID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.registered[key] {
		return
	}
	raw := f.stepsFor(stage, tier, attachment)
	if len(raw) == 0 {
		return // no steps: the call is unexpected, the fake answers "no response"
	}
	steps := make([]fake.Step, len(raw))
	for i, r := range raw {
		dec := json.NewDecoder(bytes.NewReader(r))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&steps[i]); err != nil {
			f.problem(evalrun.ErrProcessing + ": a fake step of the example is not valid")
			return
		}
	}
	for _, c := range f.clients {
		if err := c.SetSteps(key, steps); err != nil {
			f.problem(evalrun.ErrProcessing + ": " + err.Error())
			return
		}
	}
	f.registered[key] = true
}

// check turns the "no response" error of the fake into a harness error.
func (f *exampleFixtures) check(key string, err error) {
	var nr *fake.NoResponseError
	if err == nil || !errors.As(err, &nr) {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.registered[key] {
		f.problem(evalrun.ErrNoResponse)
	} else {
		f.problem(evalrun.ErrUnexpectedCall)
	}
}

func (f *exampleFixtures) wrap(inner port.AnalyzerRegistry) port.AnalyzerRegistry {
	return fixtureRegistry{inner: inner, fx: f}
}

type fixtureRegistry struct {
	inner port.AnalyzerRegistry
	fx    *exampleFixtures
}

func (r fixtureRegistry) Text(route resultmeta.RouteID) (port.TextAnalyzer, error) {
	a, err := r.inner.Text(route)
	if err != nil {
		return nil, err
	}
	return fixtureText{inner: a, fx: r.fx}, nil
}

func (r fixtureRegistry) Image(route resultmeta.RouteID) (port.ImageAnalyzer, error) {
	a, err := r.inner.Image(route)
	if err != nil {
		return nil, err
	}
	return fixtureImage{inner: a, fx: r.fx}, nil
}

type fixtureText struct {
	inner port.TextAnalyzer
	fx    *exampleFixtures
}

func (a fixtureText) AnalyzeText(ctx context.Context, req port.TextRequest) (port.ModelResponse, error) {
	key := fake.TextKey(req)
	a.fx.prepare(key, req.Trace.Stage, req.Trace.Tier, req.Trace.AttachmentID)
	resp, err := a.inner.AnalyzeText(ctx, req)
	a.fx.check(key, err)
	return resp, err
}

type fixtureImage struct {
	inner port.ImageAnalyzer
	fx    *exampleFixtures
}

func (a fixtureImage) AnalyzeImage(ctx context.Context, req port.ImageRequest) (port.ModelResponse, error) {
	key := fake.ImageKey(req)
	a.fx.prepare(key, req.Trace.Stage, req.Trace.Tier, req.Trace.AttachmentID)
	resp, err := a.inner.AnalyzeImage(ctx, req)
	a.fx.check(key, err)
	return resp, err
}
