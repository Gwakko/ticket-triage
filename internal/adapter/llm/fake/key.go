package fake

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

// Steps of the response key (03 section 9).
const (
	StepClassify   = "classify"
	StepImage      = "image"
	StepAdultCheck = "adult_check"
)

// Key is the response key of 03 section 9: hex sha256 of step, tier, prompt version and content
// key joined with newlines. The route and the provider instance are not part of it, so a fallback
// to another instance gets the same answer.
func Key(step string, tier resultmeta.Tier, promptVersion, contentKey string) string {
	sum := sha256.Sum256([]byte(step + "\n" + string(tier) + "\n" + promptVersion + "\n" + contentKey))
	return hex.EncodeToString(sum[:])
}

// ClassifyContentKey is the content key of a classify call: the user message sent to the model
// (it is built from the masked, cleaned and truncated text, so it identifies the masked input).
func ClassifyContentKey(userText string) string { return userText }

// ImageContentKey is the content key of an image or adult_check call: the hex SHA-256 of the
// sanitized image bytes.
func ImageContentKey(sanitized []byte) string {
	sum := sha256.Sum256(sanitized)
	return hex.EncodeToString(sum[:])
}

// stepOf derives the step from the routing stage, or from the schema name when the stage is empty.
func stepOf(req port.TextRequest) string {
	switch routing.Stage(req.Trace.Stage) {
	case routing.StageTicketClassify, routing.StageTicketEscalate:
		return StepClassify
	case routing.StageImageAnalyze, routing.StageImageEscalate:
		return StepImage
	case routing.StageImageAdultCheck:
		return StepAdultCheck
	}
	switch {
	case strings.HasPrefix(req.SchemaName, "classification"):
		return StepClassify
	case strings.HasPrefix(req.SchemaName, "adult_check"):
		return StepAdultCheck
	case strings.HasPrefix(req.SchemaName, "image_analysis"):
		return StepImage
	}
	return StepClassify
}

// TextKey computes the response key of a text request.
func TextKey(req port.TextRequest) string {
	return Key(stepOf(req), req.Trace.Tier, req.PromptVersion, ClassifyContentKey(req.UserText))
}

// ImageKey computes the response key of an image request.
func ImageKey(req port.ImageRequest) string {
	return Key(stepOf(req.TextRequest), req.Trace.Tier, req.PromptVersion, ImageContentKey(req.Image.Bytes))
}
