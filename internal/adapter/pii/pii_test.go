package pii_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/pii"
)

func maskOne(s string) string { return pii.New().Mask([]string{s})[0] }

// Covers: EC-110
func TestMask_EachType(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"email", "write to anna.k+tickets@example.com please", "write to [EMAIL_1] please"},
		{"phone with country code", "call +1 212 555 0142 today", "call [PHONE_1] today"},
		{"phone with brackets", "call +1 (212) 555-0142 today", "call [PHONE_1] today"},
		{"card visa test PAN", "card 4111 1111 1111 1111 was charged", "card [CARD_1] was charged"},
		{"card mastercard test PAN with dashes", "card 5555-5555-5555-4444.", "card [CARD_1]."},
		{"card amex test PAN, 15 digits", "card 378282246310005 here", "card [CARD_1] here"},
		{"card without separators", "card 4111111111111111", "card [CARD_1]"},
		{"IBAN GB, grouped", "pay to GB82 WEST 1234 5698 7654 32 now", "pay to [IBAN_1] now"},
		{"IBAN DE, grouped", "IBAN DE89 3704 0044 0532 0130 00.", "IBAN [IBAN_1]."},
		{"IBAN DE, compact", "IBAN DE89370400440532013000 end", "IBAN [IBAN_1] end"},
		{"IBAN lower case", "iban gb82 west 1234 5698 7654 32", "iban [IBAN_1]"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			require.Equal(t, c.want, maskOne(c.in))
		})
	}
}

// Covers: EC-110
func TestMask_AllTypesTogether(t *testing.T) {
	in := "Mail a@example.org, phone +1 212 555 0142, card 4111 1111 1111 1111, IBAN GB82 WEST 1234 5698 7654 32."
	want := "Mail [EMAIL_1], phone [PHONE_1], card [CARD_1], IBAN [IBAN_1]."
	require.Equal(t, want, maskOne(in))
}

func TestMask_IBANFollowedByWords(t *testing.T) {
	in := "IBAN GB82 WEST 1234 5698 7654 32 pays monthly"
	require.Equal(t, "IBAN [IBAN_1] pays monthly", maskOne(in))
}

func TestMask_Negative(t *testing.T) {
	cases := []struct{ name, in string }{
		{"plain text", "my screen is broken and I want a refund"},
		{"short digits", "ticket 1234567"},
		{"eight digit number", "code 1234 5678"},
		{"date", "on 2026-12-04 at 10:30"},
		{"not an email", "user at example dot com, @handle"},
		{"too many digits for phone", "ref 123456789012 3456"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			require.Equal(t, c.in, maskOne(c.in))
		})
	}
}

// Covers: EC-111
func TestMask_SixteenDigitsNotLuhn(t *testing.T) {
	cases := []string{
		"number 4111111111111112 is mine",
		"number 4111 1111 1111 1112 is mine",
		"number 1234-5678-9012-3456 is mine",
	}
	for _, in := range cases {
		require.Equal(t, in, maskOne(in), in)
	}
}

// Covers: EC-113
func TestMask_OrderNumberKept(t *testing.T) {
	in := "Order A-100234 has not arrived"
	require.Equal(t, in, maskOne(in))
}

// Covers: EC-114
func TestMask_SameValueSameNumber(t *testing.T) {
	in := "a@example.com wrote, again a@example.com, also b@example.com"
	want := "[EMAIL_1] wrote, again [EMAIL_1], also [EMAIL_2]"
	require.Equal(t, want, maskOne(in))
}

// Covers: EC-114
func TestMask_NumberingPerTypeAndAcrossTexts(t *testing.T) {
	got := pii.New().Mask([]string{
		"subject a@example.com",
		"body b@example.com and +1 212 555 0142 and a@example.com",
		"image text: +1 212 555 0199 and +1 212 555 0142",
	})
	require.Equal(t, []string{
		"subject [EMAIL_1]",
		"body [EMAIL_2] and [PHONE_1] and [EMAIL_1]",
		"image text: [PHONE_2] and [PHONE_1]",
	}, got)
}

func TestMask_EmailCaseInsensitiveAndNilInput(t *testing.T) {
	require.Equal(t, "[EMAIL_1] [EMAIL_1]", maskOne("A@Example.com a@example.com"))
	require.Empty(t, pii.New().Mask(nil))
	require.Equal(t, []string{""}, pii.New().Mask([]string{""}))
}

func TestMask_IBANBadChecksumNotMasked(t *testing.T) {
	require.NotContains(t, maskOne("IBAN GB82 WEST 1234 5698 7654 33"), "[IBAN_")
	require.NotContains(t, maskOne("IBAN GB83WEST12345698765432"), "[IBAN_")
}

// A card followed by a further group of digits (an expiry date, a CVV) is still a card: the window
// of the card is found inside the run of digit groups (M6.2 finding).
func TestMask_CardWindows(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"expiry after the card", "pay 4111 1111 1111 1111 12/29 now", "pay [CARD_1] 12/29 now"},
		{"cvv group after the card", "card 4111 1111 1111 1111 123", "card [CARD_1] 123"},
		{"hyphens and a following group", "4111-1111-1111-1111-12 end", "[CARD_1]-12 end"},
		{"group before the card", "id 12 4111 1111 1111 1111 end", "id 12 [CARD_1] end"},
		{"fifteen digit card", "amex 3782 822463 10005 ok", "amex [CARD_1] ok"},
		{"nineteen digit card", "4111 1111 1111 1111 110 ok", "[CARD_1] ok"},
		{"two cards in a row", "4111 1111 1111 1111 5500 0000 0000 0004", "[CARD_1] [CARD_2]"},
		{"same card twice keeps its number", "4111111111111111 and 4111 1111 1111 1111 12", "[CARD_1] and [CARD_1] 12"},
		{"no separators", "4111111111111111", "[CARD_1]"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			require.Equal(t, c.want, maskOne(c.in))
		})
	}
}

// Covers: EC-111
func TestMask_NotACardWindows(t *testing.T) {
	cases := []struct{ name, in string }{
		{"sixteen digits, no Luhn, with a tail", "number 4111 1111 1111 1112 12/29 is mine"},
		{"eighteen digits, no Luhn window", "number 1234 5678 9012 3456 78 is mine"},
		{"two numbers split by a double space", "4111 1111  1111 1111"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			require.Equal(t, c.in, maskOne(c.in))
		})
	}
}
