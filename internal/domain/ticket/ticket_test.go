package ticket_test

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/domain/ticket"
)

var t0 = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

// fakeClock is a settable clock; the domain itself never reads the time.
type fakeClock struct{ now time.Time }

func (c *fakeClock) Now() time.Time { return c.now }
func (c *fakeClock) Advance(d time.Duration) time.Time {
	c.now = c.now.Add(d)
	return c.now
}

func params() ticket.NewParams {
	return ticket.NewParams{
		ID:             uuid.Must(uuid.NewV7()),
		CustomerID:     "cust-1",
		Channel:        "email",
		Subject:        "Where is my order",
		Text:           "Hello",
		IdempotencyKey: "key-12345678",
		SubmittedBy:    "ops",
		MaxProcessing:  10 * time.Minute,
	}
}

func newTicket(t *testing.T) ticket.Ticket {
	t.Helper()
	tk, err := ticket.NewTicket(params(), t0)
	require.NoError(t, err)
	return tk
}

func TestNewTicketDefaults(t *testing.T) {
	tk := newTicket(t)
	assert.Equal(t, ticket.StatusQueued, tk.Status)
	assert.Equal(t, int64(1), tk.Version)
	assert.Equal(t, t0, tk.CreatedAt)
	assert.Equal(t, t0, tk.UpdatedAt)
	assert.Equal(t, t0.Add(10*time.Minute), tk.ProcessingDeadline)
	assert.Nil(t, tk.DecidedAt)
	assert.Nil(t, tk.CancelRequestedAt)
	assert.Nil(t, tk.DuplicateOf)
	assert.Equal(t, 0, tk.AttachmentCount)
}

func TestNewTicketTimeIsUTC(t *testing.T) {
	local := time.FixedZone("x", 3*3600)
	tk, err := ticket.NewTicket(params(), t0.In(local))
	require.NoError(t, err)
	assert.Equal(t, time.UTC, tk.CreatedAt.Location())
}

// Covers: EC-12
func TestNewTicketStripsControlCharacters(t *testing.T) {
	cases := []struct {
		name          string
		subject, text string
		wantSubject   string
		wantText      string
	}{
		{"nul bel esc in text", "s", "a\x00b\x07c\x1bd", "s", "abcd"},
		{"nul bel esc in subject", "x\x00y\x07z\x1bw", "t", "xyzw", "t"},
		{"newline carriage return tab kept in text", "s", "l1\nl2\r\nl3\tend", "s", "l1\nl2\r\nl3\tend"},
		{"tab kept in subject", "a\tb", "t", "a\tb", "t"},
		{"newline removed from subject", "a\nb", "t", "ab", "t"},
		{"mixed", "S\x00\t", "x\x00\ny\x07\tz", "S\t", "x\ny\tz"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := params()
			p.Subject, p.Text = c.subject, c.text
			tk, err := ticket.NewTicket(p, t0)
			require.NoError(t, err)
			assert.Equal(t, c.wantSubject, tk.Subject)
			assert.Equal(t, c.wantText, tk.Text)
			assert.Equal(t, ticket.StatusQueued, tk.Status)
		})
	}
}

// Covers: EC-12
func TestNewTicketOnlyControlTextIsEmpty(t *testing.T) {
	p := params()
	p.Text = "\x00\x07\x1b"
	_, err := ticket.NewTicket(p, t0)
	assert.True(t, apperr.Is(err, apperr.EmptyTicket))
}

