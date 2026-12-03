package httpapi_test

import (
	"context"
	"sort"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/httpapi/gen"
)

func TestOpenAPI_IsValid(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromFile("../../../api/openapi.yaml")
	require.NoError(t, err)
	require.NoError(t, doc.Validate(context.Background()))
}

func TestOpenAPI_GeneratedCodeEmbedsTheSameOperations(t *testing.T) {
	loader := openapi3.NewLoader()
	file, err := loader.LoadFromFile("../../../api/openapi.yaml")
	require.NoError(t, err)
	embedded, err := gen.GetSwagger()
	require.NoError(t, err)
	require.Equal(t, operations(file), operations(embedded),
		"generated code is stale: run make gen")
}

func TestOpenAPI_DescribesEveryEndpointOf04(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromFile("../../../api/openapi.yaml")
	require.NoError(t, err)
	require.Equal(t, []string{
		"GET /attachments/{id}/content",
		"GET /audit",
		"GET /reviews",
		"GET /reviews/{id}",
		"GET /routing",
		"GET /tickets/{id}",
		"POST /reviews/{id}/resolve",
		"POST /tickets",
		"POST /tickets/{id}/cancel",
	}, operations(doc))
}

func TestOpenAPI_RequestBodiesAndSecurity(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromFile("../../../api/openapi.yaml")
	require.NoError(t, err)

	require.NotNil(t, doc.Security)
	require.Len(t, doc.Security, 1)
	require.Contains(t, doc.Security[0], "bearerAuth")

	submit := doc.Paths.Find("/tickets").Post
	require.Equal(t, "submitTicket", submit.OperationID)
	require.NotNil(t, submit.RequestBody.Value.Content.Get("multipart/form-data"))

	resolve := doc.Paths.Find("/reviews/{id}/resolve").Post
	require.NotNil(t, resolve.RequestBody.Value.Content.Get("application/json"))
}

func operations(doc *openapi3.T) []string {
	var ops []string
	for path, item := range doc.Paths.Map() {
		for method := range item.Operations() {
			ops = append(ops, method+" "+path)
		}
	}
	sort.Strings(ops)
	return ops
}
