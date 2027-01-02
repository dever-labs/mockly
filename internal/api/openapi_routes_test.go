package api

import (
	"context"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/go-chi/chi/v5"
	"gopkg.in/yaml.v3"

	"github.com/dever-labs/mockly/internal/config"
)

// pathParam matches a path parameter, in chi's syntax and OpenAPI's alike.
var pathParam = regexp.MustCompile(`\{[^}]*\}`)

// TestOpenAPIMatchesRoutes: docs/openapi.yaml documents exactly the
// (method, path) pairs the management API routes under /api and /metrics.
// Parameter names are not compared, only their positions.
func TestOpenAPIMatchesRoutes(t *testing.T) {
	routed := map[string]bool{}
	router := (&Server{cfg: &config.Config{}}).buildRouter().(chi.Routes)
	err := chi.Walk(router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if route == "/metrics" || isAPIPath(route) {
			routed[method+" "+pathParam.ReplaceAllString(route, "{}")] = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile("../../docs/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Paths map[string]map[string]yaml.Node `yaml:"paths"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parsing docs/openapi.yaml: %v", err)
	}
	documented := map[string]bool{}
	for path, item := range doc.Paths {
		for key := range item {
			switch key {
			case "get", "put", "post", "delete", "options", "head", "patch", "trace":
				documented[strings.ToUpper(key)+" "+pathParam.ReplaceAllString(path, "{}")] = true
			}
		}
	}
	if len(routed) == 0 || len(documented) == 0 {
		t.Fatalf("found %d routes and %d documented operations", len(routed), len(documented))
	}

	var undocumented, unrouted []string
	for op := range routed {
		if !documented[op] {
			undocumented = append(undocumented, op)
		}
	}
	for op := range documented {
		if !routed[op] {
			unrouted = append(unrouted, op)
		}
	}
	sort.Strings(undocumented)
	sort.Strings(unrouted)
	for _, op := range undocumented {
		t.Errorf("routed but not in docs/openapi.yaml: %s", op)
	}
	for _, op := range unrouted {
		t.Errorf("in docs/openapi.yaml but not routed: %s", op)
	}
}

// TestOpenAPIValid: docs/openapi.yaml is a valid OpenAPI document.
func TestOpenAPIValid(t *testing.T) {
	doc, err := openapi3.NewLoader().LoadFromFile("../../docs/openapi.yaml")
	if err != nil {
		t.Fatalf("loading docs/openapi.yaml: %v", err)
	}
	if err := doc.Validate(context.Background()); err != nil {
		t.Errorf("docs/openapi.yaml: %v", err)
	}
}
