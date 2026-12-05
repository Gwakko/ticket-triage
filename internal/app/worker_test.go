package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/config"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

// TT_PUBLISHER=webhook needs a valid recipients file: a missing or broken file stops the start
// (03 section 10.2), before anything is opened.
func TestBuildWorker_WebhookPublisherNeedsAValidRecipientsFile(t *testing.T) {
	cfg := config.Config{DBURL: "postgres://tt@localhost/tt", Publisher: config.PublisherWebhook, WebhooksFile: filepath.Join(t.TempDir(), "missing.json")}
	_, err := BuildWorker(context.Background(), cfg, loadRouting(t, "routing.fake.json"), loadPolicy(t))
	require.ErrorContains(t, err, "TT_PUBLISHER=webhook")
	require.ErrorContains(t, err, "webhooks file")

	bad := filepath.Join(t.TempDir(), "webhooks.json")
	require.NoError(t, os.WriteFile(bad, []byte(`{"recipients":[{"id":"crm","url":"http://x.example/h","secret_env":"X_SECRET","events":["ticket.nope"]}]}`), 0o600))
	cfg.WebhooksFile = bad
	_, err = BuildWorker(context.Background(), cfg, loadRouting(t, "routing.fake.json"), loadPolicy(t),
		WithWebhookSecrets(func(string) (string, bool) { return strings.Repeat("s", 32), true }))
	require.ErrorContains(t, err, "recipients[0].events[0]")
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
