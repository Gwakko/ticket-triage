package port

// InjectionDetector is a local heuristic for prompt-injection attempts. It is not
// reliable: false positives only send a ticket to a human.
type InjectionDetector interface {
	// Detect checks the texts of one ticket (subject, body, image visible text) and
	// returns the identifiers of the matched pattern groups, without duplicates and
	// in a stable order. An empty result means nothing suspicious was found.
	// Identifiers never contain ticket content.
	Detect(texts []string) []string
}
