package main

import (
	"fmt"
	"os"

	"github.com/Gwakko/ticket-triage/internal/app"
	"github.com/Gwakko/ticket-triage/internal/config"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "migrate:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	m, err := app.BuildMigrate(cfg, os.Stdout)
	if err != nil {
		return err
	}
	ctx, stop := app.SignalContext()
	defer stop()
	return m.Run(ctx, args)
}
