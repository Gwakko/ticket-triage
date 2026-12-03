package main

import (
	"flag"
	"fmt"
	"os"
)

// Exit codes: 0 success, 1 coverage failure (strict mode) or unknown markers, 2 usage or parse error.
func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr *os.File) int {
	fs := flag.NewFlagSet("eccheck", flag.ContinueOnError)
	fs.SetOutput(stderr)
	spec := fs.String("spec", "docs/spec/05_edge_cases.md", "path to the EC catalogue")
	root := fs.String("root", ".", "repository root to scan for markers")
	soft := fs.Bool("soft", false, "report uncovered EC but do not fail on them (unknown markers still fail)")
	markdown := fs.Bool("markdown", false, "print a Markdown report")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	f, err := os.Open(*spec)
	if err != nil {
		report(stderr, err)
		return 2
	}
	defer func() { _ = f.Close() }()
	cases, err := ParseSpec(f)
	if err != nil {
		report(stderr, err)
		return 2
	}
	markers, err := Scan(*root)
	if err != nil {
		report(stderr, err)
		return 2
	}

	rep := Evaluate(cases, markers)
	if *markdown {
		rep.WriteMarkdown(stdout)
	} else {
		rep.WriteText(stdout)
	}
	switch {
	case len(rep.Unknown) > 0:
		return 1
	case *soft:
		return 0
	case rep.Failed():
		return 1
	}
	return 0
}

// report prints a fatal error; a failing stderr has no better channel to report on.
func report(w *os.File, err error) { _, _ = fmt.Fprintln(w, "eccheck:", err) }
