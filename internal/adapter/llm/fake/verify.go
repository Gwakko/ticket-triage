package fake

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

// ModelListing is what the fake "Models API" reports about one model.
type ModelListing struct {
	Capabilities []routing.Capability
	// MaxTokens is the model output limit; 0 means no limit is reported.
	MaxTokens int
}

// SetModelListing makes the instance answer model verification (port.ModelVerifier) from the given
// listing, as a provider's Models API would. A model that is not in the listing is a mismatch.
// Without a listing and without SetModelsUnavailable the instance confirms every model: the fake
// has no API to disagree with the catalog.
func (c *Client) SetModelListing(listing map[string]ModelListing) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.listing = listing
	c.listingErr = nil
}

// SetModelsUnavailable makes verification fail with err, as when the Models API cannot be reached.
func (c *Client) SetModelsUnavailable(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.listing = nil
	c.listingErr = err
}

var _ port.ModelVerifier = (*Client)(nil)

// VerifyModel implements port.ModelVerifier.
func (c *Client) VerifyModel(ctx context.Context, model string, want port.ModelExpectation) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	listing, listErr := c.listing, c.listingErr
	c.mu.Unlock()
	if listErr != nil {
		return fmt.Errorf("fake models api unavailable: %w", listErr)
	}
	if listing == nil {
		return nil
	}
	got, ok := listing[model]
	if !ok {
		return fmt.Errorf("model %q is not listed: %w", model, port.ErrModelMismatch)
	}
	for _, w := range want.Capabilities {
		if !slices.Contains(got.Capabilities, w) {
			return fmt.Errorf("model %q lacks capability %q: %w", model, w, port.ErrModelMismatch)
		}
	}
	if got.MaxTokens > 0 && want.MaxTokens > got.MaxTokens {
		return fmt.Errorf("model %q allows %d output tokens, the route asks for %d: %w",
			model, got.MaxTokens, want.MaxTokens, port.ErrModelMismatch)
	}
	return nil
}

// ErrModelsDown is a ready-made error for SetModelsUnavailable in tests.
var ErrModelsDown = errors.New("connection refused")
