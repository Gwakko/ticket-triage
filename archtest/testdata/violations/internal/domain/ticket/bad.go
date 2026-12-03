package ticket

import (
	"context"
	"encoding/json"

	"example.test/m/internal/usecase/port"
	"github.com/other/lib"
)

type Ticket struct {
	ID string `json:"id"`
}
