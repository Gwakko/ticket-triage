package httpapi

import (
	"net/http"
	"os"

	"example.test/m/internal/adapter/httpapi/gen"
	"example.test/m/internal/domain/ticket"
	"example.test/m/internal/usecase/port"
)

type dto struct {
	ID string `json:"id"`
}
