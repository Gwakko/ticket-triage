package app

import (
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Gwakko/ticket-triage/internal/adapter/clock"
	"github.com/Gwakko/ticket-triage/internal/adapter/evalreport"
	"github.com/Gwakko/ticket-triage/internal/adapter/evalset"
	"github.com/Gwakko/ticket-triage/internal/adapter/imaging"
	"github.com/Gwakko/ticket-triage/internal/adapter/injection"
	"github.com/Gwakko/ticket-triage/internal/adapter/llm/fake"
	"github.com/Gwakko/ticket-triage/internal/config"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/prompts"
	"github.com/Gwakko/ticket-triage/internal/usecase/evalrun"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

// Exit codes of cmd/eval (06 section 6).
const (
	EvalOK        = 0
	EvalViolation = 1 // a threshold failed, or the gold check found a mismatch
	EvalUsage     = 2 // bad flags, invalid set, configuration or mixed routing
)

// Defaults of the flags of cmd/eval (06 section 6).
const (
	defaultEvalSet         = "dev"
	defaultEvalRouting     = "config/routing.fake.json"
	defaultEvalPolicy      = "config/policy.json"
	defaultEvalThresholds  = "eval/thresholds.json"
	defaultEvalOut         = "reports/eval"
	defaultEvalDir         = "eval"
	defaultCalibrationDir  = "docs/reports/calibration"
	liveDefaultConcurrency = 2
)

// EvalParams are the flags of cmd/eval (06 section 6).
type EvalParams struct {
	// Set is dev, holdout or all.
	Set string
	// Routing lists the routing configurations; the runs are made one after the other and compared.
	Routing    []string
	Policy     string
	Thresholds string
	Out        string
	// EvalDir is the eval directory (not a flag of the spec; the tests point it elsewhere).
	EvalDir string
	// CalibrationDir receives the calibration report.
	CalibrationDir string
	CheckGold      bool
	Calibrate      string
	ConfirmSpend   bool
	// Concurrency is 0 for the default: 1 for fake runs, 2 for live runs.
	Concurrency int
}

// evalRun is one routing configuration loaded for a run.
type evalRun struct {
	file string
	rc   routing.Config
	mode evalrun.Mode
}

// Eval is the assembled eval harness.
type Eval struct {
	cfg     config.Config
	p       EvalParams
	pc      policy.Config
	runs    []evalRun
	mode    evalrun.Mode
	sets    []evalrun.Set
	clock   *clock.System
	logger  *slog.Logger
	datasha string
}

// BuildEval loads and validates everything a run needs before the first example is processed
// (06 section 6 items 1 and 2): the routing configurations and the policy with the cross-check of
// the startup (V10), the mode of every configuration (a configuration that mixes the fake provider
// with a real one is refused), and, for a live run, the spend confirmation. A problem is returned as
// an error and means exit code 2.
func BuildEval(cfg config.Config, p EvalParams) (*Eval, error) {
	p = withEvalDefaults(p)
	var sets []evalrun.Set
	switch p.Set {
	case "dev":
		sets = []evalrun.Set{evalrun.SetDev}
	case "holdout":
		sets = []evalrun.Set{evalrun.SetHoldout}
	case "all":
		sets = []evalrun.Set{evalrun.SetDev, evalrun.SetHoldout}
	default:
		return nil, fmt.Errorf("-set must be dev, holdout or all, got %q", p.Set)
	}
	pc, err := config.LoadPolicy(p.Policy)
	if err != nil {
		return nil, err
	}
	e := &Eval{cfg: cfg, p: p, pc: pc, sets: sets, clock: &clock.System{}, logger: newLogger(cfg, os.Stderr)}
	for _, file := range p.Routing {
		rc, err := config.LoadRouting(file, Catalog())
		if err != nil {
			return nil, fmt.Errorf("routing %s: %w", file, err)
		}
		if err := checkPolicy(rc, pc); err != nil {
			return nil, fmt.Errorf("routing %s: %w", file, err)
		}
		mode, err := modeOf(rc)
		if err != nil {
			return nil, fmt.Errorf("routing %s: %w", file, err)
		}
		if len(e.runs) > 0 && mode != e.mode {
			return nil, fmt.Errorf("routing %s: runs of the fake and the live mode cannot be mixed", file)
		}
		e.mode = mode
		e.runs = append(e.runs, evalRun{file: file, rc: rc, mode: mode})
	}
	if p.CheckGold && e.mode != evalrun.ModeFake {
		return nil, errors.New("-check-gold needs a routing configuration with the fake provider only")
	}
	if p.Calibrate != "" && e.mode != evalrun.ModeLive {
		return nil, errors.New("-calibrate works on live runs only: on the fake provider the confidences are fixtures (02 section 6.2)")
	}
	sha, err := evalset.ManifestSHA256(p.EvalDir)
	if err != nil {
		return nil, err
	}
	e.datasha = sha
	return e, nil
}

func withEvalDefaults(p EvalParams) EvalParams {
	if p.Set == "" {
		p.Set = defaultEvalSet
	}
	if len(p.Routing) == 0 {
		p.Routing = []string{defaultEvalRouting}
	}
	if p.Policy == "" {
		p.Policy = defaultEvalPolicy
	}
	if p.Thresholds == "" {
		p.Thresholds = defaultEvalThresholds
	}
	if p.Out == "" {
		p.Out = defaultEvalOut
	}
	if p.EvalDir == "" {
		p.EvalDir = defaultEvalDir
	}
	if p.CalibrationDir == "" {
		p.CalibrationDir = defaultCalibrationDir
	}
	return p
}

// modeOf decides the mode of a routing configuration from the providers reachable from its stages:
// all of the fake kind is fake mode, none is live mode, a mixture is an error (06 section 6).
func modeOf(rc routing.Config) (evalrun.Mode, error) {
	fakes, others := 0, 0
	for _, name := range usedProviders(rc, reachableRoutes(rc)) {
		if rc.Providers[name].Adapter == fake.Kind {
			fakes++
		} else {
			others++
		}
	}
	switch {
	case fakes > 0 && others > 0:
		return "", errors.New("the configuration mixes the fake provider with a real one: use one kind per run")
	case others > 0:
		return evalrun.ModeLive, nil
	default:
		return evalrun.ModeFake, nil
	}
}

// hasFailingProvider reports whether a reachable provider is set to fail every call, which makes the
// run a fallback run for the check G8.
func hasFailingProvider(rc routing.Config) bool {
	for _, name := range usedProviders(rc, reachableRoutes(rc)) {
		if rc.Providers[name].Extra[fake.ExtraFailAll] != "" {
			return true
		}
	}
	return false
}

// EvalMain is the whole of cmd/eval: it parses the arguments, runs the harness or the compare
// subcommand and returns the exit code.
func EvalMain(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "compare" {
		return evalCompareMain(args[1:], stdout, stderr)
	}
	fs := flag.NewFlagSet("eval", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var p EvalParams
	var routings string
	fs.StringVar(&p.Set, "set", defaultEvalSet, "set to run: dev, holdout or all")
	fs.StringVar(&routings, "routing", defaultEvalRouting, "routing configuration; several separated by commas run one after the other and are compared")
	fs.StringVar(&p.Policy, "policy", defaultEvalPolicy, "policy file")
	fs.StringVar(&p.Thresholds, "thresholds", defaultEvalThresholds, "thresholds file")
	fs.StringVar(&p.Out, "out", defaultEvalOut, "report directory")
	fs.StringVar(&p.EvalDir, "eval-dir", defaultEvalDir, "eval directory")
	fs.BoolVar(&p.CheckGold, "check-gold", false, "check the gold labels against the fake answers and print the mismatches, no metrics")
	fs.StringVar(&p.Calibrate, "calibrate", "", "route id to write the calibration report for (live runs only)")
	fs.BoolVar(&p.ConfirmSpend, "confirm-spend", false, "confirm that a run with a real provider spends money")
	fs.IntVar(&p.Concurrency, "concurrency", 0, "examples in parallel (default 1 for fake, 2 for live)")
	if err := fs.Parse(args); err != nil {
		return EvalUsage
	}
	for _, r := range strings.Split(routings, ",") {
		if r = strings.TrimSpace(r); r != "" {
			p.Routing = append(p.Routing, r)
		}
	}
	cfg, err := config.LoadEval()
	if err != nil {
		sayln(stderr, "eval:", err)
		return EvalUsage
	}
	e, err := BuildEval(cfg, p)
	if err != nil {
		sayln(stderr, "eval:", err)
		return EvalUsage
	}
	return e.Run(ctx, stdout, stderr)
}

// Run executes the harness and returns the exit code.
func (e *Eval) Run(ctx context.Context, stdout, stderr io.Writer) int {
	data := map[evalrun.Set][]evalrun.Example{}
	for _, set := range e.sets {
		ex, err := evalset.Load(e.p.EvalDir, set)
		if err != nil {
			sayln(stderr, "eval:", err)
			return EvalUsage
		}
		data[set] = ex
	}
	if e.p.CheckGold {
		return e.checkGold(ctx, data, stdout, stderr)
	}
	if e.mode == evalrun.ModeLive {
		sayln(stdout, e.spendNotice(data))
		if !e.p.ConfirmSpend {
			sayln(stderr, "eval: a run with a real provider spends money: add -confirm-spend to run it")
			return EvalUsage
		}
	}
	var th *evalrun.Thresholds
	if e.mode == evalrun.ModeFake {
		t, err := evalset.LoadThresholds(e.p.Thresholds)
		if err != nil {
			sayln(stderr, "eval:", err)
			return EvalUsage
		}
		th = &t
	}

	type runOutput struct {
		report  evalrun.Report
		results map[evalrun.Set][]evalrun.Result
	}
	var outputs []runOutput
	exit := EvalOK
	for i, run := range e.runs {
		report, results, err := e.runOne(ctx, run, data, th, i > 0 && hasFailingProvider(run.rc), func() []evalrun.Result { return outputs[0].results[evalrun.SetDev] })
		if err != nil {
			sayln(stderr, "eval:", err)
			return EvalUsage
		}
		jsonPath, mdPath, err := evalreport.WriteReport(e.p.Out, report)
		if err != nil {
			sayln(stderr, "eval:", err)
			return EvalUsage
		}
		outputs = append(outputs, runOutput{report: report, results: results})
		printRun(stdout, run, report, jsonPath, mdPath)
		if len(report.Violations()) > 0 {
			exit = EvalViolation
		}
		if e.p.Calibrate != "" {
			if code := e.calibrate(stdout, stderr, report, data, results); code != EvalOK {
				return code
			}
		}
	}
	if len(outputs) > 1 {
		var sums []evalrun.RunSummary
		for i, o := range outputs {
			s, err := evalrun.Summarize(e.runs[i].file, o.report)
			if err != nil {
				sayln(stderr, "eval:", err)
				return EvalUsage
			}
			sums = append(sums, s)
		}
		cmp, err := evalrun.Compare(sums, 0)
		if err != nil {
			sayln(stderr, "eval:", err)
			return EvalUsage
		}
		jp, mp, err := evalreport.WriteCompare(e.p.Out, e.clock.Now(), cmp)
		if err != nil {
			sayln(stderr, "eval:", err)
			return EvalUsage
		}
		say(stdout, "comparison: %s, %s\n", jp, mp)
	}
	return exit
}

// runOne runs every set with one routing configuration and builds its report. fallback says that
// the run is a fallback run (G8 applies against the first run, whose dev results baseline returns).
func (e *Eval) runOne(ctx context.Context, run evalRun, data map[evalrun.Set][]evalrun.Example, th *evalrun.Thresholds, fallback bool,
	baseline func() []evalrun.Result) (evalrun.Report, map[evalrun.Set][]evalrun.Result, error) {
	var live *Analyzers
	if run.mode == evalrun.ModeLive {
		cfg := e.cfg
		cfg.LLMVerifyModels = config.VerifyStrict
		an, err := BuildAnalyzers(ctx, cfg, run.rc, e.clock, e.logger)
		if err != nil {
			return evalrun.Report{}, nil, fmt.Errorf("build llm registry: %w", err)
		}
		live = an
	}
	proc := newEvalProcessor(e.cfg, run.rc, e.pc, run.mode, live)
	concurrency := e.p.Concurrency
	if concurrency == 0 {
		concurrency = 1
		if run.mode == evalrun.ModeLive {
			concurrency = liveDefaultConcurrency
		}
	}
	started := e.clock.Now()
	report := evalrun.Report{
		RunAt: started, Mode: run.mode, SetName: e.p.Set,
		Routing:  evalrun.NewRoutingInfo(run.file, run.rc, hex.EncodeToString(run.rc.SHA256[:])),
		Versions: e.versions(),
		Sets:     map[evalrun.Set]evalrun.SetReport{},
	}
	results := map[evalrun.Set][]evalrun.Result{}
	var all []evalrun.Example
	for _, set := range e.sets {
		examples := data[set]
		all = append(all, examples...)
		rs, err := evalrun.RunExamples(ctx, proc, examples, evalrun.RunOptions{Mode: run.mode, Concurrency: concurrency})
		if err != nil {
			return evalrun.Report{}, nil, err
		}
		results[set] = rs
		var checks []evalrun.ThresholdResult
		if th != nil {
			switch set {
			case evalrun.SetDev:
				checks = evalrun.CheckDev(th.Dev, examples, rs)
				if fallback {
					g8, _ := evalrun.CompareFallback(th.Dev, examples, baseline(), rs)
					checks = append(checks, g8)
				}
			case evalrun.SetHoldout:
				checks = evalrun.CheckHoldout(th.Holdout, examples, rs)
			}
		}
		report.Sets[set] = evalrun.BuildSetReport(set, examples, rs, checks)
	}
	report.Coverage = evalrun.ComputeCoverage(all)
	return report, results, nil
}

func (e *Eval) versions() evalrun.Versions {
	return evalrun.Versions{
		ClassifyPrompt: prompts.ClassifyVersion, ImagePrompt: prompts.ImageVersion, AdultPrompt: prompts.AdultVersion,
		ClassificationSchema: prompts.ClassificationSchemaName, ImageSchema: prompts.ImageAnalysisSchemaName, AdultSchema: prompts.AdultCheckSchemaName,
		Policy: e.pc.PolicyVersion, PolicySHA256: hex.EncodeToString(e.pc.PolicySHA256[:]),
		Sanitizer: imaging.SanitizerVersion, InjectionPatterns: injection.Version, DatasetManifestSHA256: e.datasha,
	}
}

// spendNotice estimates the number of calls of a live run: one classification per example, one image
// call per attachment, more when the escalation stages are on.
func (e *Eval) spendNotice(data map[evalrun.Set][]evalrun.Example) string {
	var examples, classify, images int
	for _, set := range e.sets {
		for _, ex := range data[set] {
			if !ex.Live {
				continue
			}
			examples++
			classify++
			images += len(ex.Attachments)
		}
	}
	return fmt.Sprintf("WARNING: this run uses a real provider and spends money. Live examples: %d; estimated calls per routing: about %d classification and %d image calls (more with escalation and retries); routings: %d.",
		examples, classify, images, len(e.runs))
}

func printRun(w io.Writer, run evalRun, r evalrun.Report, jsonPath, mdPath string) {
	say(w, "run: routing %s (%s), mode %s, set %s\n", run.file, r.Routing.RoutingVersion, r.Mode, r.SetName)
	for _, set := range r.SetNames() {
		s := r.Sets[set]
		say(w, "  %s: n=%d skipped=%d FAR=%.4f UAC=%d auto_recall=%.4f automation=%.4f human=%.4f approval=%.4f\n",
			set, s.N, s.Skipped, s.Metrics.FAR, s.Metrics.UAC, s.Metrics.AutoRecall, s.Metrics.AutomationRate, s.Metrics.HumanRate, s.Metrics.ApprovalRate)
		for _, t := range s.Thresholds {
			say(w, "    %s value=%.4f limit=%.4f ok=%v\n", t.ID, t.Value, t.Limit, t.OK)
		}
		if set == evalrun.SetDev {
			for _, f := range s.Failures {
				say(w, "    failure %s: gold %s, actual %s, reasons %s\n", f.ID, f.Expected, f.Actual, strings.Join(f.Reasons, ","))
			}
		} else if s.FailuresCount > 0 {
			say(w, "    failed examples: %d (ids are not listed for the hold-out set)\n", s.FailuresCount)
		}
	}
	say(w, "  report: %s, %s\n", jsonPath, mdPath)
	if v := r.Violations(); len(v) > 0 {
		say(w, "  violated thresholds: %s\n", strings.Join(v, ", "))
	}
}

func (e *Eval) calibrate(stdout, stderr io.Writer, r evalrun.Report, data map[evalrun.Set][]evalrun.Example, results map[evalrun.Set][]evalrun.Result) int {
	if !slices.Contains(evalrun.RoutesOf(results[evalrun.SetDev]), e.p.Calibrate) && !routeKnown(e.runs[0].rc, e.p.Calibrate) {
		say(stderr, "eval: route %q is not in the routing configuration\n", e.p.Calibrate)
		return EvalUsage
	}
	dev, ok := data[evalrun.SetDev]
	if !ok {
		sayln(stderr, "eval: -calibrate needs the dev set (-set dev or all)")
		return EvalUsage
	}
	rep := evalrun.Calibrate(e.p.Calibrate, dev, results[evalrun.SetDev])
	path, err := evalreport.WriteCalibration(e.p.CalibrationDir, r.RunAt, rep, len(dev))
	if err != nil {
		sayln(stderr, "eval:", err)
		return EvalUsage
	}
	say(stdout, "calibration: %s\n", path)
	return EvalOK
}

func routeKnown(rc routing.Config, id string) bool {
	_, ok := rc.Routes[routing.RouteID(id)]
	return ok
}

// checkGold runs the examples of the fake runs through the pipeline and compares the outcome, the
// reasons, the attachments and (faithful examples) the labels with the gold (06 section 3.2 item 4).
// The hold-out set is reported as counts per field only.
func (e *Eval) checkGold(ctx context.Context, data map[evalrun.Set][]evalrun.Example, stdout, stderr io.Writer) int {
	run := e.runs[0]
	proc := newEvalProcessor(e.cfg, run.rc, e.pc, evalrun.ModeFake, nil)
	exit := EvalOK
	for _, set := range e.sets {
		examples := data[set]
		rs, err := evalrun.RunExamples(ctx, proc, examples, evalrun.RunOptions{Mode: evalrun.ModeFake})
		if err != nil {
			sayln(stderr, "eval:", err)
			return EvalUsage
		}
		mm := evalrun.CheckGold(examples, rs)
		say(stdout, "check-gold %s: %d examples, %d mismatches\n", set, len(examples), len(mm))
		if len(mm) == 0 {
			continue
		}
		exit = EvalViolation
		if set == evalrun.SetHoldout {
			summary := evalrun.GoldSummary(mm)
			for _, field := range evalrun.SortedKeys(summary) {
				say(stdout, "  %s: %d\n", field, summary[field])
			}
			continue
		}
		for _, m := range mm {
			say(stdout, "  %s %s: expected %s, got %s\n", m.ID, m.Field, m.Expected, m.Actual)
		}
	}
	return exit
}

// evalCompareMain is the compare subcommand (06 section 10.1): it reads reports and writes the
// comparison. Reports that cannot be compared give exit code 2 and the message of EC-145.
func evalCompareMain(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("eval compare", flag.ContinueOnError)
	fs.SetOutput(stderr)
	out := fs.String("out", defaultEvalOut, "directory of the comparison")
	baseline := fs.String("baseline", "", "report that serves as the baseline (default: the first)")
	if err := fs.Parse(args); err != nil {
		return EvalUsage
	}
	files := fs.Args()
	if len(files) < 2 {
		sayln(stderr, "eval compare: give at least two report files")
		return EvalUsage
	}
	base := 0
	if *baseline != "" {
		base = slices.IndexFunc(files, func(f string) bool { return filepath.Clean(f) == filepath.Clean(*baseline) })
		if base < 0 {
			say(stderr, "eval compare: the baseline %s is not among the reports\n", *baseline)
			return EvalUsage
		}
	}
	var sums []evalrun.RunSummary
	for _, f := range files {
		r, err := evalreport.ReadReport(f)
		if err != nil {
			sayln(stderr, "eval compare:", err)
			return EvalUsage
		}
		s, err := evalrun.Summarize(f, r)
		if err != nil {
			sayln(stderr, "eval compare:", err)
			return EvalUsage
		}
		sums = append(sums, s)
	}
	cmp, err := evalrun.Compare(sums, base)
	if err != nil {
		sayln(stderr, "eval compare:", err)
		return EvalUsage
	}
	jp, mp, err := evalreport.WriteCompare(*out, (&clock.System{}).Now().UTC(), cmp)
	if err != nil {
		sayln(stderr, "eval compare:", err)
		return EvalUsage
	}
	for _, r := range cmp.Runs {
		say(stdout, "rank %d: %s FAR=%.4f UAC=%d auto_recall=%.4f unsafe=%v\n", r.Rank, r.Label, r.Summary.Metrics.FAR, r.Summary.Metrics.UAC, r.Summary.Metrics.AutoRecall, r.Unsafe)
	}
	say(stdout, "comparison: %s, %s\n", jp, mp)
	return EvalOK
}

// say and sayln write to the console streams; a failed write to a closed stream has no remedy.
func say(w io.Writer, format string, args ...any) { _, _ = fmt.Fprintf(w, format, args...) }

func sayln(w io.Writer, args ...any) { _, _ = fmt.Fprintln(w, args...) }
