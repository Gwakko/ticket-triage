package triage

import (
	"example.test/m/internal/adapter/postgres"
	"example.test/m/internal/config"
	"example.test/m/internal/usecase/port"
	"github.com/anthropics/anthropic-sdk-go/v2"
)

type Input struct {
	Text string `json:"text"`
}
