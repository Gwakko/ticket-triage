//go:build integration

package postgres_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"runtime"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/postgres"
	"github.com/Gwakko/ticket-triage/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// wantTables are the tables of docs/spec/01_domain_and_schemas.md section 5.
var wantTables = []string{
	"attachment_analyses", "attachments", "audit_log", "classifications", "decisions",
	"image_analyses", "jobs", "llm_calls", "outbox", "review_items", "tickets",
	"webhook_dead_letters", "webhook_deliveries",
}

var fixedTime = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

func TestMigrations_RoundtripUpDownUp(t *testing.T) {
	ctx := context.Background()
	m, err := postgres.NewMigrator(testkit.NewEmptyDBURL(t))
	require.NoError(t, err)
	defer func() { _ = m.Close() }()

	n, err := m.Up(ctx)
	require.NoError(t, err)
	require.Positive(t, n)
	tables, err := m.UserTables(ctx)
	require.NoError(t, err)
	require.Equal(t, wantTables, tables)

	require.NoError(t, m.DownAll(ctx))
	tables, err = m.UserTables(ctx)
	require.NoError(t, err)
	require.Empty(t, tables, "Down must remove every table Up created")
	objects, err := m.SchemaObjects(ctx)
	require.NoError(t, err)
	require.Empty(t, objects, "Down must remove functions, triggers and indexes too")

	n2, err := m.Up(ctx)
	require.NoError(t, err)
	require.Equal(t, n, n2)
	tables, err = m.UserTables(ctx)
	require.NoError(t, err)
	require.Equal(t, wantTables, tables)
}

func TestMigrations_RoundtripCommandLeavesTargetDatabaseUntouched(t *testing.T) {
	url := testkit.NewEmptyDBURL(t)
	var out bytes.Buffer
	require.NoError(t, postgres.Roundtrip(context.Background(), url, &out))
	require.Contains(t, out.String(), "up again: ok")

	m, err := postgres.NewMigrator(url)
	require.NoError(t, err)
	defer func() { _ = m.Close() }()
	tables, err := m.UserTables(context.Background())
	require.NoError(t, err)
	require.Empty(t, tables, "roundtrip must run on a scratch database, not the target")
}

