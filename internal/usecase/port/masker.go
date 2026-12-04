package port

// Masker replaces personal data in ticket texts with numbered placeholders.
type Masker interface {
	// Mask masks every text. The texts belong to one ticket (subject, body, image
	// summaries): the same value gets the same placeholder in all of them, and
	// numbering starts at 1 in order of first appearance, separately per type.
	// The result has the same length and order as the input.
	Mask(texts []string) []string
}
