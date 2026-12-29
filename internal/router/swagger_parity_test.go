package router

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSwaggerRouterParity(t *testing.T) {
	routerSrc, err := os.ReadFile("http_router.go")
	require.NoError(t, err)

	swaggerBytes, err := os.ReadFile(filepath.Join("..", "..", "docs", "swagger.json"))
	require.NoError(t, err)

	var spec struct {
		BasePath string                    `json:"basePath"`
		Paths    map[string]map[string]any `json:"paths"`
	}
	require.NoError(t, json.Unmarshal(swaggerBytes, &spec))
	require.Equal(t, "/api/v1", spec.BasePath)

	swaggerRoutes := make(map[string]bool)
	for path, methods := range spec.Paths {
		for method := range methods {
			key := strings.ToUpper(method) + " " + spec.BasePath + path
			swaggerRoutes[key] = true
		}
	}

	muxHandleRe := regexp.MustCompile(`mux\.Handle\("([^"]+)"`)
	muxRoutes := make(map[string]bool)
	for _, match := range muxHandleRe.FindAllStringSubmatch(string(routerSrc), -1) {
		pattern := match[1]
		if !strings.Contains(pattern, " ") {
			continue
		}
		muxRoutes[pattern] = true
	}

	// Routes intentionally excluded from OpenAPI (infrastructure / Swagger UI itself).
	nonSwaggerMuxRoutes := map[string]bool{
		"GET /metrics":               true,
		"GET /api/v1/docs":           true,
		"GET /api/v1/docs/{$}":       true,
		"GET /api/v1/docs/{path...}": true,
	}

	// Dispatcher mux patterns that serve multiple concrete Swagger paths to avoid
	// Go 1.22+ ServeMux pattern conflicts.
	dispatcherExpandedRoutes := map[string][]string{
		"GET /api/v1/organizations/{id}/{action}": {
			"GET /api/v1/organizations/slug/{slug}",
			"GET /api/v1/organizations/{id}/members",
			"GET /api/v1/organizations/{id}/presence",
			"GET /api/v1/organizations/{id}/roles",
		},
		"GET /api/v1/permissions/{name}": {
			"GET /api/v1/permissions/inheritance-tree",
			"GET /api/v1/permissions/resources",
			"GET /api/v1/permissions/{role}",
		},
	}

	// Prefix-mounted TUS handler routes documented under /api/v1/upload/files/.
	tusPrefixRoutes := map[string]bool{
		"POST /api/v1/upload/files/":       true,
		"HEAD /api/v1/upload/files/{id}":   true,
		"PATCH /api/v1/upload/files/{id}":  true,
		"DELETE /api/v1/upload/files/{id}": true,
	}

	effectiveMuxRoutes := make(map[string]bool)
	for route := range muxRoutes {
		if nonSwaggerMuxRoutes[route] {
			continue
		}
		if expanded, ok := dispatcherExpandedRoutes[route]; ok {
			for _, er := range expanded {
				effectiveMuxRoutes[er] = true
			}
			continue
		}
		effectiveMuxRoutes[route] = true
	}
	if strings.Contains(string(routerSrc), `mux.Handle("/api/v1/upload/files/"`) {
		for tr := range tusPrefixRoutes {
			effectiveMuxRoutes[tr] = true
		}
	}

	var missingInSwagger []string
	for route := range effectiveMuxRoutes {
		if !swaggerRoutes[route] {
			missingInSwagger = append(missingInSwagger, route)
		}
	}
	sort.Strings(missingInSwagger)

	var staleInSwagger []string
	for route := range swaggerRoutes {
		if !effectiveMuxRoutes[route] {
			staleInSwagger = append(staleInSwagger, route)
		}
	}
	sort.Strings(staleInSwagger)

	assert.Empty(t, missingInSwagger, "routes registered in http_router.go missing from docs/swagger.json: %v", missingInSwagger)
	assert.Empty(t, staleInSwagger, "routes documented in docs/swagger.json missing from http_router.go: %v", staleInSwagger)
}
