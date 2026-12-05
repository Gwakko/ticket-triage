package evalrun

import "slices"

// Calibration constants of 02 section 6.2: reliability intervals of 0.05, accuracy needed for the
// auto and approval thresholds, the share of gold safe for safe_min_confidence, and the minimum
// number of examples above a threshold. Percentages are integers so that the comparison with the
// accuracy is exact.
const (
	BucketCount         = 20
	AutoAccuracyPct     = 98
	ApprovalAccuracyPct = 90
	SafeSharePct        = 99
	CalibrationMinimum  = 30
)

// Calibration field names.
const (
	FieldCategory   = "category"
	FieldAction     = "action"
	FieldImportance = "importance"
	FieldAdultSafe  = "adult_confidence"
)

// Bucket is one reliability interval [Lo, Lo + 0.05).
type Bucket struct {
	// Index is the interval number, 0 to 19; the last one includes 1.0.
	Index   int
	N       int
	Correct int
}

// Lower returns the lower bound of the interval as a ratio of Index / BucketCount.
func (b Bucket) Lower() float64 { return float64(b.Index) / BucketCount }

// FieldReliability is the reliability table of one confidence field and the thresholds proposed
// from it. A nil proposal means that the condition was not met by enough examples.
type FieldReliability struct {
	Field   string
	Buckets []Bucket
	Samples int
	// Auto is the proposed auto.X threshold (accuracy >= 0.98), Approval the approval.X threshold
	// (accuracy >= 0.90); for the adult confidence only Safe is proposed (share of gold safe >= 0.99).
	Auto     *float64
	Approval *float64
	Safe     *float64
}

// CalibrationReport is the calibration of one route.
type CalibrationReport struct {
	Route  string
	Fields []FieldReliability
	// Examples is the number of live examples that produced results of the route.
	Examples int
}

// Calibrate builds the reliability tables of a route from a live run (02 section 6.2): the text
// fields category, action and importance, and for image routes the adult confidence of safe verdicts
// (the answer is correct when the gold verdict is safe). Examples without gold labels and skipped
// results do not count.
func Calibrate(route string, examples []Example, results []Result) CalibrationReport {
	rep := CalibrationReport{Route: route}
	text := map[string]*[BucketCount]Bucket{
		FieldCategory: newBuckets(), FieldAction: newBuckets(), FieldImportance: newBuckets(),
	}
	adult := newBuckets()
	textN, adultN := 0, 0
	for i, ex := range examples {
		r := results[i]
		if r.Skipped {
			continue
		}
		used := false
		if g := ex.Expected.Labels; g != nil {
			for _, c := range r.Classes {
				if c.Route != route {
					continue
				}
				used = true
				textN++
				add(text[FieldCategory], c.ConfCategory, c.Category == g.Category)
				add(text[FieldAction], c.ConfAction, c.Action == g.Action)
				add(text[FieldImportance], c.ConfImportance, c.Importance == g.Importance)
			}
		}
		for _, im := range r.Images {
			if im.Route != route || im.Verdict != "safe" || im.Attachment >= len(ex.Expected.Attachments) {
				continue
			}
			used = true
			adultN++
			add(adult, im.AdultConfidence, ex.Expected.Attachments[im.Attachment].AdultContent == "safe")
		}
		if used {
			rep.Examples++
		}
	}
	if textN > 0 {
		for _, f := range []string{FieldCategory, FieldAction, FieldImportance} {
			fr := FieldReliability{Field: f, Buckets: text[f][:], Samples: textN}
			fr.Auto = propose(fr.Buckets, AutoAccuracyPct)
			fr.Approval = propose(fr.Buckets, ApprovalAccuracyPct)
			rep.Fields = append(rep.Fields, fr)
		}
	}
	if adultN > 0 {
		fr := FieldReliability{Field: FieldAdultSafe, Buckets: adult[:], Samples: adultN}
		fr.Safe = propose(fr.Buckets, SafeSharePct)
		rep.Fields = append(rep.Fields, fr)
	}
	return rep
}

func newBuckets() *[BucketCount]Bucket {
	var b [BucketCount]Bucket
	for i := range b {
		b[i].Index = i
	}
	return &b
}

// add counts a confidence in its interval; values outside [0, 1] are clamped.
func add(b *[BucketCount]Bucket, conf float64, correct bool) {
	idx := int(conf * BucketCount)
	idx = min(max(idx, 0), BucketCount-1)
	b[idx].N++
	if correct {
		b[idx].Correct++
	}
}

// propose returns the smallest bound of a non-empty interval from which the accuracy of all examples at or above
// it reaches the target with at least CalibrationMinimum examples; nil when there is none.
func propose(buckets []Bucket, targetPct int) *float64 {
	for start := range buckets {
		if buckets[start].N == 0 {
			continue // a bound with no example of its own would be arbitrary
		}
		n, ok := 0, 0
		for _, b := range buckets[start:] {
			n += b.N
			ok += b.Correct
		}
		if n >= CalibrationMinimum && ok*100 >= targetPct*n {
			v := buckets[start].Lower()
			return &v
		}
	}
	return nil
}

// RoutesOf lists, sorted, the routes of the stored classifications and image levels of a run: the
// candidates for -calibrate.
func RoutesOf(results []Result) []string {
	seen := map[string]bool{}
	for _, r := range results {
		for _, c := range r.Classes {
			seen[c.Route] = true
		}
		for _, im := range r.Images {
			seen[im.Route] = true
		}
	}
	out := make([]string, 0, len(seen))
	for r := range seen {
		out = append(out, r)
	}
	slices.Sort(out)
	return out
}
