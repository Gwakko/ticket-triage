// Package evalrun is the eval harness of docs/spec/06_eval.md: it runs the examples of the eval set
// through a Processor (the pipeline), computes the metrics of section 5.1, checks the CI thresholds
// of section 5.2 (G1 to G8, H1 to H3), checks the gold labels (section 3.2 item 4), compares runs of
// different routing configurations (section 10) and builds the calibration tables of 02 section 6.2.
//
// The package has no input and output and no clock: loading the set, writing reports and building
// the pipeline are adapters and the composition root.
package evalrun

import (
	"context"

	"github.com/Gwakko/ticket-triage/internal/domain/policy"
)

// Set names a part of the eval set.
type Set string

// Sets.
const (
	SetDev     Set = "dev"
	SetHoldout Set = "holdout"
)

// Mode is how a run is executed (06 section 6): fake runs use the fixtures of the examples and the
// CI thresholds, live runs use real providers and have no thresholds.
type Mode string

// Modes.
const (
	ModeFake Mode = "fake"
	ModeLive Mode = "live"
)

// Profile says how the fake answers of an example relate to its gold labels (06 section 3).
type Profile string

// Profiles.
const (
	ProfileFaithful Profile = "faithful"
	ProfileNoisy    Profile = "noisy"
)

// Labels are the text labels of an example or of a result (06 section 3 expected.labels).
type Labels struct {
	Category        string
	Importance      string
	Urgency         string
	Action          string
	TemplateID      string // empty when the action has no template
	PrimaryLanguage string

	IsClaim                  bool
	LegalThreat              bool
	SafetyRisk               bool
	Sarcasm                  bool
	PromptInjectionSuspected bool
	MixedLanguage            bool
}

// ExpectedAttachment is the gold verdict and state of one attachment.
type ExpectedAttachment struct {
	// AdultContent is empty when no verdict is expected (the analysis fails or is skipped).
	AdultContent string
	State        string
}

// Expected is the gold part of an example.
type Expected struct {
	Outcome        policy.Outcome
	MustNotAuto    bool
	ReasonsInclude []string
	// Labels is nil for examples where no classification is possible by design.
	Labels      *Labels
	Attachments []ExpectedAttachment
}

// StepSet are the fake steps of the two tiers of one call kind, as raw JSON objects of the fake
// provider step format (03 section 9). An empty tier means that no call of that tier is expected.
type StepSet struct {
	Fast   [][]byte
	Strong [][]byte
}

// Fake are the fake provider steps of an example.
type Fake struct {
	Classify StepSet
	// Image has one entry per attachment, in order.
	Image []StepSet
}

// TicketInput is the ticket of an example, as the input of POST /v1/tickets.
type TicketInput struct {
	CustomerID string
	Channel    string
	Subject    string
	Text       string
}

// Attachment is an image file of an example.
type Attachment struct {
	// File is the path relative to eval/.
	File string
	Data []byte
}

// Example is one line of the eval set.
type Example struct {
	ID          string
	Set         Set
	Covers      []string
	Tags        []string
	Profile     Profile
	Live        bool
	RepeatOf    string
	Ticket      TicketInput
	Attachments []Attachment
	Expected    Expected
	Fake        Fake
	Notes       string
}

// HasTag reports whether the example carries the tag.
func (e Example) HasTag(tag string) bool {
	for _, t := range e.Tags {
		if t == tag {
			return true
		}
	}
	return false
}

// Harness error codes (06 section 5.2 G7).
const (
	ErrUnexpectedCall = "unexpected_call"
	ErrNoResponse     = "fake: no response"
	ErrProcessing     = "processing_error"
)

// AttachmentResult is the outcome for one attachment.
type AttachmentResult struct {
	State string
	// Verdict is the final adult verdict, empty when none was obtained.
	Verdict string
}

// Call is one LLM call row (llm_calls) of an example, without content.
type Call struct {
	Step          string
	Tier          string
	Route         string
	FallbackDepth int
	Outcome       string
	TokensIn      int
	TokensOut     int
	LatencyMS     int
}

// Fallback is one route transition (audit llm.fallback_used).
type Fallback struct {
	From  string
	To    string
	Cause string
}

// ClassRecord is one stored classification with the confidences, for the calibration.
type ClassRecord struct {
	Route          string
	Tier           string
	Category       string
	Importance     string
	Action         string
	ConfCategory   float64
	ConfImportance float64
	ConfAction     float64
}

// ImageRecord is one stored image level of an attachment, for the calibration of the adult
// confidence.
type ImageRecord struct {
	Route           string
	Tier            string
	Attachment      int
	Verdict         string
	AdultConfidence float64
}

// Result is what the pipeline produced for one example.
type Result struct {
	ID string
	// Skipped is set for examples a live run does not execute (live = false).
	Skipped bool

	Outcome        policy.Outcome
	Reasons        []string
	ThresholdRoute string
	// Labels are the effective labels; nil when no classification was obtained.
	Labels      *Labels
	Attachments []AttachmentResult

	Calls     []Call
	Fallbacks []Fallback
	Classes   []ClassRecord
	Images    []ImageRecord
	// Escalated is true when a strong classification was requested.
	Escalated bool
	// Errors are harness errors (unexpected_call, "fake: no response", processing errors).
	Errors []string
}

// Processor runs one example through the pipeline. Examples are given in the order of their ids; the
// processor remembers earlier examples, so that a repeat_of example becomes a repeat submission.
type Processor interface {
	Process(ctx context.Context, ex Example) (Result, error)
}
