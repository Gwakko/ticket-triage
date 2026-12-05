# ticket-triage

Customer ticket triage service in Go: classification, image analysis, an automatic-or-human
decision, an audit trail and an outbox with a log or webhook publisher. The specification lives in
`docs/spec/`.

## Webhook delivery

Set `TT_PUBLISHER=webhook` and list the recipients in the file named by `TT_WEBHOOKS_FILE` (start
from `config/webhooks.example.json`). Each recipient has an `id`, an `https://` `url`, the name of
an environment variable that holds its HMAC secret (`secret_env`, at least 32 bytes, name ending in
`_SECRET`), the `events` it takes, and limits (`timeout`, `max_body_bytes`, `max_attempts`).
The worker refuses to start on an invalid file; the error names the JSON path of the problem.

The worker sends no request to loopback, private, link-local, CGNAT, multicast or reserved
addresses, follows no redirects and ignores `HTTP_PROXY`/`HTTPS_PROXY`. For local development a
recipient with `"allow_private_network": true` may use such addresses when
`TT_WEBHOOK_ALLOW_PRIVATE=true` is also set.

### Verifying a delivery on the receiving side

Every request is a `POST` with a JSON envelope
(`event_id`, `event_type`, `occurred_at`, `ticket_id`, `data`) and these headers:

| Header | Meaning |
|---|---|
| `X-TT-Timestamp` | Unix time of the attempt, in seconds |
| `X-TT-Signature` | `v1=` followed by the hex of `HMAC-SHA256(secret, timestamp + "." + raw_body)` |
| `Idempotency-Key`, `X-TT-Event-Id` | the event id; the same on every attempt and for every recipient |
| `X-TT-Delivery-Id` | the id of this delivery; the same on every attempt |
| `X-TT-Event-Type` | the event type |

A receiver must:

1. Read the raw request body, before any JSON parsing or re-serialization.
2. Reject the request when `X-TT-Timestamp` is more than 5 minutes away from its own clock.
3. Compute `HMAC-SHA256(secret, X-TT-Timestamp + "." + raw_body)`, hex-encode it, prefix `v1=`, and
   compare it with `X-TT-Signature` in constant time. Reject the request on a mismatch.
4. Deduplicate by `Idempotency-Key`: delivery is at-least-once, so the same event can arrive again
   after a timeout or an error answer.
5. Answer with a 2xx status. `408`, `429`, `5xx`, timeouts and network errors are retried with a
   growing delay (10 s, 20 s, 40 s, ... up to 1 h, until `max_attempts`); other `4xx` and `3xx`
   answers are final (the delivery goes to the dead letters). The body of your answer is read up to
   64 KiB and discarded.

Example (Go):

```go
func verify(secret []byte, r *http.Request, body []byte, now time.Time) bool {
	ts, err := strconv.ParseInt(r.Header.Get("X-TT-Timestamp"), 10, 64)
	if err != nil || now.Sub(time.Unix(ts, 0)).Abs() > 5*time.Minute {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(r.Header.Get("X-TT-Timestamp") + "."))
	mac.Write(body)
	want := "v1=" + hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(want), []byte(r.Header.Get("X-TT-Signature")))
}
```

### Dead letters and manual redelivery

A delivery that will not be retried gets `status = 'dead'`, a row in `webhook_dead_letters` with the
reason (`max_attempts`, `rejected_by_recipient`, `payload_too_large`, `recipient_removed`,
`blocked_address`) and an audit record `webhook.dead_lettered`. Automatic redelivery is out of
scope. To send a dead delivery again after fixing the recipient, return it to `pending` by hand:

```sql
BEGIN;
UPDATE webhook_deliveries
   SET status = 'pending', attempts = 0, next_attempt_at = now(), last_error_code = NULL, updated_at = now()
 WHERE id = '<delivery id>' AND status = 'dead';
DELETE FROM webhook_dead_letters WHERE delivery_id = '<delivery id>';
COMMIT;
```
