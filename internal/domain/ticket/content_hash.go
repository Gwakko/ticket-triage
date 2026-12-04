package ticket

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
)

// ContentSHA256 computes the duplicate-detection hash of a ticket:
// sha256(customer_id + "\x00" + normalize(text) + "\x00" + sorted(original_sha256 of attachments, joined by ",")).
// normalize trims, collapses runs of whitespace into one space and lower-cases.
// Attachment hashes are compared as lower-case hex strings.
func ContentSHA256(customerID CustomerID, text string, originals [][32]byte) [32]byte {
	hexes := make([]string, len(originals))
	for i, h := range originals {
		hexes[i] = hex.EncodeToString(h[:])
	}
	slices.Sort(hexes)

	var b strings.Builder
	b.WriteString(string(customerID))
	b.WriteByte(0)
	b.WriteString(normalize(text))
	b.WriteByte(0)
	b.WriteString(strings.Join(hexes, ","))
	return sha256.Sum256([]byte(b.String()))
}

func normalize(text string) string {
	return strings.ToLower(strings.Join(strings.Fields(text), " "))
}
