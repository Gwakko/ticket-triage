package postgres

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/url"

	"github.com/jackc/pgx/v5"
)

// WithDatabase returns a copy of a postgres:// URL that points at another database.
func WithDatabase(dbURL, name string) (string, error) {
	u, err := url.Parse(dbURL)
	if err != nil {
		return "", fmt.Errorf("parse database url: %w", err)
	}
	if u.Scheme != "postgres" && u.Scheme != "postgresql" {
		return "", fmt.Errorf("database url must use the postgres:// scheme")
	}
	u.Path = "/" + name
	return u.String(), nil
}

// Roundtrip proves that migrations are reversible without touching the database behind dbURL:
// it creates a scratch database on the same server, applies up, reverts everything, checks that
// nothing but goose's version table is left, applies up again and drops the scratch database.
// The role in dbURL needs the CREATEDB privilege.
func Roundtrip(ctx context.Context, dbURL string, w io.Writer) (err error) {
	var suffix [6]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return fmt.Errorf("random name: %w", err)
	}
	name := "tt_roundtrip_" + hex.EncodeToString(suffix[:])

	admin, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer func() { _ = admin.Close(ctx) }()

	if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		return fmt.Errorf("create scratch database: %w", err)
	}
	defer func() {
		_, dropErr := admin.Exec(context.WithoutCancel(ctx),
			"DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)")
		if dropErr != nil && err == nil {
			err = fmt.Errorf("drop scratch database: %w", dropErr)
		}
	}()

	scratchURL, err := WithDatabase(dbURL, name)
	if err != nil {
		return err
	}
	m, err := NewMigrator(scratchURL)
	if err != nil {
		return err
	}
	defer func() { _ = m.Close() }()

	n, err := m.Up(ctx)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(w, "up: %d migrations applied\n", n)
	if err := m.DownAll(ctx); err != nil {
		return err
	}
	tables, err := m.UserTables(ctx)
	if err != nil {
		return err
	}
	objects, err := m.SchemaObjects(ctx)
	if err != nil {
		return err
	}
	if len(tables) > 0 || len(objects) > 0 {
		return fmt.Errorf("down left objects behind: tables=%v other=%v", tables, objects)
	}
	_, _ = fmt.Fprintln(w, "down: schema is empty")
	if _, err := m.Up(ctx); err != nil {
		return err
	}
	_, _ = fmt.Fprintln(w, "up again: ok")
	return nil
}
