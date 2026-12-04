package ticket

import "github.com/Gwakko/ticket-triage/internal/domain/apperr"

// CustomerID identifies the customer who sent the ticket: 1-64 characters of [A-Za-z0-9._:-].
type CustomerID string

// IdempotencyKey is the client-supplied key of a submit request: 8-128 characters of [A-Za-z0-9._:-].
type IdempotencyKey string

// ParseCustomerID validates and converts a string.
func ParseCustomerID(s string) (CustomerID, error) {
	if !idChars(s, 1, 64) {
		return "", apperr.New(apperr.ValidationFailed, "customer_id must match ^[A-Za-z0-9._:-]{1,64}$",
			apperr.Field{Field: "customer_id", Code: "invalid_format"})
	}
	return CustomerID(s), nil
}

// ParseIdempotencyKey validates and converts a string.
func ParseIdempotencyKey(s string) (IdempotencyKey, error) {
	if !idChars(s, 8, 128) {
		return "", apperr.New(apperr.InvalidIdempotencyKey, "idempotency key must match ^[A-Za-z0-9._:-]{8,128}$")
	}
	return IdempotencyKey(s), nil
}

func idChars(s string, minLen, maxLen int) bool {
	if len(s) < minLen || len(s) > maxLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '.', c == '_', c == ':', c == '-':
		default:
			return false
		}
	}
	return true
}
