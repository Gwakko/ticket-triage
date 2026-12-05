package app

import (
	"fmt"

	webhookpublisher "github.com/Gwakko/ticket-triage/internal/adapter/publisher/webhook"
	"github.com/Gwakko/ticket-triage/internal/config"
	"github.com/Gwakko/ticket-triage/internal/usecase/dispatchwebhooks"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// loadWebhooks returns the recipients: the injected ones (tests) or TT_WEBHOOKS_FILE, validated
// with the secrets of the environment (00 section 7, 03 section 10.2). An error stops the start.
func loadWebhooks(cfg config.Config, o *workerOptions) (config.Webhooks, error) {
	if o.webhooks != nil {
		return *o.webhooks, nil
	}
	secrets := o.whSecrets
	if secrets == nil {
		secrets = config.EnvSecrets
	}
	wh, err := config.LoadWebhooks(cfg.WebhooksFile, secrets, cfg.WebhookAllowPrivate)
	if err != nil {
		return config.Webhooks{}, fmt.Errorf("TT_PUBLISHER=webhook: %w", err)
	}
	return wh, nil
}

// webhookSubscriptions are the enabled recipients with their event types, for the publisher.
func webhookSubscriptions(wh config.Webhooks) []webhookpublisher.Subscription {
	var subs []webhookpublisher.Subscription
	for _, r := range wh.Recipients {
		if r.Enabled {
			subs = append(subs, webhookpublisher.Subscription{ID: r.ID, Events: r.Events})
		}
	}
	return subs
}

// dispatchRecipients are all configured recipients, for the dispatcher (a recipient that is gone or
// disabled sends its pending deliveries to the dead letters).
func dispatchRecipients(wh config.Webhooks) []dispatchwebhooks.Recipient {
	out := make([]dispatchwebhooks.Recipient, 0, len(wh.Recipients))
	for _, r := range wh.Recipients {
		out = append(out, dispatchwebhooks.Recipient{ID: r.ID, Timeout: r.Timeout, MaxAttempts: r.MaxAttempts, Enabled: r.Enabled})
	}
	return out
}

// webhookSender is the HTTP sender built from the recipients; the secrets read by internal/config
// are passed explicitly here and nowhere else.
func webhookSender(cfg config.Config, wh config.Webhooks, o *workerOptions) port.WebhookSender {
	if o.whSender != nil {
		return o.whSender
	}
	recs := make([]webhookpublisher.Recipient, 0, len(wh.Recipients))
	for _, r := range wh.Recipients {
		if !r.Enabled {
			continue
		}
		recs = append(recs, webhookpublisher.Recipient{
			ID: r.ID, URL: r.URL, Secret: r.Secret.Reveal(), Timeout: r.Timeout,
			MaxBodyBytes: r.MaxBodyBytes, AllowPrivate: r.AllowPrivate,
		})
	}
	return webhookpublisher.NewSender(webhookpublisher.SenderConfig{Recipients: recs, AllowPrivate: cfg.WebhookAllowPrivate})
}
