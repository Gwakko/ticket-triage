package app

import (
	"context"
	"fmt"
	"io"

	"github.com/Gwakko/ticket-triage/internal/adapter/postgres"
	"github.com/Gwakko/ticket-triage/internal/config"
)

// Migrate runs the migrate commands.
type Migrate struct {
	dbURL string
	out   io.Writer
}

// BuildMigrate assembles the migration runner that prints to out.
func BuildMigrate(cfg config.Config, out io.Writer) (*Migrate, error) {
	return &Migrate{dbURL: cfg.DBURL, out: out}, nil
}

// Run executes one command: up, down (reverts one migration), status or roundtrip.
// roundtrip runs on a scratch database and leaves the configured database untouched.
func (m *Migrate) Run(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: migrate up|down|status|roundtrip")
	}
	command := args[0]
	if command == "roundtrip" {
		return postgres.Roundtrip(ctx, m.dbURL, m.out)
	}
	mg, err := postgres.NewMigrator(m.dbURL)
	if err != nil {
		return err
	}
	defer func() { _ = mg.Close() }()

	switch command {
	case "up":
		n, err := mg.Up(ctx)
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(m.out, "applied %d migrations\n", n)
		return nil
	case "down":
		return mg.Down(ctx)
	case "status":
		return mg.Status(ctx, m.out)
	default:
		return fmt.Errorf("unknown command %q (want up, down, status or roundtrip)", command)
	}
}
