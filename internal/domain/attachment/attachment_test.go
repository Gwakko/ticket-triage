package attachment_test

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
)

func params() attachment.NewParams {
	return attachment.NewParams{
		ID:                uuid.Must(uuid.NewV7()),
		TicketID:          uuid.Must(uuid.NewV7()),
		Ordinal:           0,
		Filename:          "photo.jpg",
		DeclaredMediaType: "image/jpeg",
		DetectedMediaType: attachment.MediaJPEG,
		OriginalSHA256:    [32]byte{1},
		OriginalSize:      1234,
		Width:             800,
		Height:            600,
	}
}

func newAtt(t *testing.T) attachment.Attachment {
	t.Helper()
	a, err := attachment.New(params())
	require.NoError(t, err)
	return a
}

var sanitized = attachment.Sanitized{
	SHA256: [32]byte{2}, MediaType: attachment.MediaJPEG, Width: 800, Height: 600, Size: 999, Version: "s1",
}

func TestNewDefaults(t *testing.T) {
	a := newAtt(t)
	assert.Equal(t, attachment.StatePending, a.State)
	assert.Nil(t, a.RejectCode)
	assert.Nil(t, a.SkipCode)
	assert.Nil(t, a.FinalVerdict)
}

func TestNewValidation(t *testing.T) {
	cases := []struct {
		name string
		mod  func(*attachment.NewParams)
		ok   bool
	}{
		{"ordinal 4 ok", func(p *attachment.NewParams) { p.Ordinal = 4 }, true},
		{"ordinal 5", func(p *attachment.NewParams) { p.Ordinal = 5 }, false},
		{"ordinal -1", func(p *attachment.NewParams) { p.Ordinal = -1 }, false},
		{"filename slash", func(p *attachment.NewParams) { p.Filename = "a/b.png" }, false},
		{"filename backslash", func(p *attachment.NewParams) { p.Filename = `a\b.png` }, false},
		{"filename control", func(p *attachment.NewParams) { p.Filename = "a\x00.png" }, false},
		{"filename 255 bytes ok", func(p *attachment.NewParams) { p.Filename = strings.Repeat("a", 255) }, true},
		{"filename 256 bytes", func(p *attachment.NewParams) { p.Filename = strings.Repeat("a", 256) }, false},
		{"declared 100 ok", func(p *attachment.NewParams) { p.DeclaredMediaType = strings.Repeat("a", 100) }, true},
		{"declared 101", func(p *attachment.NewParams) { p.DeclaredMediaType = strings.Repeat("a", 101) }, false},
		{"detected invalid", func(p *attachment.NewParams) { p.DetectedMediaType = "image/bmp" }, false},
		{"size 0", func(p *attachment.NewParams) { p.OriginalSize = 0 }, false},
		{"size 1 ok", func(p *attachment.NewParams) { p.OriginalSize = 1 }, true},
		{"size 10 MiB ok", func(p *attachment.NewParams) { p.OriginalSize = 10 << 20 }, true},
		{"size over 10 MiB", func(p *attachment.NewParams) { p.OriginalSize = 10<<20 + 1 }, false},
		{"width 0", func(p *attachment.NewParams) { p.Width = 0 }, false},
		{"width 12000 ok", func(p *attachment.NewParams) { p.Width, p.Height = 12000, 3333 }, true},
		{"width 12001", func(p *attachment.NewParams) { p.Width = 12001 }, false},
		{"pixels 40M ok", func(p *attachment.NewParams) { p.Width, p.Height = 8000, 5000 }, true},
		{"pixels over 40M", func(p *attachment.NewParams) { p.Width, p.Height = 8001, 5000 }, false},
		{"ticket id not v7", func(p *attachment.NewParams) { p.TicketID = uuid.New() }, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := params()
			c.mod(&p)
			_, err := attachment.New(p)
			if c.ok {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.True(t, apperr.Is(err, apperr.ValidationFailed))
		})
	}
}

func TestEnumParsing(t *testing.T) {
	for _, s := range []string{"image/jpeg", "image/png", "image/gif", "image/webp"} {
		m, err := attachment.ParseMediaType(s)
		require.NoError(t, err)
		assert.True(t, m.Valid())
	}
	_, err := attachment.ParseMediaType("image/bmp")
	assert.Error(t, err)
	for _, s := range []string{"pending", "clear", "restricted", "quarantined", "rejected", "skipped"} {
		_, err := attachment.ParseState(s)
		assert.NoError(t, err, s)
	}
	_, err = attachment.ParseState("ok")
	assert.Error(t, err)
	for _, s := range []string{"decode_failed", "too_large_after_processing", "processing_failed"} {
		_, err := attachment.ParseRejectCode(s)
		assert.NoError(t, err, s)
	}
	_, err = attachment.ParseSkipCode("image_too_small")
	assert.NoError(t, err)
	_, err = attachment.ParseSkipCode("nope")
	assert.Error(t, err)
	for _, s := range []string{"safe", "suggestive", "uncertain", "explicit"} {
		_, err := attachment.ParseVerdict(s)
		assert.NoError(t, err, s)
	}
}