func TestTestkit_CloneIsMigrated(t *testing.T) {
	pool := testkit.NewDB(t)
	var n int
	require.NoError(t, pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_schema='public' AND table_name='tickets'`).Scan(&n))
	require.Equal(t, 1, n)
}

// fatalRecorder stands in for *testing.T and records the first Fatal message.
type fatalRecorder struct {
	testing.TB
	msg string
}

func (r *fatalRecorder) Helper() {}

func (r *fatalRecorder) Fatal(args ...any) {
	r.msg = fmt.Sprint(args...)
	runtime.Goexit()
}

func (r *fatalRecorder) Fatalf(format string, args ...any) {
	r.msg = fmt.Sprintf(format, args...)
	runtime.Goexit()
}

func TestTestkit_FailsWithoutAdminURL(t *testing.T) {
	t.Setenv("TT_TEST_DB_ADMIN_URL", "")
	rec := &fatalRecorder{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		testkit.NewDBURL(rec)
	}()
	<-done
	require.Contains(t, rec.msg, "TT_TEST_DB_ADMIN_URL")
}

func TestTestkit_ClonesAreIsolated(t *testing.T) {
	ctx := context.Background()
	a, b := testkit.NewDB(t), testkit.NewDB(t)
	insertTicket(t, a)
	var inA, inB int
	require.NoError(t, a.QueryRow(ctx, `SELECT count(*) FROM tickets`).Scan(&inA))
	require.NoError(t, b.QueryRow(ctx, `SELECT count(*) FROM tickets`).Scan(&inB))
	require.Equal(t, 1, inA)
	require.Zero(t, inB)
}

// Covers: EC-99
func TestJobs_OnlyOneActiveJobPerTicket(t *testing.T) {
	ctx := context.Background()
	pool := testkit.NewDB(t)
	ticket := insertTicket(t, pool)

	first := insertJob(ctx, pool, ticket, "queued")
	require.NoError(t, first)

	err := insertJob(ctx, pool, ticket, "queued")
	requireConstraint(t, err, "jobs_one_active_per_ticket")

	err = insertJob(ctx, pool, ticket, "running")
	requireConstraint(t, err, "jobs_one_active_per_ticket")

	other := insertTicket(t, pool)
	require.NoError(t, insertJob(ctx, pool, other, "queued"), "another ticket may have its own active job")

	_, err = pool.Exec(ctx, `UPDATE jobs SET status = 'done' WHERE ticket_id = $1`, ticket)
	require.NoError(t, err)
	require.NoError(t, insertJob(ctx, pool, ticket, "queued"), "a finished job no longer blocks a new one")
}

// Covers: EC-108
func TestAuditLog_IsAppendOnly(t *testing.T) {
	ctx := context.Background()
	pool := testkit.NewDB(t)
	ticket := insertTicket(t, pool)

	var id int64
	require.NoError(t, pool.QueryRow(ctx,
		`INSERT INTO audit_log (occurred_at, actor_type, actor_id, action, ticket_id)
		 VALUES ($1, 'system', 'system', 'ticket.received', $2) RETURNING id`, fixedTime, ticket).Scan(&id))

	_, err := pool.Exec(ctx, `UPDATE audit_log SET action = 'tampered' WHERE id = $1`, id)
	require.ErrorContains(t, err, "audit_log is append-only")

	_, err = pool.Exec(ctx, `DELETE FROM audit_log WHERE id = $1`, id)
	require.ErrorContains(t, err, "audit_log is append-only")

	var action string
	require.NoError(t, pool.QueryRow(ctx, `SELECT action FROM audit_log WHERE id = $1`, id).Scan(&action))
	require.Equal(t, "ticket.received", action)
}

func TestAuditLog_RequiresAtLeastOneSubject(t *testing.T) {
	pool := testkit.NewDB(t)
	_, err := pool.Exec(context.Background(),
		`INSERT INTO audit_log (occurred_at, actor_type, actor_id, action) VALUES ($1, 'system', 'system', 'x')`, fixedTime)
	require.Error(t, err)
	var pgErr *pgconn.PgError
	require.True(t, errors.As(err, &pgErr))
	require.Equal(t, "23514", pgErr.Code) // check_violation
}

func TestDecisions_CheckConstraints(t *testing.T) {
	cases := []struct {
		name     string
		outcome  string
		reasons  string
		priority any
		ok       bool
	}{
		{"auto_handle without reasons and priority", "auto_handle", "{}", nil, true},
		{"auto_handle with reasons", "auto_handle", "{low_confidence}", nil, false},
		{"auto_handle with priority", "auto_handle", "{}", "normal", false},
		{"needs_human with reasons and priority", "needs_human", "{low_confidence}", "high", true},
		{"needs_human without reasons", "needs_human", "{}", "high", false},
		{"needs_human without priority", "needs_human", "{low_confidence}", nil, false},
		{"needs_approval with reasons and priority", "needs_approval", "{claim}", "critical", true},
		{"needs_approval without priority", "needs_approval", "{claim}", nil, false},
		{"unknown outcome", "maybe", "{x}", "low", false},
		{"unknown priority", "needs_human", "{x}", "urgent", false},
	}
	pool := testkit.NewDB(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ticket := insertTicket(t, pool)
			_, err := pool.Exec(context.Background(),
				`INSERT INTO decisions (id, ticket_id, outcome, reasons, priority, action, policy_version, policy_sha256, created_at)
				 VALUES ($1, $2, $3, $4::text[], $5, 'x', 'v1', $6, $7)`,
				uuid.New(), ticket, tc.outcome, tc.reasons, tc.priority, sha(), fixedTime)
			if tc.ok {
				require.NoError(t, err)
				return
			}
			requireCheckViolation(t, err)
		})
	}
}

func TestDecisions_OneDecisionPerTicket(t *testing.T) {
	ctx := context.Background()
	pool := testkit.NewDB(t)
	ticket := insertTicket(t, pool)
	insert := func() error {
		_, err := pool.Exec(ctx,
			`INSERT INTO decisions (id, ticket_id, outcome, reasons, action, policy_version, policy_sha256, created_at)
			 VALUES ($1, $2, 'auto_handle', '{}', 'x', 'v1', $3, $4)`, uuid.New(), ticket, sha(), fixedTime)
		return err
	}
	require.NoError(t, insert())
	require.Error(t, insert())
}

func TestReviewItems_CheckConstraints(t *testing.T) {
	cases := []struct {
		name       string
		status     string
		resolution any
		final      any
		resolvedAt any
		ok         bool
	}{
		{"open without resolution", "open", nil, nil, nil, true},
		{"resolved with everything", "resolved", "approved", `{"a":1}`, fixedTime, true},
		{"resolved overridden", "resolved", "overridden", `{"a":1}`, fixedTime, true},
		{"resolved without resolution", "resolved", nil, `{"a":1}`, fixedTime, false},
		{"resolved without final", "resolved", "approved", nil, fixedTime, false},
		{"resolved without resolved_at", "resolved", "approved", `{"a":1}`, nil, false},
		{"unknown resolution", "resolved", "ignored", `{"a":1}`, fixedTime, false},
		{"unknown status", "closed", nil, nil, nil, false},
	}
	pool := testkit.NewDB(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ticket := insertTicket(t, pool)
			_, err := pool.Exec(context.Background(),
				`INSERT INTO review_items (id, ticket_id, kind, priority, priority_rank, status, proposed,
				                           resolution, final, resolved_at, created_at)
				 VALUES ($1, $2, 'needs_human', 'high', 3, $3, '{}', $4, $5::jsonb, $6, $7)`,
				uuid.New(), ticket, tc.status, tc.resolution, tc.final, tc.resolvedAt, fixedTime)
			if tc.ok {
				require.NoError(t, err)
				return
			}
			requireCheckViolation(t, err)
		})
	}
}

func insertTicket(t *testing.T, pool *pgxpool.Pool) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := pool.Exec(context.Background(),
		`INSERT INTO tickets (id, customer_id, channel, body_text, attachment_count, submitted_by, idempotency_key,
		                      request_sha256, content_sha256, status, processing_deadline, created_at, updated_at)
		 VALUES ($1, 'customer-1', 'email', 'hello', 0, 'svc', $2, $3, $3, 'queued', $4, $4, $4)`,
		id, id.String(), sha(), fixedTime)
	require.NoError(t, err)
	return id
}

func insertJob(ctx context.Context, pool *pgxpool.Pool, ticket uuid.UUID, status string) error {
	_, err := pool.Exec(ctx,
		`INSERT INTO jobs (id, kind, ticket_id, status, max_attempts, run_at, created_at, updated_at)
		 VALUES ($1, 'process_ticket', $2, $3, 5, $4, $4, $4)`, uuid.New(), ticket, status, fixedTime)
	return err
}

func sha() []byte { return bytes.Repeat([]byte{0xab}, 32) }

func requireConstraint(t *testing.T, err error, name string) {
	t.Helper()
	require.Error(t, err)
	var pgErr *pgconn.PgError
	require.True(t, errors.As(err, &pgErr), "want a PostgreSQL error, got %v", err)
	require.Equal(t, "23505", pgErr.Code)
	require.Equal(t, name, pgErr.ConstraintName)
}

func requireCheckViolation(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	var pgErr *pgconn.PgError
	require.True(t, errors.As(err, &pgErr), "want a PostgreSQL error, got %v", err)
	require.Equal(t, "23514", pgErr.Code, pgErr.Message)
}
