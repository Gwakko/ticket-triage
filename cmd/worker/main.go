// Command worker is a placeholder until the queue worker exists: it waits for SIGINT or SIGTERM.
package main

import (
	"fmt"
	"os"

	"github.com/Gwakko/ticket-triage/internal/app"
)

func main() {
	ctx, stop := app.SignalContext()
	defer stop()
	fmt.Fprintln(os.Stderr, "worker: placeholder, waiting for a termination signal")
	<-ctx.Done()
}