var allStates = []attachment.State{
	attachment.StatePending, attachment.StateClear, attachment.StateRestricted,
	attachment.StateQuarantined, attachment.StateRejected, attachment.StateSkipped,
}

func TestCanTransitionMatrix(t *testing.T) {
	// Expected set from 01 section 2.2; everything else is forbidden.
	allowed := map[[2]attachment.State]bool{
		{attachment.StatePending, attachment.StateRejected}:       true,
		{attachment.StatePending, attachment.StateSkipped}:        true,
		{attachment.StatePending, attachment.StateClear}:          true,
		{attachment.StatePending, attachment.StateRestricted}:     true,
		{attachment.StatePending, attachment.StateQuarantined}:    true,
		{attachment.StateRestricted, attachment.StateClear}:       true,
		{attachment.StateQuarantined, attachment.StateClear}:      true,
		{attachment.StateClear, attachment.StateQuarantined}:      true,
		{attachment.StateRestricted, attachment.StateQuarantined}: true,
	}
	for _, from := range allStates {
		for _, to := range allStates {
			assert.Equal(t, allowed[[2]attachment.State{from, to}], attachment.CanTransition(from, to), "%s -> %s", from, to)
		}
	}
	assert.True(t, attachment.StateRejected.Final())
	assert.True(t, attachment.StateSkipped.Final())
	assert.False(t, attachment.StateClear.Final())
}

// reach drives an attachment to the requested state through the public methods.
func reach(t *testing.T, s attachment.State) attachment.Attachment {
	t.Helper()
	a := newAtt(t)
	switch s {
	case attachment.StatePending:
	case attachment.StateRejected:
		require.NoError(t, a.Reject(attachment.RejectDecodeFailed))
	case attachment.StateSkipped:
		a.Width, a.Height = 10, 10
		require.NoError(t, a.Skip(attachment.SkipImageTooSmall))
	case attachment.StateClear:
		require.NoError(t, a.SetSanitized(sanitized))
		require.NoError(t, a.Clear(attachment.VerdictSafe))
	case attachment.StateRestricted:
		require.NoError(t, a.SetSanitized(sanitized))
		require.NoError(t, a.Restrict(attachment.VerdictUncertain))
	case attachment.StateQuarantined:
		require.NoError(t, a.SetSanitized(sanitized))
		require.NoError(t, a.Quarantine(attachment.VerdictExplicit))
	}
	require.Equal(t, s, a.State)
	return a
}

func TestWorkerTransitions(t *testing.T) {
	type op struct {
		name string
		to   attachment.State
		do   func(*attachment.Attachment) error
	}
	ops := []op{
		{"Reject", attachment.StateRejected, func(a *attachment.Attachment) error { return a.Reject(attachment.RejectProcessingFailed) }},
		{"Skip", attachment.StateSkipped, func(a *attachment.Attachment) error {
			a.Width, a.Height = 8, 100
			return a.Skip(attachment.SkipImageTooSmall)
		}},
		{"Clear", attachment.StateClear, func(a *attachment.Attachment) error {
			if err := a.SetSanitized(sanitized); err != nil && a.State == attachment.StatePending {
				return err
			}
			return a.Clear(attachment.VerdictSafe)
		}},
		{"Restrict", attachment.StateRestricted, func(a *attachment.Attachment) error {
			_ = a.SetSanitized(sanitized)
			return a.Restrict(attachment.VerdictSuggestive)
		}},
		{"Quarantine", attachment.StateQuarantined, func(a *attachment.Attachment) error {
			_ = a.SetSanitized(sanitized)
			return a.Quarantine(attachment.VerdictExplicit)
		}},
	}
	for _, o := range ops {
		for _, start := range allStates {
			t.Run(o.name+" from "+string(start), func(t *testing.T) {
				a := reach(t, start)
				before := a
				err := o.do(&a)
				if start != attachment.StatePending {
					require.Error(t, err)
					assert.True(t, apperr.Is(err, apperr.InvalidStateTransition), "got %v", err)
					assert.Equal(t, before.State, a.State)
					return
				}
				require.NoError(t, err)
				assert.Equal(t, o.to, a.State)
			})
		}
	}
}

