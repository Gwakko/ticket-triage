package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Gwakko/ticket-triage/internal/adapter/postgres/sqlcgen"
	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// Store runs transactions on a pgx pool and implements port.TxRunner.
type Store struct {
	pool *pgxpool.Pool
}

var _ port.TxRunner = (*Store)(nil)

// NewStore creates a Store on pool.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// InTx runs fn in a READ COMMITTED transaction. It commits when fn returns nil and rolls back
// otherwise. Errors raised by fn are returned unchanged; infrastructure failures of the database
// are returned as apperr db_unavailable.
func (s *Store) InTx(ctx context.Context, fn func(ctx context.Context, tx port.Tx) error) error {
	pgxTx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return classify(err)
	}
	q := sqlcgen.New(pgxTx)
	err = fn(ctx, port.Tx{
		Tickets:     ticketRepo{q: q},
		Attachments: attachmentRepo{q: q},
		Jobs:        jobRepo{q: q},
		Outbox:      outboxRepo{q: q},
		Audit:       auditRepo{q: q},
		AuditLog:    auditRepo{q: q},

		Classifications: classificationRepo{q: q},
		LLMCalls:        llmCallRepo{q: q},
		Decisions:       decisionRepo{q: q},
		Reviews:         reviewRepo{q: q},
		ImageAnalyses:   imageAnalysisRepo{q: q},
		Webhooks:        webhookRepo{q: q},
	})
	if err != nil {
		// Roll back with a context that survives cancellation of the request context.
		_ = pgxTx.Rollback(context.WithoutCancel(ctx))
		return classify(err)
	}
	if err := pgxTx.Commit(ctx); err != nil {
		return classify(err)
	}
	return nil
}

// classify turns database availability failures into apperr db_unavailable and leaves every
// other error (use case errors, sentinels, programming errors) unchanged.
func classify(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := apperr.CodeOf(err); ok {
		return err
	}
	if errors.Is(err, port.ErrNotFound) || errors.Is(err, port.ErrIdempotencyConflict) {
		return err
	}
	var pgErr *pgconn.PgError
	switch {
	case errors.As(err, &pgErr):
		if unavailable(pgErr.Code) {
			return apperr.New(apperr.DBUnavailable, "database is unavailable")
		}
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return apperr.New(apperr.DBUnavailable, "database request timed out")
	case pgconn.Timeout(err), isConnectError(err):
		return apperr.New(apperr.DBUnavailable, "database is unavailable")
	}
	return fmt.Errorf("database: %w", err)
}

// unavailable reports SQLSTATE classes that mean "the database cannot serve the request now":
// connection exceptions (08), insufficient resources (53), operator intervention including
// statement timeout (57) and system errors (58).
func unavailable(code string) bool {
	if len(code) < 2 {
		return false
	}
	switch code[:2] {
	case "08", "53", "57", "58":
		return true
	}
	return false
}

func isConnectError(err error) bool {
	var connectErr *pgconn.ConnectError
	return errors.As(err, &connectErr) || pgconn.SafeToRetry(err)
}

// isUniqueViolation reports a unique constraint violation, optionally of a named constraint.
func isUniqueViolation(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
		return false
	}
	return constraint == "" || pgErr.ConstraintName == constraint
}