func TestNewTicketValidation(t *testing.T) {
	sha := [32]byte{1}
	cases := []struct {
		name string
		mod  func(*ticket.NewParams)
		code apperr.Code
	}{
		{"empty text no attachments", func(p *ticket.NewParams) { p.Text = "  \n\t " }, apperr.EmptyTicket},
		{"text at limit ok handled below", func(p *ticket.NewParams) { p.Text = strings.Repeat("a", 50001) }, apperr.TextTooLong},
		{"six attachments", func(p *ticket.NewParams) { p.AttachmentSHA256 = make([][32]byte, 6) }, apperr.TooManyAttachments},
		{"bad channel", func(p *ticket.NewParams) { p.Channel = "fax" }, apperr.ValidationFailed},
		{"bad customer", func(p *ticket.NewParams) { p.CustomerID = "a b" }, apperr.ValidationFailed},
		{"empty customer", func(p *ticket.NewParams) { p.CustomerID = "" }, apperr.ValidationFailed},
		{"customer 65", func(p *ticket.NewParams) { p.CustomerID = strings.Repeat("a", 65) }, apperr.ValidationFailed},
		{"subject 201 runes", func(p *ticket.NewParams) { p.Subject = strings.Repeat("я", 201) }, apperr.ValidationFailed},
		{"key too short", func(p *ticket.NewParams) { p.IdempotencyKey = "short" }, apperr.InvalidIdempotencyKey},
		{"key bad char", func(p *ticket.NewParams) { p.IdempotencyKey = "key 12345678" }, apperr.InvalidIdempotencyKey},
		{"key too long", func(p *ticket.NewParams) { p.IdempotencyKey = strings.Repeat("k", 129) }, apperr.InvalidIdempotencyKey},
		{"id not v7", func(p *ticket.NewParams) { p.ID = uuid.New() }, apperr.ValidationFailed},
		{"nil id", func(p *ticket.NewParams) { p.ID = uuid.Nil }, apperr.ValidationFailed},
		{"no submitter", func(p *ticket.NewParams) { p.SubmittedBy = "" }, apperr.ValidationFailed},
		{"zero budget", func(p *ticket.NewParams) { p.MaxProcessing = 0 }, apperr.ValidationFailed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := params()
			c.mod(&p)
			_, err := ticket.NewTicket(p, t0)
			require.Error(t, err)
			assert.True(t, apperr.Is(err, c.code), "got %v", err)
		})
	}

	t.Run("boundaries accepted", func(t *testing.T) {
		p := params()
		p.Text = strings.Repeat("я", 50000)
		p.Subject = strings.Repeat("я", 200)
		p.CustomerID = strings.Repeat("a", 64)
		p.IdempotencyKey = "AZaz09._:-" // 10 characters
		_, err := ticket.NewTicket(p, t0)
		require.NoError(t, err)
	})
	t.Run("empty text allowed with an attachment", func(t *testing.T) {
		p := params()
		p.Text = ""
		p.AttachmentSHA256 = [][32]byte{sha}
		tk, err := ticket.NewTicket(p, t0)
		require.NoError(t, err)
		assert.Equal(t, 1, tk.AttachmentCount)
	})
	t.Run("five attachments accepted", func(t *testing.T) {
		p := params()
		p.AttachmentSHA256 = make([][32]byte, 5)
		tk, err := ticket.NewTicket(p, t0)
		require.NoError(t, err)
		assert.Equal(t, 5, tk.AttachmentCount)
	})
}

func TestEnumParsing(t *testing.T) {
	for _, s := range []string{"email", "chat", "web_form", "mobile_app"} {
		c, err := ticket.ParseChannel(s)
		require.NoError(t, err)
		assert.True(t, c.Valid())
	}
	for _, s := range []string{"", "Email", "sms"} {
		_, err := ticket.ParseChannel(s)
		assert.Error(t, err, s)
	}
	for _, s := range []string{"queued", "processing", "auto_handled", "in_review", "resolved", "cancelled"} {
		v, err := ticket.ParseStatus(s)
		require.NoError(t, err)
		assert.Equal(t, s, string(v))
	}
	_, err := ticket.ParseStatus("done")
	assert.Error(t, err)
	assert.False(t, ticket.Status("").Valid())
}

// allStatuses lists every status; the expected transition set below is taken from 01 section 3.
var allStatuses = []ticket.Status{
	ticket.StatusQueued, ticket.StatusProcessing, ticket.StatusAutoHandled,
	ticket.StatusInReview, ticket.StatusResolved, ticket.StatusCancelled,
}

func TestCanTransitionMatrix(t *testing.T) {
	allowed := map[[2]ticket.Status]bool{
		{ticket.StatusQueued, ticket.StatusProcessing}:      true,
		{ticket.StatusQueued, ticket.StatusCancelled}:       true,
		{ticket.StatusProcessing, ticket.StatusAutoHandled}: true,
		{ticket.StatusProcessing, ticket.StatusInReview}:    true,
		{ticket.StatusProcessing, ticket.StatusCancelled}:   true,
		{ticket.StatusInReview, ticket.StatusResolved}:      true,
	}
	for _, from := range allStatuses {
		for _, to := range allStatuses {
			assert.Equal(t, allowed[[2]ticket.Status{from, to}], ticket.CanTransition(from, to), "%s -> %s", from, to)
		}
	}
	for _, s := range []ticket.Status{ticket.StatusAutoHandled, ticket.StatusResolved, ticket.StatusCancelled} {
		assert.True(t, s.Terminal(), s)
	}
	for _, s := range []ticket.Status{ticket.StatusQueued, ticket.StatusProcessing, ticket.StatusInReview} {
		assert.False(t, s.Terminal(), s)
	}
}

