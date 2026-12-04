//go:build integration

package postgres_test

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	blobfs "github.com/Gwakko/ticket-triage/internal/adapter/blobstore/fs"
	"github.com/Gwakko/ticket-triage/internal/adapter/idgen"
	"github.com/Gwakko/ticket-triage/internal/adapter/imaging"
	"github.com/Gwakko/ticket-triage/internal/adapter/postgres"
	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/testkit"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/submitticket"
)

type intake struct {
	uc    *submitticket.UseCase
	pool  *pgxpool.Pool
	clock *testkit.FakeClock
	blobs *blobfs.Store
}

func newIntake(t *testing.T) *intake {
	t.Helper()
	pool := testkit.NewDB(t)
	blobs, err := blobfs.New(t.TempDir())
	require.NoError(t, err)
	clock := testkit.NewFakeClock(time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC))
	uc := submitticket.New(submitticket.Deps{
		Tx: postgres.NewStore(pool), Blobs: blobs, Images: imaging.Inspector{}, Clock: clock, IDs: idgen.UUIDv7{},
		Config: submitticket.Config{MaxProcessing: 2 * time.Hour, JobMaxAttempts: 5},
	})
	return &intake{uc: uc, pool: pool, clock: clock, blobs: blobs}
}

func pngFile(t *testing.T, name string, w, h int) submitticket.AttachmentInput {
	t.Helper()
	var b bytes.Buffer
	require.NoError(t, png.Encode(&b, image.NewGray(image.Rect(0, 0, w, h))))
	return submitticket.AttachmentInput{Filename: name, DeclaredMediaType: "image/png", Data: b.Bytes()}
}

func submitInput(key, text string, files ...submitticket.AttachmentInput) submitticket.Input {
	return submitticket.Input{
		Actor:          port.Actor{KeyName: "intake-a", Role: port.RoleIntake},
		IdempotencyKey: key,
		CustomerID:     "cust-1",
		Channel:        "email",
		Text:           text,
		Attachments:    files,
	}
}

func count(t *testing.T, pool *pgxpool.Pool, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, pool.QueryRow(context.Background(), query, args...).Scan(&n))
	return n
}

func TestSubmit_WritesTicketAttachmentsJobAuditAndOutbox(t *testing.T) {
	ctx := context.Background()
	in := newIntake(t)

	out, err := in.uc.Execute(ctx, submitInput("key-00000001", "hello", pngFile(t, "a.png", 20, 10), pngFile(t, "b.png", 30, 30)))
	require.NoError(t, err)

	require.Equal(t, 1, count(t, in.pool, `SELECT count(*) FROM tickets WHERE id = $1 AND status = 'queued' AND attachment_count = 2`, out.TicketID))
	require.Equal(t, 2, count(t, in.pool, `SELECT count(*) FROM attachments WHERE ticket_id = $1 AND state = 'pending' AND original_blob_key = 'original/' || id::text`, out.TicketID))
	require.Equal(t, 1, count(t, in.pool, `SELECT count(*) FROM jobs WHERE ticket_id = $1 AND kind = 'process_ticket' AND status = 'queued' AND max_attempts = 5 AND run_at = $2`, out.TicketID, out.CreatedAt))
	require.Equal(t, 1, count(t, in.pool, `SELECT count(*) FROM audit_log WHERE ticket_id = $1 AND action = 'ticket.received' AND actor_type = 'api_key' AND actor_id = 'intake-a' AND details->>'idempotency_replayed' = 'false'`, out.TicketID))
	require.Equal(t, 1, count(t, in.pool, `SELECT count(*) FROM outbox WHERE aggregate_id = $1 AND event_type = 'ticket.received' AND published_at IS NULL AND payload->>'channel' = 'email' AND (payload->>'attachment_count')::int = 2`, out.TicketID))

	var key string
	require.NoError(t, in.pool.QueryRow(ctx, `SELECT original_blob_key FROM attachments WHERE ticket_id = $1 AND ordinal = 0`, out.TicketID).Scan(&key))
	data, err := in.blobs.Get(ctx, key)
	require.NoError(t, err)
	require.Equal(t, pngFile(t, "a.png", 20, 10).Data, data)
}

func TestSubmit_ReplayCreatesNoSecondJob(t *testing.T) {
	ctx := context.Background()
	in := newIntake(t)
	first, err := in.uc.Execute(ctx, submitInput("key-00000001", "hello"))
	require.NoError(t, err)
	again, err := in.uc.Execute(ctx, submitInput("key-00000001", "hello"))
	require.NoError(t, err)

	require.True(t, again.Replayed)
	require.Equal(t, first.TicketID, again.TicketID)
	require.Equal(t, 1, count(t, in.pool, `SELECT count(*) FROM tickets`))
	require.Equal(t, 1, count(t, in.pool, `SELECT count(*) FROM jobs`))
	require.Equal(t, 1, count(t, in.pool, `SELECT count(*) FROM outbox`))
}