func TestRejectAndSkipRecordCodes(t *testing.T) {
	a := reach(t, attachment.StateRejected)
	require.NotNil(t, a.RejectCode)
	assert.Equal(t, attachment.RejectDecodeFailed, *a.RejectCode)
	assert.Nil(t, a.SkipCode)

	b := reach(t, attachment.StateSkipped)
	require.NotNil(t, b.SkipCode)
	assert.Equal(t, attachment.SkipImageTooSmall, *b.SkipCode)
	assert.Nil(t, b.RejectCode)
}

func TestSkipRequiresSmallSide(t *testing.T) {
	for _, dim := range [][2]int{{16, 16}, {16, 500}, {500, 16}} {
		a := newAtt(t)
		a.Width, a.Height = dim[0], dim[1]
		err := a.Skip(attachment.SkipImageTooSmall)
		assert.True(t, apperr.Is(err, apperr.InvalidStateTransition), "%v", dim)
		assert.Equal(t, attachment.StatePending, a.State)
	}
	for _, dim := range [][2]int{{15, 500}, {500, 15}, {1, 1}} {
		a := newAtt(t)
		a.Width, a.Height = dim[0], dim[1]
		assert.NoError(t, a.Skip(attachment.SkipImageTooSmall), "%v", dim)
	}
}

func TestFinalizeRecordsVerdictAndNeedsSanitizedData(t *testing.T) {
	a := newAtt(t)
	err := a.Clear(attachment.VerdictSafe)
	assert.True(t, apperr.Is(err, apperr.InvalidStateTransition), "no sanitized data yet")
	assert.Equal(t, attachment.StatePending, a.State)

	require.NoError(t, a.SetSanitized(sanitized))
	assert.Error(t, a.Clear(attachment.Verdict("bogus")))
	require.NoError(t, a.Restrict(attachment.VerdictUncertain))
	require.NotNil(t, a.FinalVerdict)
	assert.Equal(t, attachment.VerdictUncertain, *a.FinalVerdict)
}

func TestSetSanitizedValidation(t *testing.T) {
	bad := []attachment.Sanitized{
		{SHA256: [32]byte{2}, MediaType: attachment.MediaGIF, Width: 1, Height: 1, Size: 1, Version: "s1"},
		{SHA256: [32]byte{2}, MediaType: attachment.MediaPNG, Width: 0, Height: 1, Size: 1, Version: "s1"},
		{SHA256: [32]byte{2}, MediaType: attachment.MediaPNG, Width: 1, Height: 1, Size: 0, Version: "s1"},
		{SHA256: [32]byte{2}, MediaType: attachment.MediaPNG, Width: 1, Height: 1, Size: 1, Version: ""},
	}
	for i, s := range bad {
		a := newAtt(t)
		assert.Error(t, a.SetSanitized(s), i)
	}
	a := reach(t, attachment.StateClear)
	assert.True(t, apperr.Is(a.SetSanitized(sanitized), apperr.InvalidStateTransition))
}

func TestReviewTransitions(t *testing.T) {
	// Expected results from 01 section 2.2: restricted|quarantined -> clear, clear|restricted -> quarantined.
	cases := []struct {
		from, target attachment.State
		ok           bool
	}{
		{attachment.StateRestricted, attachment.StateClear, true},
		{attachment.StateQuarantined, attachment.StateClear, true},
		{attachment.StateClear, attachment.StateQuarantined, true},
		{attachment.StateRestricted, attachment.StateQuarantined, true},
		{attachment.StateClear, attachment.StateClear, false},
		{attachment.StateQuarantined, attachment.StateQuarantined, false},
		{attachment.StatePending, attachment.StateClear, false},
		{attachment.StatePending, attachment.StateQuarantined, false},
		{attachment.StateRejected, attachment.StateClear, false},
		{attachment.StateRejected, attachment.StateQuarantined, false},
		{attachment.StateSkipped, attachment.StateClear, false},
		{attachment.StateSkipped, attachment.StateQuarantined, false},
		{attachment.StateClear, attachment.StateRestricted, false},
		{attachment.StateQuarantined, attachment.StateRestricted, false},
		{attachment.StateRestricted, attachment.StatePending, false},
	}
	for _, c := range cases {
		t.Run(string(c.from)+" to "+string(c.target), func(t *testing.T) {
			a := reach(t, c.from)
			err := a.ReviewTo(c.target)
			if c.ok {
				require.NoError(t, err)
				assert.Equal(t, c.target, a.State)
				return
			}
			require.Error(t, err)
			assert.True(t, apperr.Is(err, apperr.InvalidStateTransition))
			assert.Equal(t, c.from, a.State)
		})
	}
}