// reach drives a fresh ticket to the given status through the public methods.
func reach(t *testing.T, clk *fakeClock, s ticket.Status) ticket.Ticket {
	t.Helper()
	tk := newTicket(t)
	must := func(err error) { require.NoError(t, err) }
	switch s {
	case ticket.StatusQueued:
	case ticket.StatusProcessing:
		must(tk.StartProcessing(clk.Advance(time.Second)))
	case ticket.StatusAutoHandled:
		must(tk.StartProcessing(clk.Advance(time.Second)))
		must(tk.Decide(ticket.AutoHandled, clk.Advance(time.Second)))
	case ticket.StatusInReview:
		must(tk.StartProcessing(clk.Advance(time.Second)))
		must(tk.Decide(ticket.InReview, clk.Advance(time.Second)))
	case ticket.StatusResolved:
		must(tk.StartProcessing(clk.Advance(time.Second)))
		must(tk.Decide(ticket.InReview, clk.Advance(time.Second)))
		must(tk.Resolve(clk.Advance(time.Second)))
	case ticket.StatusCancelled:
		must(tk.Cancel(clk.Advance(time.Second)))
	}
	require.Equal(t, s, tk.Status)
	return tk
}

func TestMethodsAgainstEveryStartingStatus(t *testing.T) {
	type op struct {
		name string
		do   func(*ticket.Ticket, time.Time) error
		// from maps a starting status to the expected resulting status; absent means forbidden.
		from map[ticket.Status]ticket.Status
	}
	ops := []op{
		{"StartProcessing", func(tk *ticket.Ticket, n time.Time) error { return tk.StartProcessing(n) },
			map[ticket.Status]ticket.Status{ticket.StatusQueued: ticket.StatusProcessing}},
		{"Decide auto", func(tk *ticket.Ticket, n time.Time) error { return tk.Decide(ticket.AutoHandled, n) },
			map[ticket.Status]ticket.Status{ticket.StatusProcessing: ticket.StatusAutoHandled}},
		{"Decide review", func(tk *ticket.Ticket, n time.Time) error { return tk.Decide(ticket.InReview, n) },
			map[ticket.Status]ticket.Status{ticket.StatusProcessing: ticket.StatusInReview}},
		{"Resolve", func(tk *ticket.Ticket, n time.Time) error { return tk.Resolve(n) },
			map[ticket.Status]ticket.Status{ticket.StatusInReview: ticket.StatusResolved}},
		{"Cancel", func(tk *ticket.Ticket, n time.Time) error {
			// A processing ticket is cancelled by the worker only after a cancel request.
			if tk.Status == ticket.StatusProcessing {
				if err := tk.RequestCancel(n); err != nil {
					return err
				}
			}
			return tk.Cancel(n)
		}, map[ticket.Status]ticket.Status{ticket.StatusQueued: ticket.StatusCancelled, ticket.StatusProcessing: ticket.StatusCancelled}},
	}
	for _, o := range ops {
		for _, start := range allStatuses {
			t.Run(o.name+" from "+string(start), func(t *testing.T) {
				clk := &fakeClock{now: t0}
				tk := reach(t, clk, start)
				before := tk
				now := clk.Advance(time.Minute)
				err := o.do(&tk, now)
				want, ok := o.from[start]
				if !ok {
					require.Error(t, err)
					assert.True(t, apperr.Is(err, apperr.InvalidStateTransition), "got %v", err)
					assert.Equal(t, before, tk, "a refused transition must not change the ticket")
					return
				}
				require.NoError(t, err)
				assert.Equal(t, want, tk.Status)
				assert.Equal(t, now, tk.UpdatedAt)
				assert.Greater(t, tk.Version, before.Version)
			})
		}
	}
}

func TestDecideSetsDecidedAtAndVersion(t *testing.T) {
	clk := &fakeClock{now: t0}
	tk := reach(t, clk, ticket.StatusProcessing)
	v := tk.Version
	now := clk.Advance(time.Second)
	require.NoError(t, tk.Decide(ticket.InReview, now))
	require.NotNil(t, tk.DecidedAt)
	assert.Equal(t, now, *tk.DecidedAt)
	assert.Equal(t, v+1, tk.Version)
}

