package main

import (
	"fmt"
	"os"

	"github.com/Gwakko/ticket-triage/internal/app"
	"github.com/Gwakko/ticket-triage/internal/config"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "worker:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	rc, err := app.LoadRouting(cfg)
	if err != nil {
		return err
	}
	pc, err := app.LoadPolicy(cfg)
	if err != nil {
		return err
	}
	ctx, stop := app.SignalContext()
	defer stop()
	worker, err := app.BuildWorker(ctx, cfg, rc, pc)
	if err != nil {
		return err
	}
	return worker.Run(ctx)
}
