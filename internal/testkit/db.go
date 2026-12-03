// Package testkit holds helpers shared by integration tests.
package testkit

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Gwakko/ticket-triage/internal/adapter/postgres"
	"github.com/Gwakko/ticket-triage/internal/config"
)

const setupTimeout = 2 * time.Minute

var (
	mu       sync.Mutex
	template string // name of the migrated template database for this test binary
)

// Main runs a package's tests and then drops the template database. Use it from TestMain:
//
//	func TestMain(m *testing.M) { testkit.Main(m) }
func Main(m *testing.M) {
	code := m.Run()
	dropTemplate()
	os.Exit(code)
}

// NewDB returns a pool on a fresh database cloned from the migrated template.
// The template is built once per test binary; the clone is dropped when the test ends.
// The test fails when TT_TEST_DB_ADMIN_URL is not set.
func NewDB(t testing.TB) *pgxpool.Pool {
	t.Helper()
	url := NewDBURL(t)
	pool, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatalf("testkit: open pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// NewDBURL is NewDB for callers that need the connection URL.
func NewDBURL(t testing.TB) string {
	t.Helper()
	admin := adminURL(t)
	tpl := ensureTemplate(t, admin)
	return createDatabase(t, admin, tpl)
}

// NewEmptyDBURL returns the URL of a fresh database without any migrations applied.
func NewEmptyDBURL(t testing.TB) string {
	t.Helper()
	return createDatabase(t, adminURL(t), "")
}

func adminURL(t testing.TB) string {
	t.Helper()
	u := config.TestDBAdminURL()
	if u == "" {
		t.Fatal("testkit: TT_TEST_DB_ADMIN_URL is not set (superuser URL used to create test databases)")
	}
	return u
}

func ensureTemplate(t testing.TB, admin string) string {
	t.Helper()
	mu.Lock()
	defer mu.Unlock()
	if template != "" {
		return template
	}
	ctx, cancel := context.WithTimeout(context.Background(), setupTimeout)
	defer cancel()

	name := uniqueName("tt_tpl")
	exec(ctx, t, admin, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize())
	template = name // registered first so Main drops it even if migration fails

	url, err := postgres.WithDatabase(admin, name)
	if err != nil {
		t.Fatalf("testkit: %v", err)
	}
	m, err := postgres.NewMigrator(url)
	if err != nil {
		t.Fatalf("testkit: %v", err)
	}
	defer func() { _ = m.Close() }()
	if _, err := m.Up(ctx); err != nil {
		t.Fatalf("testkit: migrate template: %v", err)
	}
	return template
}

func createDatabase(t testing.TB, admin, from string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), setupTimeout)
	defer cancel()

	name := uniqueName("tt_test")
	stmt := "CREATE DATABASE " + pgx.Identifier{name}.Sanitize()
	if from != "" {
		stmt += " TEMPLATE " + pgx.Identifier{from}.Sanitize()
	}
	exec(ctx, t, admin, stmt)
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), setupTimeout)
		defer cancel()
		execQuiet(c, admin, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)")
	})
	url, err := postgres.WithDatabase(admin, name)
	if err != nil {
		t.Fatalf("testkit: %v", err)
	}
	return url
}

func dropTemplate() {
	mu.Lock()
	defer mu.Unlock()
	if template == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), setupTimeout)
	defer cancel()
	execQuiet(ctx, config.TestDBAdminURL(), "DROP DATABASE IF EXISTS "+pgx.Identifier{template}.Sanitize()+" WITH (FORCE)")
	template = ""
}

func exec(ctx context.Context, t testing.TB, url, stmt string) {
	t.Helper()
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatalf("testkit: connect admin: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()
	if _, err := conn.Exec(ctx, stmt); err != nil {
		t.Fatalf("testkit: %v", err)
	}
}

func execQuiet(ctx context.Context, url, stmt string) {
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		return
	}
	defer func() { _ = conn.Close(ctx) }()
	_, _ = conn.Exec(ctx, stmt)
}

func uniqueName(prefix string) string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("testkit: random name: %v", err))
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}
