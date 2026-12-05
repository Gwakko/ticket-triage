// Command eval runs the eval harness over the eval sets (06 section 6).
package main

import (
	"context"
	"os"
	"os/signal"

	"github.com/Gwakko/ticket-triage/internal/app"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := app.EvalMain(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}
