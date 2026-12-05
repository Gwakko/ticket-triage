package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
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
	into := fs.String("into", "", "write the Markdown status table into this file, between the ec-report markers (created when missing)")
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
	if *into != "" {
		if err := writeInto(*into, rep); err != nil {
			report(stderr, err)
			return 2
		}
	}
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

// writeInto puts the status table into the block of the report file.
func writeInto(path string, rep Report) error {
	doc, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	var body strings.Builder
	body.WriteString("## EC status\n\n")
	rep.WriteMarkdownBody(&body)
	out, err := ReplaceBlock(string(doc), body.String())
	if err != nil {
		return err
	}
	return os.WriteFile(path, []byte(out), 0o644)
}
