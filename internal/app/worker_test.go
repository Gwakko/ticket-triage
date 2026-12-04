package app

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/config"
)

// TT_PUBLISHER=webhook is accepted by config but has no publisher before M7.2: the worker must not start.
func TestBuildWorker_RefusesAPublisherThatDoesNotExistYet(t *testing.T) {
	_, err := BuildWorker(config.Config{DBURL: "postgres://tt@localhost/tt", Publisher: config.PublisherWebhook})
	require.ErrorContains(t, err, "TT_PUBLISHER=webhook")
}
