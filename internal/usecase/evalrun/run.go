package evalrun

import (
	"context"
	"fmt"
	"sync"
)

// RunOptions configure RunExamples.
type RunOptions struct {
	Mode Mode
	// Concurrency is the number of examples processed at the same time; values below 1 mean 1. Only
	// examples without repeat_of run in parallel: the repeats follow in order (06 section 3).
	Concurrency int
}

// RunExamples processes the examples (in the given order, which is the order of their ids) and
// returns the results in the same order. In live mode the examples with live = false are skipped.
// A processing error of one example is recorded as a harness error of that example and does not stop
// the run; only a cancelled context does.
func RunExamples(ctx context.Context, p Processor, examples []Example, opt RunOptions) ([]Result, error) {
	results := make([]Result, len(examples))
	run := func(i int) {
		ex := examples[i]
		if opt.Mode == ModeLive && !ex.Live {
			results[i] = Result{ID: ex.ID, Skipped: true}
			return
		}
		r, err := p.Process(ctx, ex)
		r.ID = ex.ID
		if err != nil {
			r.Errors = append(r.Errors, fmt.Sprintf("%s: %v", ErrProcessing, err))
		}
		results[i] = r
	}

	var independent, repeats []int
	for i, ex := range examples {
		if ex.RepeatOf == "" {
			independent = append(independent, i)
		} else {
			repeats = append(repeats, i)
		}
	}
	workers := max(opt.Concurrency, 1)
	if workers == 1 {
		// Keep the order of the ids exactly when nothing runs in parallel.
		for i := range examples {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			run(i)
		}
		return results, nil
	}
	jobs := make(chan int)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for i := range jobs {
				run(i)
			}
		})
	}
	for _, i := range independent {
		if ctx.Err() != nil {
			break
		}
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	for _, i := range repeats {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		run(i)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return results, nil
}
