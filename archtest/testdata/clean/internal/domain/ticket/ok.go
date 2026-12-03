package ticket

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"example.test/m/internal/domain/apperr"
	"github.com/google/uuid"
)

type Ticket struct {
	ID   uuid.UUID
	Text string
}