// Covers: EC-03
func TestSubmit_ConcurrentDuplicatesCreateOneTicket(t *testing.T) {
	ctx := context.Background()
	in := newIntake(t)

	for rep := 0; rep < 20; rep++ {
		key := fmt.Sprintf("race-key-%08d", rep)
		var (
			wg      sync.WaitGroup
			barrier = make(chan struct{})
			outs    [2]submitticket.Output
			errs    [2]error
		)
		for i := range outs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-barrier
				outs[i], errs[i] = in.uc.Execute(ctx, submitInput(key, "same request", pngFile(t, "a.png", 16, 16)))
			}()
		}
		close(barrier)
		wg.Wait()

		require.NoError(t, errs[0], "rep %d", rep)
		require.NoError(t, errs[1], "rep %d", rep)
		require.Equal(t, outs[0].TicketID, outs[1].TicketID, "rep %d: both callers see one ticket", rep)
		require.NotEqual(t, outs[0].Replayed, outs[1].Replayed, "rep %d: exactly one caller created it", rep)
		require.Equal(t, 1, count(t, in.pool, `SELECT count(*) FROM tickets WHERE idempotency_key = $1`, key), "rep %d", rep)
		require.Equal(t, 1, count(t, in.pool, `SELECT count(*) FROM jobs WHERE ticket_id = $1`, outs[0].TicketID), "rep %d", rep)
		require.Equal(t, 1, count(t, in.pool, `SELECT count(*) FROM attachments WHERE ticket_id = $1`, outs[0].TicketID), "rep %d", rep)
	}
}

func TestSubmit_DuplicateWindowIs24HoursOnTheFakeClock(t *testing.T) {
	ctx := context.Background()
	in := newIntake(t)
	first, err := in.uc.Execute(ctx, submitInput("key-00000001", "Same text"))
	require.NoError(t, err)

	in.clock.Advance(24*time.Hour - time.Minute)
	inside, err := in.uc.Execute(ctx, submitInput("key-00000002", "same   TEXT"))
	require.NoError(t, err)
	require.NotNil(t, inside.DuplicateOf, "23 h 59 min after the original is inside the window")
	require.Equal(t, first.TicketID, *inside.DuplicateOf)

	// 24 h 1 min after the original: the original aged out, the second ticket is the earliest match left.
	in.clock.Advance(2 * time.Minute)
	later, err := in.uc.Execute(ctx, submitInput("key-00000003", "Same text"))
	require.NoError(t, err)
	require.NotNil(t, later.DuplicateOf)
	require.Equal(t, inside.TicketID, *later.DuplicateOf, "the original is older than 24 hours and no longer matches")
	require.Equal(t, 1, count(t, in.pool, `SELECT count(*) FROM tickets WHERE id = $1 AND duplicate_of = $2`, inside.TicketID, first.TicketID))
	require.Equal(t, 1, count(t, in.pool, `SELECT count(*) FROM audit_log WHERE action = 'ticket.duplicate_detected' AND ticket_id = $1`, inside.TicketID))
}

// Covers: EC-06
func TestSubmit_DuplicateOfIsNullAfterTheWindowWhenNoOtherMatchExists(t *testing.T) {
	ctx := context.Background()
	in := newIntake(t)
	_, err := in.uc.Execute(ctx, submitInput("key-00000001", "Same text"))
	require.NoError(t, err)

	in.clock.Advance(24*time.Hour + time.Minute)
	late, err := in.uc.Execute(ctx, submitInput("key-00000002", "Same text"))
	require.NoError(t, err)
	require.Nil(t, late.DuplicateOf)
	require.Equal(t, 1, count(t, in.pool, `SELECT count(*) FROM tickets WHERE id = $1 AND duplicate_of IS NULL`, late.TicketID))
	require.Zero(t, count(t, in.pool, `SELECT count(*) FROM audit_log WHERE action = 'ticket.duplicate_detected'`))
}

func TestInTx_RollsBackEverythingOnError(t *testing.T) {
	ctx := context.Background()
	pool := testkit.NewDB(t)
	store := postgres.NewStore(pool)
	boom := fmt.Errorf("boom")

	err := store.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		require.NoError(t, tx.Audit.Append(ctx, port.AuditEntry{
			OccurredAt: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC), ActorType: port.ActorTypeSystem, ActorID: port.ActorIDSystem, Action: "x",
			TicketID: ptr(uuid.New()),
		}))
		return boom
	})
	require.ErrorIs(t, err, boom)
	require.Zero(t, count(t, pool, `SELECT count(*) FROM audit_log`))
}

func TestInTx_UnreachableDatabaseIsDBUnavailable(t *testing.T) {
	pool, err := pgxpool.New(context.Background(), "postgres://u:p@127.0.0.1:1/db?sslmode=disable&connect_timeout=2")
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	err = postgres.NewStore(pool).InTx(context.Background(), func(context.Context, port.Tx) error { return nil })
	require.True(t, apperr.Is(err, apperr.DBUnavailable), "got %v", err)
}

func ptr[T any](v T) *T { return &v }