func TestDecideRejectsUnknownDisposition(t *testing.T) {
	clk := &fakeClock{now: t0}
	tk := reach(t, clk, ticket.StatusProcessing)
	assert.Error(t, tk.Decide(ticket.Disposition(0), clk.Now()))
	assert.Equal(t, ticket.StatusProcessing, tk.Status)
}

func TestCancelProcessingRequiresCancelRequest(t *testing.T) {
	clk := &fakeClock{now: t0}
	tk := reach(t, clk, ticket.StatusProcessing)
	err := tk.Cancel(clk.Advance(time.Second))
	assert.True(t, apperr.Is(err, apperr.InvalidStateTransition))

	require.NoError(t, tk.RequestCancel(clk.Advance(time.Second)))
	require.NoError(t, tk.Cancel(clk.Advance(time.Second)))
	assert.Equal(t, ticket.StatusCancelled, tk.Status)
}

func TestRequestCancel(t *testing.T) {
	for _, start := range []ticket.Status{ticket.StatusQueued, ticket.StatusProcessing} {
		clk := &fakeClock{now: t0}
		tk := reach(t, clk, start)
		now := clk.Advance(time.Second)
		require.NoError(t, tk.RequestCancel(now))
		require.NotNil(t, tk.CancelRequestedAt)
		assert.Equal(t, now, *tk.CancelRequestedAt)
		assert.Equal(t, start, tk.Status, "a request alone does not change the status")

		v := tk.Version
		require.NoError(t, tk.RequestCancel(clk.Advance(time.Second)))
		assert.Equal(t, now, *tk.CancelRequestedAt, "repeat keeps the first timestamp")
		assert.Equal(t, v, tk.Version, "repeat is a no-op")
	}
	for _, start := range []ticket.Status{
		ticket.StatusAutoHandled, ticket.StatusInReview, ticket.StatusResolved, ticket.StatusCancelled,
	} {
		clk := &fakeClock{now: t0}
		tk := reach(t, clk, start)
		err := tk.RequestCancel(clk.Advance(time.Second))
		assert.True(t, apperr.Is(err, apperr.InvalidStateTransition), start)
		assert.Nil(t, tk.CancelRequestedAt)
	}
}

func TestContentSHA256(t *testing.T) {
	h1 := sha256.Sum256([]byte("one"))
	h2 := sha256.Sum256([]byte("two"))
	hex1, hex2 := hex.EncodeToString(h1[:]), hex.EncodeToString(h2[:])
	first, second := hex1, hex2
	if first > second {
		first, second = second, first
	}

	// Expected value built by hand from the formula in 01 section 2.1.
	want := sha256.Sum256([]byte("cust-1\x00hello big world\x00" + first + "," + second))
	got := ticket.ContentSHA256("cust-1", "  Hello \n\tBIG   World ", [][32]byte{h1, h2})
	assert.Equal(t, want, got)

	t.Run("attachment order does not matter", func(t *testing.T) {
		assert.Equal(t, got, ticket.ContentSHA256("cust-1", "hello big world", [][32]byte{h2, h1}))
	})
	t.Run("no attachments", func(t *testing.T) {
		want := sha256.Sum256([]byte("cust-1\x00hi\x00"))
		assert.Equal(t, want, ticket.ContentSHA256("cust-1", "Hi", nil))
	})
	t.Run("customer matters", func(t *testing.T) {
		assert.NotEqual(t, ticket.ContentSHA256("cust-1", "hi", nil), ticket.ContentSHA256("cust-2", "hi", nil))
	})
	t.Run("text matters", func(t *testing.T) {
		assert.NotEqual(t, ticket.ContentSHA256("cust-1", "hi", nil), ticket.ContentSHA256("cust-1", "ho", nil))
	})
	t.Run("attachments matter", func(t *testing.T) {
		assert.NotEqual(t, ticket.ContentSHA256("cust-1", "hi", nil), ticket.ContentSHA256("cust-1", "hi", [][32]byte{h1}))
	})
	t.Run("input slice is not reordered", func(t *testing.T) {
		in := [][32]byte{h2, h1}
		ticket.ContentSHA256("cust-1", "x", in)
		assert.Equal(t, [][32]byte{h2, h1}, in)
	})
	t.Run("NewTicket stores the same hash over the cleaned text", func(t *testing.T) {
		p := params()
		p.Text = "He\x00llo  World"
		p.AttachmentSHA256 = [][32]byte{h1}
		tk, err := ticket.NewTicket(p, t0)
		require.NoError(t, err)
		assert.Equal(t, ticket.ContentSHA256("cust-1", "hello world", [][32]byte{h1}), tk.ContentSHA256)
	})
}
