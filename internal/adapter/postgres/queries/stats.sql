-- name: CountJobsReady :one
-- Queued jobs that are due; the time comes from the caller (port.Clock).
SELECT count(*) FROM jobs WHERE status = 'queued' AND run_at <= @now;

-- name: CountOutboxPending :one
SELECT count(*) FROM outbox WHERE published_at IS NULL;

-- name: CountOpenReviewsByPriority :many
SELECT priority, count(*) AS n FROM review_items WHERE status = 'open' GROUP BY priority;

-- name: CountPendingWebhooksByRecipient :many
SELECT recipient_id, count(*) AS n FROM webhook_deliveries WHERE status = 'pending' GROUP BY recipient_id;
