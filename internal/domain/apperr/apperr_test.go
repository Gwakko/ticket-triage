package apperr_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
)

func TestErrorFormatAndCode(t *testing.T) {
	err := apperr.New(apperr.ValidationFailed, "bad field", apperr.Field{Field: "ticket.channel", Code: "invalid_enum"})
	assert.Equal(t, "validation_failed: bad field", err.Error())
	assert.Equal(t, "validation_failed", string(err.Code))
	require.Len(t, err.Fields, 1)

	wrapped := fmt.Errorf("submit: %w", err)
	code, ok := apperr.CodeOf(wrapped)
	require.True(t, ok)
	assert.Equal(t, apperr.ValidationFailed, code)
	assert.True(t, apperr.Is(wrapped, apperr.ValidationFailed))
	assert.False(t, apperr.Is(wrapped, apperr.EmptyTicket))
	_, ok = apperr.CodeOf(fmt.Errorf("plain"))
	assert.False(t, ok)
}
