package main

import (
	"flag"
	"fmt"
	"os"
)

// Exit codes: 0 the eval tree is intact, 1 violations (listed on stdout), 2 usage or read error.
func main() {
	dir := flag.String("eval", "eval", "path to the eval directory")
	flag.Parse()
	violations, err := Check(*dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "evalguard:", err)
		os.Exit(2)
	}
	for _, v := range violations {
		_, _ = fmt.Fprintln(os.Stdout, v)
	}
	if len(violations) > 0 {
		fmt.Fprintf(os.Stderr, "evalguard: %d violation(s)\n", len(violations))
		os.Exit(1)
	}
	_, _ = fmt.Fprintln(os.Stdout, "evalguard: ok")
}
