// Package listreviews implements the review queue (docs/spec/04_api.md section 2.4).
package listreviews

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/domain/review"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// Page size limits of the queue.
const (
	DefaultLimit = 20
	MaxLimit     = 100
)

// Deps are the collaborators of the use case.
type Deps struct {
	Tx port.TxRunner
}

// UseCase lists the review queue.
type UseCase struct {
	d Deps
}

// New builds the use case.
func New(d Deps) *UseCase { return &UseCase{d: d} }

// Input is a queue request. Empty Status means open; zero Limit means DefaultLimit.
type Input struct {
	Actor    port.Actor
	Status   string
	Priority string
	Limit    int
	// Cursor is the NextCursor of the previous page; empty for the first page.
	Cursor string
}

// Item is one row of the queue.
type Item struct {
	ReviewID  uuid.UUID
	TicketID  uuid.UUID
	Kind      review.Kind
	Priority  review.Priority
	Reasons   []string
	Status    review.Status
	Version   int64
	CreatedAt time.Time
}

// Output is a page of the queue. NextCursor is empty on the last page.
type Output struct {
	Items      []Item
	NextCursor string
}

// Execute returns one page. The parameters are checked first: invalid_parameter for status,
// priority and limit, invalid_cursor for a cursor that cannot be read or belongs to the other
// status.
func (u *UseCase) Execute(ctx context.Context, in Input) (Output, error) {
	if in.Actor.Role != port.RoleReviewer {
		return Output{}, apperr.New(apperr.Forbidden, "the role cannot read the review queue")
	}
	q, err := query(in)
	if err != nil {
		return Output{}, err
	}
	var rows []port.ReviewSummary
	err = u.d.Tx.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		var lerr error
		rows, lerr = tx.Reviews.List(ctx, q)
		return lerr
	})
	if err != nil {
		return Output{}, fmt.Errorf("list reviews: %w", err)
	}
	out := Output{Items: make([]Item, 0, len(rows))}
	more := len(rows) > q.Limit-1
	if more {
		rows = rows[:q.Limit-1]
	}
	for _, r := range rows {
		reasons := r.Reasons
		if reasons == nil {
			reasons = []string{}
		}
		out.Items = append(out.Items, Item{
			ReviewID: r.ID, TicketID: r.TicketID, Kind: r.Kind, Priority: r.Priority, Reasons: reasons,
			Status: r.Status, Version: r.Version, CreatedAt: r.CreatedAt,
		})
	}
	if more && len(rows) > 0 {
		out.NextCursor = encodeCursor(q.Status, rows[len(rows)-1])
	}
	return out, nil
}

// query validates the input and builds the repository query. It asks for one row more than the
// page size to learn whether another page exists: Limit of the query is the page size plus one,
// and Execute cuts it back.
func query(in Input) (port.ReviewQuery, error) {
	status := review.StatusOpen
	if in.Status != "" {
		s, err := review.ParseStatus(in.Status)
		if err != nil {
			return port.ReviewQuery{}, apperr.New(apperr.InvalidParameter, "status must be open or resolved")
		}
		status = s
	}
	q := port.ReviewQuery{Status: status}
	if in.Priority != "" {
		p, err := review.ParsePriority(in.Priority)
		if err != nil {
			return port.ReviewQuery{}, apperr.New(apperr.InvalidParameter, "priority must be critical, high, normal or low")
		}
		q.Priority = &p
	}
	limit := in.Limit
	if limit == 0 {
		limit = DefaultLimit
	}
	if limit < 1 || limit > MaxLimit {
		return port.ReviewQuery{}, apperr.New(apperr.InvalidParameter, fmt.Sprintf("limit must be between 1 and %d", MaxLimit))
	}
	q.Limit = limit + 1
	if in.Cursor != "" {
		key, err := decodeCursor(in.Cursor, status)
		if err != nil {
			return port.ReviewQuery{}, err
		}
		q.After = &key
	}
	return q, nil
}

// encodeCursor packs the sort key of the last row and the status it belongs to (a cursor of the
// open queue is no cursor of the resolved one) into base64url JSON with string members.
func encodeCursor(status review.Status, last port.ReviewSummary) string {
	c := map[string]string{"s": string(status), "i": last.ID.String()}
	if status == review.StatusResolved {
		c["t"] = last.ResolvedAt.UTC().Format(time.RFC3339Nano)
	} else {
		c["r"] = strconv.Itoa(last.Priority.Rank())
		c["t"] = last.CreatedAt.UTC().Format(time.RFC3339Nano)
	}
	raw, err := json.Marshal(c)
	if err != nil { // a map of strings cannot fail
		panic(fmt.Sprintf("encode review cursor: %v", err))
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeCursor(s string, status review.Status) (port.ReviewKey, error) {
	bad := apperr.New(apperr.InvalidCursor, "the cursor is not valid for this queue")
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return port.ReviewKey{}, bad
	}
	var c map[string]string
	if err := json.Unmarshal(raw, &c); err != nil || c["s"] != string(status) {
		return port.ReviewKey{}, bad
	}
	id, err := uuid.Parse(c["i"])
	at, terr := time.Parse(time.RFC3339Nano, c["t"])
	if err != nil || terr != nil || id == uuid.Nil {
		return port.ReviewKey{}, bad
	}
	rank := 0
	if status == review.StatusOpen {
		rank, err = strconv.Atoi(c["r"])
		if err != nil || rank < 1 || rank > 4 {
			return port.ReviewKey{}, bad
		}
	}
	return port.ReviewKey{Rank: rank, At: at, ID: id}, nil
}
