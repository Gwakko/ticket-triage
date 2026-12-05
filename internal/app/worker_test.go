package app

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/config"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

// TT_PUBLISHER=webhook is accepted by config but has no publisher before M7.2: the worker must not start.
func TestBuildWorker_RefusesAPublisherThatDoesNotExistYet(t *testing.T) {
	_, err := BuildWorker(context.Background(), config.Config{DBURL: "postgres://tt@localhost/tt", Publisher: config.PublisherWebhook},
		loadRouting(t, "routing.fake.json"), loadPolicy(t))
	require.ErrorContains(t, err, "TT_PUBLISHER=webhook")
}

// V10 stops the start: a routing whose stage route has no thresholds in the policy is refused by
// both binaries before anything is opened.
func TestBuildWorkerAndAPI_RefuseRoutingWithoutPolicyThresholds(t *testing.T) {
	rc := loadRouting(t, "routing.fake.json")
	pc := loadPolicy(t)
	delete(pc.Routes, "fake.fast.classify")
	cfg := config.Config{DBURL: "postgres://tt@localhost/tt", BlobDir: t.TempDir(), Publisher: config.PublisherLog}

	_, err := BuildWorker(context.Background(), cfg, rc, pc)
	var errs routing.Errors
	require.ErrorAs(t, err, &errs)
	require.True(t, errs.Contains(routing.CodeRouteThresholdsMissing, "stages.ticket_classify"), "%v", err)

	_, err = BuildAPI(cfg, rc, pc)
	require.ErrorAs(t, err, &errs)
	require.True(t, errs.Contains(routing.CodeRouteThresholdsMissing, "stages.ticket_classify"), "%v", err)
}
