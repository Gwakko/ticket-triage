package ticket

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

type fixture struct {
	A string `json:"a"`
}
