package triage

import (
	"context"

	"example.test/m/internal/domain/ticket"
	"example.test/m/internal/prompts"
	"example.test/m/internal/usecase/port"
	"example.test/m/internal/usecase/routing"
)

type Input struct {
	Text string
}
